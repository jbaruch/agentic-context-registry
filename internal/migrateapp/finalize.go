package migrateapp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

var finalizationFileTransactionHooks realize.FileTransactionHooks
var readFinalizationFile = os.ReadFile

func emptyMigrationReport(options Options) migrate.MigrationReport {
	mode := "coexistence"
	if options.Finalize {
		mode = "finalize"
	}
	return migrate.MigrationReport{
		SchemaVersion: migrate.MigrationReportSchemaVersion, DryRun: options.DryRun, Mode: mode,
		Mappings: []migrate.Mapping{}, Project: dependency.Project{}, Lock: dependency.Lockfile{},
		Plan: migrate.MigrationPlan{Operations: []migrate.MigrationOperation{}}, ToolOwned: []migrate.OwnershipRecord{},
		TesslOwned: []migrate.OwnershipRecord{}, Unmanaged: []migrate.OwnershipRecord{}, EffectiveDiffs: []migrate.EffectiveDiff{},
		Notes: []migrate.CoexistenceNote{}, Vendored: []migrate.VendoredPackage{}, Removed: []migrate.RemovalRecord{},
		Retained: []migrate.RetentionRecord{}, Reanchored: []migrate.ReanchoredTarget{}, StaleReferences: []migrate.StaleReference{},
		Blockers: []migrate.Blocker{}, AcceptedChanges: []migrate.AcceptedChange{},
	}
}

// Only a successful cleanup transaction can certify a retained manifest.
// Include the hash of the rule index if the same hook check retained it.
const retainedTesslProof = "x-acr-retained-tessl-v1"

// Bind retries to the bytes captured by the planner. A later read could
// certify a replacement that never participated in the first finalization.
func retainedFileProof(plan migrate.FinalizePlan, previous string) string {
	_, previousRules, _ := strings.Cut(previous, " ")
	var manifest, rules string
	for _, item := range plan.Retained {
		switch item.Path {
		case "tessl.json":
			if item.Kind == "manifest" {
				manifest = item.Hash
			}
		case ".tessl/RULES.md":
			if previous == "" || item.Hash == previousRules {
				rules = item.Hash
			}
		}
	}
	if manifest == "" || rules == "" {
		return manifest
	}
	return manifest + " " + rules
}

func checkRetainedFiles(plan *migrate.FinalizePlan, proof string) bool {
	manifestHash, rulesHash, _ := strings.Cut(proof, " ")
	for _, edit := range plan.Edits {
		if edit.Path == "tessl.json" && edit.Hash != manifestHash {
			return false
		}
	}
	for _, item := range plan.Retained {
		if item.Path == "tessl.json" && item.Kind == "manifest" && item.Hash != manifestHash {
			return false
		}
	}
	plan.Edits = slices.DeleteFunc(plan.Edits, func(edit migrate.FinalizeEdit) bool {
		if edit.Path != ".tessl/RULES.md" || edit.Operation != "delete" || edit.Hash == rulesHash {
			return false
		}
		plan.Retained = append(plan.Retained, migrate.RetentionRecord{
			Path: edit.Path, Kind: edit.Kind, ID: edit.ID, Reason: "the current rules index has no matching retention hash; inspect it manually",
		})
		return true
	})
	return true
}

// A retained manifest names the original package, but a repository alias
// exists only in the plugin manifest that finalization retires.
const retainedTesslIdentity = "x-acr-tessl-identity"

func recordRetainedAliases(lock *dependency.Lockfile, mappings []migrate.Mapping) {
	for _, mapping := range mappings {
		if !strings.HasPrefix(mapping.Source, "github:") || mapping.Source == "github:"+mapping.From {
			continue
		}
		for i := range lock.Dependencies {
			row := &lock.Dependencies[i]
			if row.Source != mapping.Source || row.Extra[retainedTesslIdentity] == mapping.From {
				continue
			}
			if row.Extra == nil {
				row.Extra = make(map[string]any)
			}
			row.Extra[retainedTesslIdentity] = mapping.From
			break
		}
	}
}

// Without an installation, require both realized replacements for the
// declared packages and a surviving hook that still protects the manifest.
func (service *Service) completedFinalization(ctx context.Context, root *os.Root, options Options, inventory migrate.Report) (migrate.MigrationReport, error) {
	state, before, err := dependency.LoadRootStateFiles(root)
	if err != nil || len(state.Lock.Dependencies) == 0 {
		return migrate.MigrationReport{}, err
	}
	proof, ok := state.Lock.Extra[retainedTesslProof].(string)
	if !ok {
		return migrate.MigrationReport{}, nil
	}
	manifestHash, _, _ := strings.Cut(proof, " ")
	manifest, err := adapter.SnapshotFromRoot(root).ReadFile("tessl.json")
	if err != nil || migrate.HashFinalizationContent(manifest.Content) != manifestHash {
		return migrate.MigrationReport{}, err
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil || len(ledger.Targets) == 0 {
		return migrate.MigrationReport{}, err
	}
	versions, err := migrate.DeclaredTesslVersions(adapter.SnapshotFromRoot(root))
	if err != nil || len(versions) == 0 {
		return migrate.MigrationReport{}, err
	}
	realized := make(map[string]bool)
	for _, target := range ledger.Targets {
		for _, entry := range target.Entries {
			realized[entry.Source] = true
		}
	}
	sources := make(map[string]migrate.Mapping)
	aliases := make(map[string]string)
	for _, lock := range state.Lock.Dependencies {
		if id, ok := lock.Extra[retainedTesslIdentity].(string); ok && id != "" && strings.HasPrefix(lock.Source, "github:") {
			aliases[lock.Source] = id
			mapping := migrate.Mapping{From: id, Source: lock.Source}
			if row, present := declarationBySource(state.Project.Dependencies, lock.Source); present {
				mapping.Requested = row.Requested
			}
			sources[id] = mapping
		}
	}
	for _, tier := range [][]migrate.Mapping{options.FileMappings, options.CLIMappings} {
		for _, mapping := range tier {
			sources[mapping.From] = mapping
		}
	}
	policy, _ := freshness.Resolve(state.Project.Freshness, string(freshness.PolicyInstall), options.InstallLatest)
	for id, version := range versions {
		github := "github:" + id
		if _, specified := sources[id]; !specified && realized[github] && aliases[github] == "" && !realized["vendor:"+id] && !realized["tessl:"+id] {
			requested := ""
			if policy == freshness.PolicyInstall {
				if row, ok := declarationBySource(state.Project.Dependencies, github); ok {
					requested = row.Requested
				}
			}
			sources[id] = migrate.Mapping{From: id, Source: github, Requested: requested}
		}
		if mapping, mapped := sources[id]; mapped {
			mapping.Explicit = mapping.Requested != ""
			mapping.TesslVersion = version
			mapping.Requested = mapping.EffectiveRequest(version, policy == freshness.PolicyInstall)
			if _, matches := matchingLock(state, mapping); !matches || !realized[mapping.Source] {
				return migrate.MigrationReport{}, nil
			}
			delete(realized, mapping.Source)
			continue
		}
		if source := "vendor:" + id; realized[source] {
			locked, ok := lockBySource(state.Lock.Dependencies, source)
			if !ok || locked.Kind != dependency.ResolutionVendor || version != locked.PackageVersion {
				return migrate.MigrationReport{}, nil
			}
			_, cleanup, err := service.resolver.MaterializeLockedAt(ctx, root.Name(), locked)
			if err != nil {
				return migrate.MigrationReport{}, err
			}
			if err := cleanup(); err != nil {
				return migrate.MigrationReport{}, err
			}
		} else if !realized["tessl:"+id] {
			return migrate.MigrationReport{}, nil
		}
	}
	plan, blockers, err := options.args.planFinalization(root.Name(), inventory, ledger, migrate.AcceptedSet{}, proof)
	if err != nil {
		return migrate.MigrationReport{}, err
	}
	pending := len(plan.Edits) != 0
	for _, edit := range plan.Edits {
		if edit.Operation != "delete" || (edit.Path != "tessl.json" && edit.Path != ".tessl/RULES.md") {
			return migrate.MigrationReport{}, nil
		}
	}
	kept := slices.ContainsFunc(plan.Retained, func(item migrate.RetentionRecord) bool {
		return item.Path == "tessl.json" && item.Kind == "manifest"
	})
	if !pending && !kept {
		return migrate.MigrationReport{}, nil
	}
	report := emptyMigrationReport(options)
	report.Project, report.Lock = state.Project, state.Lock
	report.Blockers = append(report.Blockers, blockers...)
	report.Blockers = append(report.Blockers, options.args.coverageBlockers(inventory, nil, migrate.AcceptedSet{}, migrate.AcceptedSet{})...)
	for _, item := range inventory.Unmapped {
		if item.Reason == "orphan-tessl-native" {
			report.Blockers = append(report.Blockers, migrate.Blocker{
				Code: blockerAmbiguousPath, Path: item.Path, Detail: "native Tessl output remains without its package manifest",
				Remedy: "inspect the unowned native entry, move it out of the agent directory and retry " + options.args.command(dropAcceptance),
			})
		}
	}
	if err := verifyReplacementFiles(ctx, root, ledger); err != nil {
		report.Blockers = append(report.Blockers, migrate.Blocker{
			Code: migrate.CodeTesslNotInstalled, Path: ".tessl",
			Detail: "the installation is missing and ACR could not verify the replacement files: " + diagnostic.Escape(err.Error()),
			Remedy: "restore the realized output from version control or run acr realize in the project, then retry " + options.args.command(dropAcceptance),
		})
	}
	if options.AcceptReviewedChanges != "" {
		report.Blockers = append(report.Blockers, options.args.staleAcceptanceBlocker(migrate.Acceptance{}))
	}
	if len(report.Blockers) != 0 {
		return report, nil
	}
	if pending {
		tracked, err := ensureFinalizationTracked(root.Name(), state)
		if err != nil {
			var trackingErr *Error
			if !errors.As(err, &trackingErr) {
				return report, err
			}
			report.Blockers = append(report.Blockers, migrate.Blocker{
				Code: blockerUntrackedState, Detail: trackingErr.Message, Remedy: trackingErr.Remedy,
			})
			return report, trackingErr
		}
		if !tracked {
			report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: "no-version-control", Detail: "Git tracking checks do not apply"})
		}
		if !options.DryRun {
			if kept {
				state.Lock.Extra[retainedTesslProof] = retainedFileProof(plan, proof)
			} else {
				delete(state.Lock.Extra, retainedTesslProof)
			}
			_, wrote, err := applyFinalization(ctx, root.Name(), before, &state, plan, options.args)
			if err != nil {
				return report, err
			}
			report.Wrote, report.Lock = wrote, state.Lock
		}
	}
	report.Removed, report.Retained = finalizationRecords(plan, ledger)
	report.FinalizationReady = true
	if !options.DryRun {
		report.Mode = "finalized"
	}
	return report, nil
}

// Personal edits to a shared file can remove the last dependency on the
// retained manifest. Recheck ownership before accepting those edits locally.
func verifyReplacementFiles(ctx context.Context, root *os.Root, ledger realize.Ledger) error {
	ledger.Targets = slices.Clone(ledger.Targets)
	snapshot := adapter.SnapshotFromRoot(root)
	compiler := preserve.NewCompiler()
	for i, target := range ledger.Targets {
		if target.Ownership != realize.OwnershipShared || len(target.Entries) == 0 {
			continue
		}
		file, err := snapshot.ReadFile(target.Path)
		if err != nil {
			return err
		}
		hash := migrate.HashFinalizationContent(file.Content)
		if hash == target.OutputHash {
			continue
		}
		shared := adapter.SharedTarget{Path: target.Path, Observed: &file, Previous: &target, Retained: target.Entries}
		switch target.Entries[0].ArtifactKind {
		case realize.ArtifactManagedBlock:
			err = preserve.VerifyMarkdownProjectOwnership(target.Path, file.Content, &target)
		case realize.ArtifactStructuredEntry:
			format := adapter.ConfigJSON
			if filepath.Ext(target.Path) == ".toml" {
				format = adapter.ConfigTOML
			}
			_, err = compiler.CompileConfig(ctx, adapter.ConfigCompileRequest{Target: shared, Format: format})
		default:
			continue
		}
		if err != nil {
			return err
		}
		ledger.Targets[i].OutputHash = hash
	}
	return realize.VerifyLedgerFiles(root.Name(), ledger)
}

func (args migrationArgs) planFinalization(projectDirectory string, inventory migrate.Report, ledger realize.Ledger, accepted migrate.AcceptedSet, proof string) (plan migrate.FinalizePlan, blockers []migrate.Blocker, err error) {
	snapshot, err := adapter.NewRootSnapshot(projectDirectory)
	if err != nil {
		return migrate.FinalizePlan{}, nil, err
	}
	defer func() { err = errors.Join(err, snapshot.Close()) }()
	installs, err := migrate.LoadInstalls(snapshot)
	if err != nil {
		return migrate.FinalizePlan{}, nil, err
	}
	managed := make(map[string][]string, len(ledger.Targets))
	generated := make(map[string]string)
	for _, target := range ledger.Targets {
		for _, entry := range target.Entries {
			if entry.ArtifactKind == realize.ArtifactStructuredEntry {
				managed[target.Path] = append(managed[target.Path], entry.ManagedHash)
			}
			if target.Ownership == realize.OwnershipGenerated && entry.ArtifactKind == realize.ArtifactFile && entry.ManagedHash == target.OutputHash {
				generated[target.Path] = target.OutputHash
			}
		}
	}
	plan, err = migrate.PlanFinalization(snapshot, inventory, accepted, installs, generated)
	if err != nil {
		return migrate.FinalizePlan{}, nil, err
	}
	for _, record := range inventory.Unsupported {
		plan.Retained = append(plan.Retained, migrate.RetentionRecord{Path: record.Path, Reason: record.Reason})
	}
	sharedEdits, sharedRetained, sharedBlockers, err := args.sharedSurfacePlan(snapshot, inventory, ledger)
	if err != nil {
		return migrate.FinalizePlan{}, nil, err
	}
	plan.Edits = append(plan.Edits, sharedEdits...)
	plan.Retained = append(plan.Retained, sharedRetained...)
	blockers = append(blockers, sharedBlockers...)
	canonicalMCP, mcpRetained, mcpBlockers := args.mcpRetirementDecisions(inventory)
	plan.Retained = append(plan.Retained, mcpRetained...)
	blockers = append(blockers, mcpBlockers...)
	hosts, err := finalizationConfigHosts(snapshot, plan.Edits)
	if err != nil {
		return migrate.FinalizePlan{}, nil, err
	}
	var keepReason string
	for _, host := range hosts {
		observed, readErr := snapshot.ReadFile(host.path)
		if errors.Is(readErr, fs.ErrNotExist) {
			continue
		}
		if readErr != nil {
			var parent *realize.NonDirectoryParentError
			if host.antigravity && errors.As(readErr, &parent) {
				// Both aliases are inventoried. Only a link to the other
				// configured directory can reuse its inspection.
				if target, err := snapshot.ReadLink(parent.Path); err == nil {
					dir := filepath.ToSlash(filepath.Clean(target))
					if dir == parent.Path+"s" || dir+"s" == parent.Path {
						continue
					}
				}
			}
			if strings.HasSuffix(host.path, ".md") {
				if keepReason == "" {
					keepReason = "cannot inspect hook frontmatter at " + migrate.DiagnosticToken(host.path)
				}
				continue
			}
			if host.readOnlyHooks {
				return migrate.FinalizePlan{}, nil, &preserve.ConflictError{
					Code: preserve.CodeConfigConflict, Path: host.path,
					Message: "cannot inspect local hooks: " + diagnostic.Escape(readErr.Error()) + ". Make the settings a readable regular file in this project before retrying",
				}
			}
			return migrate.FinalizePlan{}, nil, readErr
		}
		var selectors []preserve.ForeignSelector
		if host.agent != "" {
			emptyHooks, findErr := preserve.FindEmptyForeignArrays(host.format, host.path, observed.Content, []string{"tessl", "hooks"})
			if findErr != nil {
				return migrate.FinalizePlan{}, nil, findErr
			}
			for _, empty := range emptyHooks {
				plan.Retained = append(plan.Retained, migrate.RetentionRecord{
					Path: host.path, Kind: "structured-container", ID: "tessl.hooks." + empty.Key, Reason: "empty Tessl hook container",
				})
			}
			selectors, findErr = host.tesslHooks(observed.Content, installs)
			if findErr != nil {
				return migrate.FinalizePlan{}, nil, findErr
			}
		}
		// The MCP entry and the hook dispatchers can share one config, and each
		// file carries exactly one edit through the transaction, so both
		// removals are spliced together against these bytes — the same bytes
		// the transaction will accept as its before-image. Ownership is
		// re-proved here rather than inherited from the inventory's own read.
		if entry, wanted := canonicalMCP[host.path]; wanted {
			contract, known := migrate.MCPRetirementConfig(host.path)
			if !known {
				return migrate.FinalizePlan{}, nil, fmt.Errorf("no MCP retirement contract for %q", host.path)
			}
			owned, reason, verifyErr := migrate.VerifyCanonicalMCPEntry(contract, observed.Content, entry.Digest)
			if verifyErr != nil {
				var parseErr *migrate.MCPParseError
				if !errors.As(verifyErr, &parseErr) {
					return migrate.FinalizePlan{}, nil, verifyErr
				}
				owned = false
			}
			addressable, layoutErr := preserve.ConfigTableAddressable(host.format, host.path, observed.Content, append(append([]string(nil), contract.Container...), entry.Key))
			if layoutErr != nil {
				return migrate.FinalizePlan{}, nil, layoutErr
			}
			switch {
			case !owned:
				blockers = append(blockers, args.mcpOwnershipBlocker(entry, reason))
				plan.Retained = append(plan.Retained, migrate.RetentionRecord{
					Path: host.path, Kind: "structured-entry", ID: entry.Container + "." + entry.Key, Reason: reason,
				})
			case !addressable:
				blockers = append(blockers, args.mcpLayoutBlocker(entry))
				plan.Retained = append(plan.Retained, migrate.RetentionRecord{
					Path: host.path, Kind: "structured-entry", ID: entry.Container + "." + entry.Key, Reason: "unsupported-representation",
				})
			default:
				if mcpSelector, ok := mcpSelectorFor(host.path); ok {
					selectors = append(selectors, mcpSelector)
				}
			}
		}
		after := observed.Content
		var removed []preserve.ForeignSplice
		if len(selectors) != 0 {
			after, removed, err = preserve.RemoveForeignConfigEntries(host.format, host.path, observed.Content, selectors, managed[host.path])
			if err != nil {
				return migrate.FinalizePlan{}, nil, err
			}
		}
		if host.agent != "" || host.readOnlyHooks {
			reason, err := host.checkRetainedHooks(snapshot, after, managed[host.path])
			if err != nil {
				return migrate.FinalizePlan{}, nil, err
			}
			if keepReason == "" {
				keepReason = reason
			}
		}
		if len(removed) == 0 {
			continue
		}
		edit := migrate.FinalizeEdit{
			Path: host.path, Kind: "structured-entry", ID: "tessl-dispatcher", Operation: "splice",
			Before: append([]byte(nil), observed.Content...), After: append([]byte(nil), after...), Mode: observed.Mode.Perm(), Hash: migrate.HashFinalizationContent(observed.Content),
		}
		for _, item := range removed {
			edit.Removed = append(edit.Removed, migrate.RemovalRecord{
				Path: host.path, Kind: "structured-entry", ID: tesslSpliceID(item, inventory),
				Operation: "splice", Hash: migrate.HashFinalizationContent(item.Raw),
			})
		}
		plan.Edits = append(plan.Edits, edit)
	}
	if keepReason != "" {
		args.keepHookInputs(&plan, keepReason)
	}
	// A live native link still needs the plugin that owns its target.
	// Otherwise the next inventory would classify that link as an orphan.
	for _, install := range installs {
		var reason string
		for _, item := range plan.Retained {
			if item.Path == install.Root+"/.tessl-plugin/plugin.json" || item.Path == install.Root+"/tile.json" {
				reason = item.Reason
				break
			}
		}
		if reason == "" {
			for _, link := range plan.Unowned {
				target := filepath.ToSlash(filepath.Join(filepath.Dir(link.Path), filepath.FromSlash(link.Target)))
				if strings.HasPrefix(target, install.Root+"/") {
					reason = link.Reason
					break
				}
			}
		}
		if reason == "" {
			continue
		}
		plan.Edits = slices.DeleteFunc(plan.Edits, func(edit migrate.FinalizeEdit) bool {
			if edit.Operation != "delete" || (edit.Path != "tessl.json" && !strings.HasPrefix(edit.Path, install.Root+"/")) {
				return false
			}
			plan.Retained = append(plan.Retained, migrate.RetentionRecord{
				Path: edit.Path, Kind: edit.Kind, ID: edit.ID, Hash: edit.Hash, Reason: reason + " (retained installation)",
			})
			return true
		})
	}
	if proof != "" && !checkRetainedFiles(&plan, proof) {
		blockers = append(blockers, migrate.Blocker{
			Code: blockerAmbiguousPath, Path: "tessl.json",
			Detail: "the manifest changed since finalization",
			Remedy: "review the changed manifest and rerun " + args.command(applyCoexistence) + " with the updated installation",
		})
	}
	// The dangling check runs against the finished plan: a retained link is
	// only safe once every removal it could depend on is known.
	dangling, err := args.danglingSharedLinkBlockers(projectDirectory, inventory, plan)
	if err != nil {
		return migrate.FinalizePlan{}, nil, err
	}
	blockers = append(blockers, dangling...)
	sort.Slice(plan.Edits, func(i, j int) bool {
		if plan.Edits[i].Path == "tessl.json" {
			return false
		}
		if plan.Edits[j].Path == "tessl.json" {
			return true
		}
		return plan.Edits[i].Path < plan.Edits[j].Path
	})
	return plan, blockers, nil
}

// mcpSelectorFor returns the removal selector for one supported config's Tessl
// MCP entry, so a file that also carries hook dispatchers is spliced once.
func mcpSelectorFor(filename string) (preserve.ForeignSelector, bool) {
	config, known := migrate.MCPRetirementConfig(filename)
	if !known {
		return preserve.ForeignSelector{}, false
	}
	if config.Format == adapter.ConfigTOML {
		return preserve.ForeignSelector{Container: append(config.Container, migrate.TesslMCPKey), Table: true}, true
	}
	return preserve.ForeignSelector{Container: config.Container, Kind: adapter.ConfigField, Key: migrate.TesslMCPKey}, true
}

type finalizationConfig struct {
	path          string
	format        adapter.ConfigFormat
	agent         string
	readOnlyHooks bool
	antigravity   bool
}

// finalizationConfigs are the structured hosts finalization may splice Tessl
// hook dispatchers out of.
func finalizationConfigs() []finalizationConfig {
	return []finalizationConfig{
		{path: ".claude/settings.json", format: adapter.ConfigJSON, agent: "claude-code"},
		{path: ".cursor/hooks.json", format: adapter.ConfigJSON, agent: "cursor"},
		{path: ".gemini/settings.json", format: adapter.ConfigJSON, agent: "gemini"},
		{path: ".github/hooks/tessl.json", format: adapter.ConfigJSON, agent: "github"},
		{path: ".codex/config.toml", format: adapter.ConfigTOML, agent: "codex"},
	}
}

// Only leading parent steps can be resolved without crossing another link.
// Leave any other alias for the confined snapshot to flag as unreadable.
func linkedSkillPath(root, link, target string) string {
	dir := filepath.Dir(link)
	if filepath.IsAbs(target) {
		dir = "."
		target = strings.TrimPrefix(target, filepath.ToSlash(root)+"/")
	}
	for dir != "." && strings.HasPrefix(target, "../") {
		dir, target = filepath.Dir(dir), target[3:]
	}
	if !fs.ValidPath(target) {
		return link
	}
	return filepath.ToSlash(filepath.Join(dir, target))
}

// Read-only hosts participate in hook checks but never supply removal selectors.
func finalizationConfigHosts(snapshot *adapter.RootSnapshot, edits []migrate.FinalizeEdit) ([]finalizationConfig, error) {
	hosts := finalizationConfigs()
	for _, path := range []string{".agent/hooks.json", ".agents/hooks.json", "_agent/hooks.json", "_agents/hooks.json"} {
		hosts = append(hosts, finalizationConfig{path: path, format: adapter.ConfigJSON, readOnlyHooks: true, antigravity: true})
	}
	readOnly := []string{".claude/settings.local.json", ".codex/hooks.json", ".github/copilot/settings.json", ".github/copilot/settings.local.json"}
	for _, dir := range []string{".claude/skills", ".grok/skills"} {
		entries, err := snapshot.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			name := entry.Path
			if entry.Mode&fs.ModeSymlink != 0 {
				if slices.ContainsFunc(edits, func(edit migrate.FinalizeEdit) bool {
					return edit.Path == name && edit.Operation == "delete"
				}) {
					continue
				}
				target, err := snapshot.ReadLink(name)
				if err != nil {
					return nil, err
				}
				name = linkedSkillPath(snapshot.RootPath(), name, filepath.ToSlash(target))
			} else if !entry.Mode.IsDir() {
				continue
			}
			readOnly = append(readOnly, name+"/SKILL.md")
		}
	}
	for _, dir := range []string{".claude/agents", ".claude/commands", ".grok/agents", ".github/agents"} {
		files, err := adapter.WalkSnapshot(snapshot, dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			if !file.Mode.IsDir() && strings.HasSuffix(file.Path, ".md") {
				readOnly = append(readOnly, file.Path)
			}
		}
	}
	for _, dir := range []string{".github/hooks", ".grok/hooks"} {
		files, err := snapshot.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			if strings.HasSuffix(file.Path, ".json") && file.Path != ".github/hooks/tessl.json" {
				readOnly = append(readOnly, file.Path)
			}
		}
	}
	for _, path := range readOnly {
		hosts = append(hosts, finalizationConfig{path: path, format: adapter.ConfigJSON, readOnlyHooks: true})
	}
	seen := make(map[string]bool, len(hosts))
	for _, host := range hosts {
		seen[host.path] = true
	}
	for _, path := range []string{".mcp.json", ".cursor/mcp.json", ".codex/config.toml"} {
		if seen[path] {
			continue
		}
		contract, known := migrate.MCPRetirementConfig(path)
		if !known {
			continue
		}
		seen[path] = true
		hosts = append(hosts, finalizationConfig{path: contract.Path, format: contract.Format})
	}
	sort.Slice(hosts, func(left, right int) bool { return hosts[left].path < hosts[right].path })
	return hosts, nil
}

func tesslSpliceID(splice preserve.ForeignSplice, inventory migrate.Report) string {
	if id, ok := mcpSpliceID(splice); ok {
		return id
	}
	for _, pkg := range inventory.Packages {
		if bytes.Contains(splice.Raw, []byte(".tessl/plugins/"+pkg.TesslIdentity)) {
			return "tessl.hooks." + pkg.TesslIdentity
		}
	}
	return "tessl-dispatcher"
}

// mcpSpliceID names a removed MCP server entry by its container and key, so a
// combined Codex splice reports the hook dispatchers and the MCP entry apart.
func mcpSpliceID(splice preserve.ForeignSplice) (string, bool) {
	container := strings.Join(splice.Container, ".")
	switch {
	case splice.Key == migrate.TesslMCPKey && (container == "mcpServers" || container == "mcp_servers"):
		return container + "." + splice.Key, true
	case container == "mcp_servers."+migrate.TesslMCPKey:
		return container, true
	default:
		return "", false
	}
}

func ensureFinalizationTracked(projectDirectory string, state dependency.State) (bool, error) {
	inside := exec.Command("git", "rev-parse", "--is-inside-work-tree")
	inside.Dir = projectDirectory
	output, err := inside.CombinedOutput()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 && bytes.Contains(output, []byte("not a git repository")) {
			return false, nil
		}
		return false, fmt.Errorf("inspect Git work tree: %w: %s", diagnostic.OpaqueError(err), diagnostic.OpaqueError(errors.New(strings.TrimSpace(string(output)))))
	}
	if strings.TrimSpace(string(output)) != "true" {
		return false, fmt.Errorf("inspect Git work tree: unexpected git rev-parse output %q", strings.TrimSpace(string(output)))
	}
	command := exec.Command("git", "ls-files", "-z", "--", "tessl.json", ".agents/vendor")
	command.Dir = projectDirectory
	output, err = command.Output()
	if err != nil {
		return true, fmt.Errorf("inspect tracked finalization state: %w", diagnostic.OpaqueError(err))
	}
	tracked := make(map[string]bool)
	for _, filename := range bytes.Split(output, []byte{0}) {
		if len(filename) != 0 {
			tracked[filepath.ToSlash(string(filename))] = true
		}
	}
	if !tracked["tessl.json"] {
		const message = "tessl.json is not tracked by Git\nrun `git add tessl.json && git commit` first — the committed manifest is the only undo for finalization (`git checkout tessl.json && tessl install`)."
		return true, &Error{Code: "finalization_blocked", Message: strings.ReplaceAll(message, "\n", "; "), TextMessage: message, Remedy: "git add tessl.json && git commit", Actionable: true}
	}
	var untracked []string
	for _, locked := range state.Lock.Dependencies {
		if locked.Kind != dependency.ResolutionVendor {
			continue
		}
		identity, err := dependency.ParseVendorSource(locked.Source)
		if err != nil {
			return true, err
		}
		root := filepath.Join(projectDirectory, ".agents", "vendor", identity.Workspace, identity.Package)
		err = filepath.WalkDir(root, func(filename string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			relative, relErr := filepath.Rel(projectDirectory, filename)
			if relErr != nil {
				return relErr
			}
			relative = filepath.ToSlash(relative)
			if !tracked[relative] {
				untracked = append(untracked, relative)
			}
			return nil
		})
		if err != nil {
			return true, err
		}
	}
	if len(untracked) != 0 {
		sort.Strings(untracked)
		ignoredBy, err := survivingAgentsIgnore(projectDirectory)
		if err != nil {
			return true, fmt.Errorf("inspect surviving .gitignore: %w", diagnostic.OpaqueError(err))
		}
		lines := []string{"vendored package files are not tracked by Git: " + migrate.DiagnosticToken(untracked[0])}
		if len(untracked) > 1 {
			lines = append(lines, fmt.Sprintf("and %d more", len(untracked)-1))
		}
		remedy := "git add .agents/vendor && git commit"
		if ignoredBy != "" {
			lines = append(lines, "the surviving ignore pattern "+migrate.DiagnosticToken(ignoredBy)+" hides the vendor tree")
			remedy = "replace the surviving .gitignore pattern identified above with /.agents/* and !/.agents/vendor/, then run git add .agents/vendor && git commit"
		} else {
			lines = append(lines, "track the vendor tree before finalization")
		}
		return true, &Error{Code: "finalization_blocked", TextMessage: strings.Join(escapedLines(append(lines, remedy)), "\n"), Message: strings.Join(append(lines, remedy), "; "), Remedy: remedy, Actionable: true}
	}
	return true, nil
}

func survivingAgentsIgnore(projectDirectory string) (string, error) {
	content, err := readFinalizationFile(filepath.Join(projectDirectory, ".gitignore"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	inTesslBlock := false
	for index, line := range strings.Split(string(content), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "# === Tessl-generated artifacts") {
			inTesslBlock = true
			continue
		}
		if inTesslBlock && strings.HasPrefix(trimmed, "# === end Tessl-generated artifacts") {
			inTesslBlock = false
			continue
		}
		if inTesslBlock || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "!") {
			continue
		}
		switch trimmed {
		case ".agents", ".agents/", "/.agents", "/.agents/", ".agents/*", "/.agents/*":
			return fmt.Sprintf(".gitignore:%d %q", index+1, trimmed), nil
		}
	}
	return "", nil
}

// reanchorLedger applies one finalization plan's splices to the ownership
// ledger: the new output hash and mode, and the ownership transition when the
// splice leaves a target wholly ACR-owned. It is shared by the preview and the
// apply so both describe the same resulting state.
func reanchorLedger(ledger realize.Ledger, plan migrate.FinalizePlan) (realize.Ledger, []migrate.ReanchoredTarget, error) {
	var reanchored []migrate.ReanchoredTarget
	for index := range ledger.Targets {
		target := &ledger.Targets[index]
		for _, edit := range plan.Edits {
			if edit.Path != target.Path || edit.Operation != "splice" {
				continue
			}
			before := target.OutputHash
			beforeOwnership := target.Ownership
			target.OutputHash = migrate.HashFinalizationContent(edit.After)
			target.Mode = uint32(edit.Mode.Perm())
			demoted, err := demoteMarkdownHost(*target, edit)
			if err != nil {
				return realize.Ledger{}, nil, err
			}
			if demoted {
				target.Ownership = realize.OwnershipGenerated
			}
			if before != target.OutputHash || beforeOwnership != target.Ownership {
				record := migrate.ReanchoredTarget{Path: target.Path, BeforeHash: before, AfterHash: target.OutputHash}
				if beforeOwnership != target.Ownership {
					record.OwnershipAfter = string(target.Ownership)
				}
				reanchored = append(reanchored, record)
			}
		}
	}
	return ledger, reanchored, nil
}

func applyFinalization(ctx context.Context, projectDirectory string, before []realize.StateFile, state *dependency.State, plan migrate.FinalizePlan, args migrationArgs) ([]migrate.ReanchoredTarget, bool, error) {
	if state.Project.TrackRealized {
		ctx = realize.WithoutGitExclusion(ctx)
	}
	decoded, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return nil, false, err
	}
	ledger, reanchored, err := reanchorLedger(decoded, plan)
	if err != nil {
		return nil, false, err
	}
	// Build the registry.lock edit from the same exclusion snapshot that
	// the transaction will apply, while holding the shared Git claim.
	var wrote bool
	next := *state
	retryFinalization := "review and reconcile the reported change, then preview with " + args.command(previewFinalization)
	err = realize.ApplyFileTransactionWithGitExclusion(ctx, projectDirectory, ledger, func(ledger realize.Ledger) ([]realize.FileTransactionEdit, error) {
		project, err := realize.OpenProjectRoot(projectDirectory)
		if err != nil {
			return nil, err
		}
		defer project.Close()
		if err := dependency.CheckRootStateFiles(project, before); err != nil {
			return nil, recoveryError(cli.CodeFinalizationConflict, err.Error()+"; finalization stopped before applying edits", retryFinalization, err)
		}
		encoded, err := realize.EncodeLedger(ledger)
		if err != nil {
			return nil, err
		}
		next.Lock.Realization = encoded
		projectData, lockData, err := dependency.MarshalState(next)
		if err != nil {
			return nil, err
		}
		transactionEdits := make([]realize.FileTransactionEdit, 0, len(plan.Edits)+2)
		for _, edit := range plan.Edits {
			operation := edit.Operation
			if operation == "delete" {
				operation = "remove"
			}
			beforeMode := uint32(edit.Mode.Perm())
			if edit.LinkTarget != "" {
				beforeMode = 0
			}
			transactionEdits = append(transactionEdits, realize.FileTransactionEdit{
				Path: edit.Path, Operation: operation, Before: append([]byte(nil), edit.Before...), After: append([]byte(nil), edit.After...),
				BeforeMode: beforeMode, AfterMode: uint32(edit.Mode.Perm()), LinkTarget: edit.LinkTarget,
			})
		}
		for i, after := range [][]byte{projectData, lockData} {
			file := before[i]
			if !file.BeforeExists || file.BeforeMode != 0o644 || !bytes.Equal(file.BeforeContent, after) {
				transactionEdits = append(transactionEdits, realize.FileTransactionEdit{
					Path: file.Path, Operation: "splice", Before: file.BeforeContent, After: after,
					BeforeAbsent: !file.BeforeExists, BeforeMode: file.BeforeMode, AfterMode: 0o644,
				})
			}
		}
		wrote = len(transactionEdits) != 0
		return transactionEdits, nil
	}, func() error {
		return removeEmptyTesslDirectories(projectDirectory)
	}, finalizationFileTransactionHooks)
	if err != nil {
		var conflict *realize.FileTransactionConflictError
		if errors.As(err, &conflict) {
			remedy := retryFinalization
			var incomplete *realize.IncompleteRecoveryError
			if errors.As(err, &incomplete) {
				remedy = fmt.Sprintf("preserve your edits and resolve the reported recovery issue in the owning project, using any journal at %s as a reference only, then retry recovery with %s", migrate.DiagnosticToken(incomplete.JournalDir), args.command(retryMigration))
			}
			return nil, false, recoveryError(cli.CodeFinalizationConflict, err.Error(), remedy, err)
		}
		return nil, false, err
	}
	*state = next
	return reanchored, wrote, nil
}

// plannedReanchors previews the ledger changes finalization would make, and
// reports whether it would also rewrite the local Git exclusion block — the
// dry run must name every part of the atomic plan, including the one edit that
// lands outside the project root.
func plannedReanchors(ctx context.Context, projectDirectory string, ledger realize.Ledger, plan migrate.FinalizePlan) ([]migrate.ReanchoredTarget, bool, []realize.TransactionNote, error) {
	next, reanchored, err := reanchorLedger(ledger, plan)
	if err != nil {
		return nil, false, nil, err
	}
	_, exclusion, note, err := realize.PlanGitExclusionEdit(ctx, projectDirectory, next)
	if err != nil {
		return nil, false, nil, err
	}
	return reanchored, exclusion != nil, note, nil
}

// Finalization can restore a generated Markdown host after removing a Tessl span.
// Structured configs stay shared so uninstall always removes their managed entries.
func demoteMarkdownHost(target realize.Target, edit migrate.FinalizeEdit) (bool, error) {
	if target.Ownership != realize.OwnershipShared || edit.Kind != "managed-span" || edit.ID != "tessl-managed" {
		return false, nil
	}
	managedHashes := make([]string, 0, len(target.Entries))
	for _, entry := range target.Entries {
		managedHashes = append(managedHashes, entry.ManagedHash)
	}
	retains, err := preserve.MarkdownRetainsUnmanagedContent(edit.Path, edit.After, managedHashes)
	if err != nil {
		return false, err
	}
	return !retains, nil
}

func removeEmptyTesslDirectories(projectDirectory string) error {
	root := filepath.Join(projectDirectory, ".tessl")
	var directories []string
	err := filepath.WalkDir(root, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			directories = append(directories, filename)
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	sort.Slice(directories, func(i, j int) bool { return len(directories[i]) > len(directories[j]) })
	for _, directory := range directories {
		if err := os.Remove(directory); err != nil && !errors.Is(err, fs.ErrNotExist) {
			// A retained file makes its ancestors intentionally non-empty.
			if entries, readErr := os.ReadDir(directory); readErr == nil && len(entries) != 0 {
				continue
			}
			return err
		}
	}
	return nil
}

func finalizationRecords(plan migrate.FinalizePlan, ledger realize.Ledger) ([]migrate.RemovalRecord, []migrate.RetentionRecord) {
	replacements := make(map[string]string)
	for _, target := range ledger.Targets {
		replacement := acrReplacementPath(target.Path)
		if replacement == "" {
			continue
		}
		for _, entry := range target.Entries {
			key := string(entry.ArtifactKind) + "\x00" + entry.ArtifactID
			if current := replacements[key]; current == "" || replacement < current {
				replacements[key] = replacement
			}
		}
	}
	removed := make([]migrate.RemovalRecord, 0, len(plan.Edits))
	for _, edit := range plan.Edits {
		if len(edit.Removed) != 0 {
			removed = append(removed, edit.Removed...)
			continue
		}
		replacement := replacements[edit.Kind+"\x00"+edit.ID]
		if replacement == "" {
			for key, candidate := range replacements {
				if strings.HasSuffix(key, "\x00"+edit.ID) && (replacement == "" || candidate < replacement) {
					replacement = candidate
				}
			}
		}
		removed = append(removed, migrate.RemovalRecord{Path: edit.Path, Kind: edit.Kind, ID: edit.ID, Hash: edit.Hash, Operation: edit.Operation, Replacement: replacement})
	}
	return removed, append([]migrate.RetentionRecord(nil), plan.Retained...)
}

func acrReplacementPath(target string) string {
	components := strings.Split(target, "/")
	for index, component := range components {
		if strings.Contains(component, "acr__") {
			return strings.Join(components[:index+1], "/")
		}
	}
	return ""
}

func findStaleReferences(projectDirectory string, removed []migrate.RemovalRecord) (result []migrate.StaleReference, err error) {
	removedPaths := make(map[string]bool)
	replacements := make(map[string]string)
	for _, item := range removed {
		removedPaths[item.Path] = true
		if item.ID != "" && item.Replacement != "" {
			replacements["tessl__"+item.ID] = item.Replacement
		}
	}
	command := exec.Command("git", "ls-files", "-z")
	command.Dir = projectDirectory
	output, err := command.Output()
	if err != nil {
		// The tracking gate runs first, so this exec failure is unreachable for a tracked project; the branch preserves the accepted no-Git case.
		inside := exec.Command("git", "rev-parse", "--is-inside-work-tree")
		inside.Dir = projectDirectory
		if insideOutput, insideErr := inside.Output(); insideErr != nil || strings.TrimSpace(string(insideOutput)) != "true" {
			return []migrate.StaleReference{}, nil
		}
		return nil, fmt.Errorf("list tracked files for stale-reference report: %w", diagnostic.OpaqueError(err))
	}
	snapshot, openErr := adapter.NewRootSnapshot(projectDirectory)
	if openErr != nil {
		return nil, fmt.Errorf("open project root for stale-reference scan: %w", openErr)
	}
	defer func() {
		if closeErr := snapshot.Close(); closeErr != nil {
			result = nil
			err = errors.Join(err, closeErr)
		}
	}()
	for _, tracked := range bytes.Split(output, []byte{0}) {
		if len(tracked) == 0 {
			continue
		}
		relative := filepath.ToSlash(string(tracked))
		if removedPaths[relative] {
			continue
		}
		fileMatches, scanErr := scanTrackedFile(relative, replacements, snapshot.ReadRegularFile)
		if scanErr != nil {
			return nil, scanErr
		}
		result = append(result, fileMatches...)
	}
	return result, nil
}

func scanTrackedFile(path string, replacements map[string]string, readRegularFile func(string, func(io.ReadSeeker) error) (bool, error)) ([]migrate.StaleReference, error) {
	var matches []migrate.StaleReference
	skip, err := readRegularFile(path, func(file io.ReadSeeker) error {
		var scanErr error
		matches, scanErr = scanStaleReferenceLines(file, path, replacements)
		return scanErr
	})
	if err != nil {
		return nil, fmt.Errorf("read tracked file %q for stale-reference report: %w", path, diagnostic.OpaqueError(err))
	}
	if skip {
		return nil, nil
	}
	return matches, nil
}

const staleScanFragmentSize = 64 * 1024

func scanStaleReferenceLines(file io.ReadSeeker, path string, replacements map[string]string) ([]migrate.StaleReference, error) {
	const exclude, stateMarker, nameMarker = "tessl mcp start", ".tessl/", "tessl__"
	longest := max(len(exclude), len(stateMarker), len(nameMarker))
	for literal := range replacements {
		longest = max(longest, len(literal))
	}

	type lineMatch struct {
		start, end  int64
		number      int
		replacement string
	}
	var staged []lineMatch
	fragments := bufio.NewReaderSize(file, staleScanFragmentSize)
	window := make([]byte, 0, staleScanFragmentSize+longest-1)
	var start, offset int64
	line := 1
	found, excluded := false, false
	replacement := ""
	for {
		part, err := fragments.ReadSlice('\n')
		if err != nil && err != io.EOF && err != bufio.ErrBufferFull {
			return nil, err
		}
		if bytes.IndexByte(part, 0) >= 0 {
			// Discard staging, but a binary file is a skip only after a clean drain.
			// Use Read so WriteTo cannot bypass a pending buffered error.
			_, drainErr := io.Copy(io.Discard, struct{ io.Reader }{fragments})
			return nil, drainErr
		}

		offset += int64(len(part))
		end := offset
		if err == nil {
			part = part[:len(part)-1] // Only LF is a delimiter.
			end--
		}
		window = append(window, part...)
		if !excluded {
			excluded = bytes.Contains(window, []byte(exclude))
			if !excluded {
				found = found || bytes.Contains(window, []byte(stateMarker)) || bytes.Contains(window, []byte(nameMarker))
				for literal, candidate := range replacements {
					if (replacement == "" || candidate < replacement) && bytes.Contains(window, []byte(literal)) {
						replacement = candidate
					}
				}
			}
		}
		if err == bufio.ErrBufferFull {
			// Keep just enough of this line for a literal spanning two fragments.
			overlap := min(len(window), longest-1)
			copy(window, window[len(window)-overlap:])
			window = window[:overlap]
			continue
		}
		if found && !excluded {
			staged = append(staged, lineMatch{start, end, line, replacement})
		}
		if err == io.EOF {
			break
		}
		start, line = offset, line+1
		window = window[:0]
		found, excluded, replacement = false, false, ""
	}

	// Full report text is needed only for matching lines, from the same handle.
	var matches []migrate.StaleReference
	for _, match := range staged {
		if _, err := file.Seek(match.start, io.SeekStart); err != nil {
			return nil, err
		}
		length := match.end - match.start
		var text strings.Builder
		text.Grow(int(length))
		if _, err := io.CopyN(&text, file, length); err != nil {
			return nil, err
		}
		matches = append(matches, migrate.StaleReference{Path: path, Line: match.number, Text: text.String(), Replacement: match.replacement})
	}
	return matches, nil
}
