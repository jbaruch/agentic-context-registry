package producerconvert

import (
	"bytes"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
	"go.yaml.in/yaml/v4"
	"golang.org/x/mod/semver"
)

// Plan holds a complete delta and private fingerprint-bound source evidence.
// Apply never trusts caller-edited report fields as filesystem operations.
type Plan struct {
	Report      Report
	root        string
	options     Options
	before      tree
	after       tree
	changes     []Change
	receipt     []byte
	inputDigest string
}

const currentReceiptVersion = 4

// receipt is the historical schema 3 wire shape shared by the other versions.
type receipt struct {
	SchemaVersion  int                          `json:"schemaVersion"`
	Options        Options                      `json:"options"`
	SourcePackage  string                       `json:"sourcePackage"`
	SourceVersion  string                       `json:"sourceVersion"`
	Package        string                       `json:"package"`
	Version        string                       `json:"version"`
	PublishedFiles []string                     `json:"publishedFiles"`
	Artifacts      []tesslplugin.ArtifactRecord `json:"artifacts"`
	Source         tree                         `json:"source"`
	Output         tree                         `json:"output"`
}

type receiptV4 struct {
	receipt
	InputDigest string `json:"conversionInputSha256,omitempty"`
}

// Convert plans first; unsupported sources and previews do not change the source.
// private: true stays unmapped because this entry has not verified a destination.
func Convert(options Options) (Report, error) {
	return ConvertHonoring(options, tesslplugin.PrivateDestination{})
}

// ConvertHonoring plans the same conversion after the caller has verified the
// destination repository visibility. The receipt records options only.
func ConvertHonoring(options Options, destination tesslplugin.PrivateDestination) (Report, error) {
	plan, err := prepare(options, destination)
	if err != nil {
		return plan.Report, err
	}
	if options.DryRun || (plan.Report.Current && plan.receipt == nil) {
		return plan.Report, nil
	}
	return plan.Apply()
}

// Prepare determines identity, the exact delta and distribution inventory.
func Prepare(options Options) (Plan, error) {
	return prepare(options, tesslplugin.PrivateDestination{})
}

func prepare(options Options, destination tesslplugin.PrivateDestination) (plan Plan, err error) {
	plan.Report = Report{ReportVersion: 1, DryRun: options.DryRun, Manifest: manifest.Filename, Receipt: ReceiptPath, Changes: []Change{}, Blockers: []Blocker{}, Notes: []string{}, PublishedFiles: []string{}}
	if options.Repository == "" {
		return plan, refuse("invalid_options", "--repository", "clean mode requires an explicit target repository")
	}
	options.Repository = strings.TrimSuffix(options.Repository, ".git")
	boundary, selected, err := repositoryBoundary(options.PackageRoot)
	if err != nil {
		return plan, err
	}
	if selected != "." && excluded(selected) {
		return plan, refuse("unsafe_path", selected, "installed consumer and reserved paths cannot be selected as authored producers")
	}
	plan.root = boundary
	plan.Report.RepositoryRoot = boundary
	plan.options = options
	plan.options.PackageRoot = selected
	plan.options.DryRun = false
	plan.options.ConversionInput = ""
	input, inputDigest, err := readConversionInput(options.ConversionInput, boundary)
	if err != nil {
		return plan, err
	}
	plan.inputDigest = inputDigest
	root, err := os.OpenRoot(boundary)
	if err != nil {
		return plan, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if _, err := root.Lstat(transactionPath); err == nil {
		return plan, refuse("transaction_conflict", transactionPath, "another migration or interrupted transaction exists; inspect its backups before retrying")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return plan, err
	}
	plan.before, err = snapshot(root, selected)
	if err != nil {
		return plan, err
	}
	if data, e := readState(root, ReceiptPath); e == nil {
		return resume(plan, data)
	} else if !errors.Is(e, fs.ErrNotExist) {
		return plan, e
	}
	plan.after = tree{}
	for name, state := range plan.before {
		plan.after[name] = state
	}
	// The enclosing repository is a single distribution boundary. Installed
	// consumers are excluded from this inventory and never counted as producers.
	for _, name := range sortedPaths(plan.before) {
		state := plan.before[name]
		if path.Base(name) == manifest.Filename {
			plan.block(name, "existing ACR manifest competes with root output; use the original source checkout")
		}
		if state.Directory {
			continue
		}
		if state.Link != "" && (within(selected, name) || strings.HasPrefix(name, ".github/")) {
			return plan, refuse("unsafe_path", name, "selected producer and workflow paths must be regular files; symlink traversal is unsupported")
		}
		if (strings.HasSuffix(name, "/.tessl-plugin/plugin.json") || name == ".tessl-plugin/plugin.json" || path.Base(name) == "tile.json") && name != path.Join(selected, ".tessl-plugin/plugin.json") && name != path.Join(selected, "tile.json") {
			plan.block(name, "another authored Tessl package makes root distribution ambiguous; select a repository with one producer package")
		}
	}
	packageRoot := filepath.Join(boundary, filepath.FromSlash(selected))
	packageHandle, err := root.OpenRoot(selected)
	if err != nil {
		return plan, err
	}
	defer func() { err = errors.Join(err, packageHandle.Close()) }()
	sources, err := tesslplugin.ReadRoot(packageHandle)
	if err != nil {
		return plan, err
	}
	if sources.Plugin != nil {
		plan.Report.SourcePackage = sources.Plugin.Name
		plan.Report.SourceVersion = sources.Plugin.Version
	}
	if sources.Tile != nil {
		if plan.Report.SourcePackage == "" {
			plan.Report.SourcePackage = sources.Tile.Name
		}
		if plan.Report.SourceVersion == "" {
			plan.Report.SourceVersion = sources.Tile.Version
		}
	}
	retired := map[string]bool{}
	for _, name := range []string{".tessl-plugin/plugin.json", "tile.json", ".tesslignore", ".tileignore"} {
		full := path.Join(selected, name)
		if state, exists := plan.before[full]; exists && !state.Directory {
			retired[full] = true
			plan.remove(full)
		}
	}
	replacements, err := input.resolve(plan.before, selected, retired)
	if err != nil {
		return plan, err
	}
	fleetWorkflow := ""
	// Delivery files have their own translator and cannot be edited by input.
	for _, name := range sortedPaths(plan.before) {
		state := plan.before[name]
		if state.Directory || retired[name] || consumerFile(name) {
			continue
		}
		if strings.HasPrefix(name, ".github/") && workflowSemantic(state.Content) {
			if strings.HasPrefix(name, ".github/workflows/") && (strings.HasSuffix(name, ".yml") || strings.HasSuffix(name, ".yaml")) {
				switch publisherRoute(state.Content) {
				case patchPublisher:
				case fleetPublisher:
					next, notes, e := translateFleet(state.Content, selected, plan.before)
					if e != nil {
						plan.block(name, "unsupported fleet publication workflow: "+e.Error())
						continue
					}
					if workflowSemantic(next) {
						plan.block(name, "translated fleet workflow still contains Tessl operations; migrate this file manually with your own agent while preserving independent jobs")
						continue
					}
					plan.change(name, next, state.Mode)
					fleetWorkflow = name
					plan.Report.Notes = append(plan.Report.Notes, append([]string{"Fleet publication moves to ACR publish-from-branch.yml with the original triggers, permissions, CHANGELOG stamping and auto-bump commit-back. Versions continue from the highest vX.Y.Z tag; the first ACR release uses the --package-version you chose above every Tessl release. Tessl plugin lint and skill review are not carried over; acr validate runs before every release."}, notes...)...)
					continue
				default:
					plan.block(name, "Tessl-dependent workflow is not the recognized standalone publisher; its commands and policy require manual migration")
					continue
				}
				next, e := translateWorkflow(state.Content, selected)
				if e != nil {
					plan.block(name, "unsupported Tessl workflow/review policy: "+e.Error())
					continue
				}
				if len(next) > 0 && workflowSemantic(next) {
					plan.block(name, "retained publisher workflow still contains Tessl operations; migrate this file manually with your own agent while preserving independent jobs")
					continue
				}
				if _, exists := plan.after[publishWorkflowPath]; exists {
					plan.block(publishWorkflowPath, "tag-publish output already exists or multiple publishers select it")
					continue
				}
				if len(next) == 0 {
					plan.remove(name)
				} else {
					plan.change(name, next, state.Mode)
				}
				plan.change(publishWorkflowPath, []byte(publishWorkflow), 0o644)
				plan.Report.Notes = append(plan.Report.Notes, "Publication changes from patch releases on main to explicit v* version tags. Independent tests retain their original triggers. Update agent-plugin.yaml before tagging.")
			} else {
				plan.block(name, "Tessl-dependent file outside the recognized standalone publisher requires manual migration")
			}
			continue
		}
		if strings.HasPrefix(name, ".github/") && within(selected, name) {
			if reason := runtimeSemanticOperation(state.Content); reason != "" {
				plan.blockText(name, reviewedFile{content: state.Content}, operationProblem(reason, state.Content, state.Content, 0), editRestriction(name, selected, state, true, retired), nil)
			}
		}
	}
	if err := validateOutputModes(plan.changes); err != nil {
		return plan, err
	}
	value, compat, mappingErr := tesslplugin.MapRoot(packageHandle, tesslplugin.Options{PackageRoot: packageRoot, DryRun: true, PrivateDestination: destination}, options.Repository, options.PackageVersion)
	if mappingErr != nil {
		findings := tesslplugin.ManualMigrationErrors(mappingErr)
		if len(findings) == 0 {
			return plan, mappingErr
		}
		for _, conversion := range findings {
			name := path.Join(selected, ".tessl-plugin/plugin.json")
			if sources.Plugin == nil {
				name = path.Join(selected, "tile.json")
			}
			if _, exists := plan.before[path.Join(selected, conversion.Field)]; exists {
				name = path.Join(selected, conversion.Field)
			}
			plan.block(name, conversion.Error())
		}
	}
	plan.Report.Package, plan.Report.Version = value.Name, value.Version
	if fleetWorkflow != "" && mappingErr == nil {
		if released := fleetReleased(plan.Report.SourceVersion, plan.before); !semver.IsValid("v"+released) || semver.Compare("v"+value.Version, "v"+released) <= 0 {
			plan.block(fleetWorkflow, fmt.Sprintf("the first ACR release %s would reuse Tessl-released version %s: the fleet commits each published version back to the manifest and auto-bumps past it; rerun with --package-version above the latest version Tessl published", value.Version, released))
		}
	}
	original := value
	var published []string
	if mappingErr == nil {
		published, err = manifest.PlannedPackageFilesFS(packageHandle.FS(), original)
		if err != nil {
			return plan, err
		}
	}
	// Rebase only skill-tree references: these are the paths native adapters
	// materialize across all three agents. References to standalone rules/hooks
	// lack that native path contract and are refused instead of guessed.
	files := map[string]string{}
	roots := []string{".tessl/plugins/" + plan.Report.SourcePackage + "/"}
	checkoutLinks := map[string]bool{}
	declaredRules := map[string][]string{}
	scopeProse := map[string]string{}
	for _, artifact := range artifactRecords(original) {
		if artifact.Kind != "skill" {
			roots = append(roots, artifact.Path, path.Join(selected, artifact.Path))
		}
		if artifact.Kind == "rule" {
			checkoutLinks[artifact.Path] = true
		}
	}
	for _, item := range compat.Lossy {
		if item.Reason == "applyTo-prose" {
			scopeProse[path.Join(selected, strings.TrimSuffix(item.Field, "#applyTo"))] = item.Value
		}
	}
	for _, rule := range original.Artifacts.Rules {
		declaredRules[path.Join(selected, rule.Path)] = rule.Activation.Paths
		if rule.Activation.Mode != manifest.ActivationPaths {
			delete(scopeProse, path.Join(selected, rule.Path))
		}
	}
	for _, skill := range original.Artifacts.Skills {
		relative := skill.Path + "/"
		target := path.Join(selected, skill.Path) + "/"
		roots = append(roots, relative, target)
		// An explicit canonical skill root with a trailing slash has a real
		// native mount (for example, an assertion over all bundled scripts).
		// A partial legacy mount or an arbitrary subdirectory still refuses.
		files[relative], files[target] = target, target
	}
	for _, name := range published {
		for _, skill := range original.Artifacts.Skills {
			if strings.HasPrefix(name, skill.Path+"/") {
				target := path.Join(selected, name)
				files[name] = target
				files[target] = target
				files[".tessl/plugins/"+plan.Report.SourcePackage+"/"+name] = target
			}
		}
	}
	if mappingErr != nil {
		// Mapping may fail before yielding artifacts (for example on a native
		// hook). Source declarations still identify owned references, so check
		// them independently against the snapshotted skill files.
		var specs []tesslplugin.PathSpec
		if sources.Plugin != nil {
			specs = []tesslplugin.PathSpec{sources.Plugin.Rules, sources.Plugin.Skills}
		} else {
			specs = []tesslplugin.PathSpec{sources.Tile.Rules, sources.Tile.Skills}
		}
		for kind, spec := range specs {
			paths := append([]string(nil), spec.List...)
			for _, named := range spec.Named {
				name := named.Path
				if kind == 1 && path.Base(name) == "SKILL.md" {
					name = path.Dir(name)
				}
				paths = append(paths, name)
			}
			if spec.Kind == tesslplugin.PathSpecDirectory {
				directory := path.Join(selected, spec.Directory)
				if state, exists := plan.before[path.Join(directory, "SKILL.md")]; kind == 1 && exists && !state.Directory {
					paths = append(paths, path.Clean(spec.Directory))
				} else {
					for full, state := range plan.before {
						if state.Directory {
							continue
						}
						name := full
						if kind == 1 {
							if path.Base(full) != "SKILL.md" {
								continue
							}
							name = path.Dir(full)
						} else if !strings.HasSuffix(full, ".md") {
							continue
						}
						if path.Dir(name) == directory {
							if selected != "." {
								name = strings.TrimPrefix(name, selected+"/")
							}
							paths = append(paths, name)
						}
					}
				}
			}
			for _, name := range paths {
				roots = append(roots, name, path.Join(selected, name))
				if kind != 1 {
					published = append(published, path.Join(selected, name))
					full := path.Join(selected, name)
					if _, mapped := declaredRules[full]; !mapped {
						declaredRules[full] = nil
					}
					continue
				}
				for full, state := range plan.before {
					if state.Directory || !strings.HasPrefix(full, path.Join(selected, name)+"/") {
						continue
					}
					relative := full
					if selected != "." {
						relative = strings.TrimPrefix(full, selected+"/")
					}
					files[relative], files[full] = full, full
					files[".tessl/plugins/"+plan.Report.SourcePackage+"/"+relative] = full
					published = append(published, full)
				}
			}
		}
		if sources.Plugin != nil {
			hooks := []map[string][]tesslplugin.HookGroup{sources.Plugin.Hooks}
			for _, events := range sources.Plugin.NativeHooks {
				hooks = append(hooks, events)
			}
			for _, events := range hooks {
				for _, groups := range events {
					for _, group := range groups {
						for _, command := range group.Hooks {
							parsed, err := tesslplugin.ParseHookCommand(command.Command, command.Args)
							// An unparseable command supplies no owned path;
							// its source manifest is already a mapping blocker.
							if err == nil {
								roots = append(roots, parsed.Path, path.Join(selected, parsed.Path))
								published = append(published, path.Join(selected, parsed.Path))
							}
						}
					}
				}
			}
		}
	}
	for _, name := range sortedPaths(plan.before) {
		state := plan.before[name]
		if state.Directory || retired[name] || consumerFile(name) || !within(selected, name) || strings.HasPrefix(name, ".github/") {
			continue
		}
		reviewed, ok := replacements[name]
		if !ok {
			reviewed.content = state.Content
		}
		content := reviewed.content
		notice, err := plan.before.distributionNotice(name, selected)
		if err != nil {
			return plan, err
		}
		restriction := editRestriction(name, selected, state, true, retired)
		if notice {
			restriction = "license and notice bytes must stay unchanged"
		}
		relative := name
		if selected != "." {
			relative = strings.TrimPrefix(name, selected+"/")
		}
		checkoutData := false
		switch relative {
		case ".gitignore", "CHANGELOG.md", "README.md", "pyrightconfig.json":
			checkoutData = state.Mode&0o111 == 0 && !slices.Contains(published, relative) && !slices.Contains(published, name)
		}
		archives, notes, err := reviewed.changelogArchives(name, state.Content, checkoutData && relative == "CHANGELOG.md", plan.Report.SourceVersion)
		if err != nil {
			return plan, err
		}
		plan.Report.Notes = append(plan.Report.Notes, notes...)
		blockedFile := false
		var originalSpans []sourceSpan
		var scannedOriginal bool
		block := func(err error) {
			blockedFile = true
			var problem *sourceProblem
			if !errors.As(err, &problem) {
				plan.block(name, err.Error())
				return
			}
			if ok && !scannedOriginal && problem.restriction == "" {
				scannedOriginal = true
				original := state.Content
				if _, declared := declaredRules[name]; declared {
					if _, body, hasHeader := tesslplugin.SplitRuleFrontmatter(original); hasHeader {
						original = body
					}
				}
				base := len(state.Content) - len(original)
				if found := producerOperations(name, relative, original, statementContext{notice, checkoutData, state.Mode&0o111 != 0}, base); found != nil {
					originalSpans = append(originalSpans, found.spans...)
				}
				_, err := plan.rewriteProducerFile(relative, checkoutData, original, files, roots, checkoutLinks, base, nil)
				var found *sourceProblem
				if errors.As(err, &found) {
					originalSpans = append(originalSpans, found.spans...)
					originalSpans = append(originalSpans, found.laterSpans...)
				}
			}
			plan.blockText(name, reviewed, problem, restriction, originalSpans)
		}
		var header, prefix []byte
		if globs, declared := declaredRules[name]; declared {
			if metadata, body, ok := tesslplugin.SplitRuleFrontmatter(content); ok {
				header, content = content[:len(content)-len(body)], body
				prefix, err = rewriteRuleActivation(header, metadata, scopeProse[name], globs, files, roots)
				if err != nil {
					block(err)
				}
			}
		}
		if problem := producerOperations(name, relative, content, statementContext{notice, checkoutData, state.Mode&0o111 != 0}, len(header)); problem != nil {
			block(problem)
		}
		next, err := plan.rewriteProducerFile(relative, checkoutData, content, files, roots, checkoutLinks, len(header), archives)
		if err != nil {
			block(err)
			continue
		}
		if header != nil {
			next = slices.Concat(header, prefix, next)
		}
		if !bytes.Equal(state.Content, next) {
			if notice {
				if !blockedFile {
					plan.block(name, "owned reference in license/notice text cannot be rewritten while preserving its bytes")
				}
				continue
			}
			if !utf8.Valid(state.Content) {
				plan.block(name, "owned references in binary content cannot be safely rewritten")
				continue
			}
			plan.change(name, next, state.Mode)
		}
	}
	for _, hook := range value.Artifacts.Hooks {
		for _, arg := range hook.Args {
			updated, e := packageref.RewriteFiles([]byte(arg), files, roots, nil)
			if e != nil || string(updated) != arg || runtimeSemanticOperation([]byte(arg)) != "" {
				plan.block(path.Join(selected, hook.Path), "hook argument contains an owned or Tessl-dependent path; native argument-path translation requires manual migration")
			}
		}
	}
	prefixArtifacts(&value, selected)
	value.Source.TesslIdentity = ""
	if mappingErr == nil {
		plan.Report.PublishedFiles, err = manifest.PlannedPackageFilesFS(root.FS(), value)
		if err != nil {
			return plan, err
		}
	} else {
		// Semantic mapping failures leave source declarations available. Use
		// their file inventory to check notices and retired metadata too, without
		// treating an incomplete converted manifest as a valid distribution.
		for _, name := range sortedPaths(plan.before) {
			if plan.before[name].Directory || path.Dir(name) != "." || !manifest.IsRootLicense(name) {
				continue
			}
			if _, err := plan.before.distributionNotice(name, selected); err != nil {
				return plan, err
			}
			published = append(published, name)
		}
		plan.Report.PublishedFiles = published
	}
	sort.Strings(plan.Report.PublishedFiles)
	if err := manifest.ValidateDistributionPaths(plan.Report.PublishedFiles); err != nil {
		return plan, err
	}
	publishedSet := map[string]bool{}
	for _, name := range plan.Report.PublishedFiles {
		publishedSet[name] = true
		if excluded(name) || sensitiveFile(name) {
			plan.recordBlocker(Blocker{Path: name, Reason: "protected consumer state or local environment file is in the published inventory", Remedy: "Reviewed input cannot change distribution ownership; keep this file outside the published artifact tree before converting."})
		}
		if retired[name] {
			plan.block(name, "retired producer metadata is inside a published artifact tree")
		}
	}
	for _, name := range sortedPaths(plan.before) {
		if plan.before[name].Directory {
			continue
		}
		notice, err := plan.before.distributionNotice(name, selected)
		if err != nil {
			return plan, err
		}
		if notice && !publishedSet[name] {
			plan.block(name, "required license/notice file is outside the published inventory; place it at a supported root license path or inside a declared artifact before clean conversion")
		}
	}
	if err := validateOutputModes(plan.changes); err != nil {
		return plan, err
	}
	if len(plan.Report.Blockers) > 0 {
		return plan, plan.blocked()
	}
	rendered, err := yaml.Marshal(value)
	if err != nil {
		return plan, err
	}
	plan.Report.Notes = append(plan.Report.Notes, ignoreRetirementNotes(compat.Ignored, published)...)
	// Preserve attribution encoded only in the retired manifests as YAML comments
	// in the distributed root manifest. JSON quoting preserves literal newlines.
	var provenance strings.Builder
	sourceRepository := ""
	if sources.Plugin != nil {
		sourceRepository = sources.Plugin.Repository
	}
	if sourceRepository == "" && sources.Tile != nil {
		sourceRepository = sources.Tile.Repository
	}
	for _, field := range []struct{ name, value string }{{"name", plan.Report.SourcePackage}, {"repository", sourceRepository}} {
		if field.value != "" {
			encoded, e := json.Marshal(field.value)
			if e != nil {
				return plan, e
			}
			fmt.Fprintf(&provenance, "# Original %s: %s\n", field.name, encoded)
		}
	}
	for _, loss := range compat.Lossy {
		if loss.Reason == "provenance" {
			encoded, e := json.Marshal(loss.Value)
			if e != nil {
				return plan, e
			}
			fmt.Fprintf(&provenance, "# Original %s: %s\n", loss.Field, encoded)
		}
	}
	rendered = append([]byte(provenance.String()), rendered...)
	plan.change(manifest.Filename, rendered, 0o644)
	plan.Report.Artifacts = artifactRecords(value)
	sort.Slice(plan.changes, func(i, j int) bool { return plan.changes[i].Path < plan.changes[j].Path })
	if err := plan.sealReceipt(); err != nil {
		return plan, err
	}
	for i := range plan.Report.Changes {
		change := &plan.Report.Changes[i]
		if _, reviewed := replacements[change.Path]; reviewed {
			change.Before, change.After, change.Diff, change.Redacted = "", "", "", true
		}
	}
	// Recheck every input after all parser/inventory reads, before yielding a plan.
	current, err := snapshot(root, selected)
	if err != nil {
		return plan, err
	}
	if !matches(plan.before, current) {
		return plan, refuse("source_changed", boundary, "source changed during planning; rerun the dry-run")
	}
	return plan, nil
}

func resume(plan Plan, state fileState) (Plan, error) {
	const invalidReceipt = "invalid receipt; restore the original receipt or source checkout"
	var header struct {
		SchemaVersion *int           `json:"schemaVersion"`
		InputDigest   jsontext.Value `json:"conversionInputSha256"`
	}
	if err := jsonv2.Unmarshal(state.Content, &header); err != nil || header.SchemaVersion == nil {
		return plan, refuse("receipt_conflict", ReceiptPath, invalidReceipt)
	}
	version := *header.SchemaVersion
	// Released deterministic schema-2 receipts included zero-valued agent
	// options. Accepted receipts are rewritten without rebuilding their evidence.
	var legacy struct {
		receipt
		Options struct {
			Options
			Agent               string `json:"agent"`
			AcceptAgentWidening bool   `json:"acceptAgentWidening"`
		} `json:"options"`
		AgentRuns     []json.RawMessage `json:"agentRuns"`
		PolicyChanges []json.RawMessage `json:"policyChanges"`
	}
	var current receiptV4
	rec := &current.receipt
	var target any
	switch version {
	case 2:
		target = &legacy
	case 3:
		target = rec
	case currentReceiptVersion:
		target = &current
	default:
		return plan, refuse("receipt_conflict", ReceiptPath, fmt.Sprintf("receipt schema version %d is not supported; current schema version is %d. Restore the original receipt or source checkout.", version, currentReceiptVersion))
	}
	if err := jsonv2.Unmarshal(state.Content, target, jsonv2.RejectUnknownMembers(true)); err != nil {
		return plan, refuse("receipt_conflict", ReceiptPath, invalidReceipt)
	}
	// Only omission means unbound. A present null or empty digest is invalid.
	if version == currentReceiptVersion && len(header.InputDigest) != 0 && current.InputDigest == "" {
		return plan, refuse("receipt_conflict", ReceiptPath, invalidReceipt)
	}
	if legacy.Options.Agent != "" || legacy.Options.AcceptAgentWidening || len(legacy.AgentRuns) != 0 || len(legacy.PolicyChanges) != 0 {
		return plan, refuse("receipt_conflict", ReceiptPath, "receipt came from the removed agent path; restart from the original source checkout and migrate the remaining files manually before rerunning deterministic conversion")
	}
	if version == 2 {
		*rec = legacy.receipt
		rec.Options = legacy.Options.Options
		rec.SchemaVersion = 3
	}
	if current.InputDigest != plan.inputDigest {
		if current.InputDigest == "" {
			return plan, refuse("receipt_conflict", ReceiptPath, "receipt has no conversion input binding; omit --conversion-input or restore the original source for a different migration")
		}
		return plan, refuse("receipt_conflict", ReceiptPath, "conversion input differs; rerun with the same --conversion-input bytes or restore the original source for a different migration")
	}
	if rec.Options != plan.options || rec.Output == nil || rec.Package == "" || rec.SourcePackage == "" {
		return plan, refuse("receipt_conflict", ReceiptPath, "receipt conversion options or required fields differ; restore the original source for a different migration")
	}
	if !matches(rec.Output, receiptFingerprints(plan.before)) {
		return plan, refuse("receipt_conflict", ReceiptPath, "converted output was edited, added or removed; restore it before rerunning this migration")
	}
	plan.Report.Current = true
	plan.Report.SourcePackage, plan.Report.SourceVersion = rec.SourcePackage, rec.SourceVersion
	plan.Report.Package, plan.Report.Version = rec.Package, rec.Version
	plan.Report.PublishedFiles, plan.Report.Artifacts = rec.PublishedFiles, rec.Artifacts
	if version == 2 {
		data, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			return plan, err
		}
		plan.receipt = append(data, '\n')
		plan.changes = []Change{makeChange(ReceiptPath, state, plan.receipt, state.Mode, true, false)}
		plan.Report.Changes = append([]Change(nil), plan.changes...)
		plan.Report.Notes = append(plan.Report.Notes, "Would upgrade .acr-producer-migration.json from schema 2 to 3.")
	}
	return plan, nil
}

func (p *Plan) block(name, reason string) {
	remedy := "Reviewed input cannot resolve this structural or metadata issue; address the reported issue separately before converting."
	var lines []int
	if strings.HasPrefix(name, ".github/") {
		remedy = "Reviewed input cannot edit workflow or delivery files; migrate the reported behavior separately."
		data := p.before[name].Content
		lines = operationLines(data)
	}
	p.recordBlocker(Blocker{Path: name, Reason: reason, Lines: lines, Remedy: remedy})
}

const replacementRemedy = "Record a reviewed replacement in a JSON file outside the checkout, then rerun with --conversion-input PATH --dry-run."

func (p *Plan) blockText(name string, file reviewedFile, problem *sourceProblem, restriction string, originalSpans []sourceSpan) {
	if problem.restriction != "" {
		restriction = problem.restriction
	}
	if strings.EqualFold(path.Ext(name), ".md") {
		if _, body, ok := tesslplugin.SplitRuleFrontmatter(file.content); ok && len(problem.spans) > 0 && problem.spans[0].end <= len(file.content)-len(body) {
			if restriction == "" {
				restriction = "Markdown frontmatter is not editable"
			}
		}
	}
	remedy := replacementRemedy
	if restriction != "" {
		// Reviewed replacements cannot change restricted source locations.
		originalSpans = problem.spans
	}
	lines, fields := file.locations(p.before[name].Content, problem.spans, originalSpans)
	if len(fields) > 0 {
		remedy = "Correct the listed --conversion-input fields"
		if len(lines) > 0 {
			remedy += " and use reviewed replacements for the listed source lines"
		}
		remedy += ", then rerun with --dry-run."
	}
	if restriction != "" {
		remedy = "Reviewed input cannot resolve this because " + restriction + "; address the reported issue separately."
	}
	p.recordBlocker(Blocker{Path: name, Reason: problem.reason, Lines: lines, InputFields: fields, Remedy: remedy})
}

func (p *Plan) recordBlocker(next Blocker) {
	for _, blocker := range p.Report.Blockers {
		if blocker.Path == next.Path && blocker.Remedy == next.Remedy && slices.Equal(blocker.InputFields, next.InputFields) {
			return
		}
	}
	p.Report.Blockers = append(p.Report.Blockers, next)
}
func (p *Plan) blocked() error {
	sort.SliceStable(p.Report.Blockers, func(i, j int) bool { return p.Report.Blockers[i].Path < p.Report.Blockers[j].Path })
	files := 1
	for i := 1; i < len(p.Report.Blockers); i++ {
		if p.Report.Blockers[i-1].Path != p.Report.Blockers[i].Path {
			files++
		}
	}
	return refuse("unsupported_semantic_conversion", p.Report.Blockers[0].Path, fmt.Sprintf("%d file(s) block conversion; see each file's next action", files))
}
func (p *Plan) change(name string, data []byte, mode uint32) {
	p.recordChange(name, data, mode, false)
}
func (p *Plan) remove(name string) {
	p.recordChange(name, nil, 0, true)
}
func (p *Plan) recordChange(name string, data []byte, mode uint32, remove bool) {
	before, exists := p.before[name]
	c := makeChange(name, before, data, mode, exists, remove)
	for i, existing := range p.changes {
		if existing.Path == name {
			p.changes[i] = c
			goto updated
		}
	}
	p.changes = append(p.changes, c)
updated:
	if remove {
		delete(p.after, name)
	} else {
		p.after[name] = fileState{Content: data, Mode: mode, Digest: digest(data)}
	}
}
func makeChange(name string, before fileState, data []byte, mode uint32, exists, remove bool) Change {
	operation := "modify"
	if !exists {
		operation = "create"
	}
	if remove {
		operation = "remove"
	}
	return Change{Path: name, Operation: operation, Before: string(before.Content), After: string(data), BeforeMode: before.Mode, AfterMode: mode, Diff: exactDiff(name, string(before.Content), string(data))}
}

func unsupportedFileMode(name, operation string) error {
	return refuse("unsupported_file_mode", name, operation+" requires a fresh regular file at mode 000; ACR cannot preserve access needed for verification at this mode. Retain the original source; this conversion is unsupported")
}

func validateOutputModes(changes []Change) error {
	for _, change := range changes {
		if (change.Operation == "create" || change.Operation == "modify") && change.AfterMode == 0 {
			return unsupportedFileMode(change.Path, change.Operation)
		}
	}
	return nil
}
func sortedPaths(t tree) []string {
	names := make([]string, 0, len(t))
	for name := range t {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
func within(selected, name string) bool {
	return selected == "." || strings.HasPrefix(name, selected+"/")
}
func consumerFile(name string) bool {
	switch path.Base(name) {
	case "AGENTS.md", "CLAUDE.md", "tessl.json", "tessl-lock.json", "tessl-package.json", "agents.yaml":
		return !strings.Contains(name, "/skills/") && !strings.HasPrefix(name, "skills/")
	}
	return false
}

// Classify relative to the original source package; metadata retains repository paths.
func distributionNotice(name, selected string, modeOf func(string) (fs.FileMode, error)) (bool, error) {
	relative := name
	if selected != "." && selected != "" {
		relative = strings.TrimPrefix(name, selected+"/")
	}
	if path.Dir(relative) == "." && manifest.IsRootLicense(relative) {
		if modeOf == nil {
			return true, nil
		}
		return manifest.CheckRootLicense(relative, func(string) (fs.FileMode, error) { return modeOf(name) })
	}
	base := strings.ToUpper(path.Base(relative))
	// Protection includes conventional notices even when implicit shipping does not.
	for _, prefix := range []string{"LICENSE", "LICENCE", "COPYING", "UNLICENSE", "NOTICE", "COPYRIGHT", "AUTHORS"} {
		if base == prefix || strings.HasPrefix(base, prefix+".") || strings.HasPrefix(base, prefix+"-") {
			return true, nil
		}
	}
	return false, nil
}

func prefixArtifacts(m *manifest.Manifest, prefix string) {
	for i := range m.Artifacts.Skills {
		m.Artifacts.Skills[i].Path = path.Join(prefix, m.Artifacts.Skills[i].Path)
	}
	for i := range m.Artifacts.Rules {
		m.Artifacts.Rules[i].Path = path.Join(prefix, m.Artifacts.Rules[i].Path)
	}
	for i := range m.Artifacts.Hooks {
		m.Artifacts.Hooks[i].Path = path.Join(prefix, m.Artifacts.Hooks[i].Path)
	}
	for i := range m.Artifacts.Scripts {
		m.Artifacts.Scripts[i].Path = path.Join(prefix, m.Artifacts.Scripts[i].Path)
	}
}
func artifactRecords(m manifest.Manifest) []tesslplugin.ArtifactRecord {
	result := []tesslplugin.ArtifactRecord{}
	for _, v := range m.Artifacts.Rules {
		result = append(result, tesslplugin.ArtifactRecord{ID: v.ID, Kind: "rule", Path: v.Path})
	}
	for _, v := range m.Artifacts.Skills {
		result = append(result, tesslplugin.ArtifactRecord{ID: v.ID, Kind: "skill", Path: v.Path})
	}
	for _, v := range m.Artifacts.Hooks {
		result = append(result, tesslplugin.ArtifactRecord{ID: v.ID, Kind: "hook", Path: v.Path, Event: string(v.Event)})
	}
	return result
}

func ignoreRetirementNotes(ignored []tesslplugin.IgnoredItem, published []string) []string {
	var notes []string
	for _, item := range ignored {
		var matches []string
		pattern := strings.TrimPrefix(item.Path, "/")
		for _, name := range published {
			matched, err := path.Match(pattern, name)
			if err != nil {
				notes = append(notes, fmt.Sprintf("Retired .%s entry %q cannot be evaluated as a simple glob: %v. Review the complete publishedFiles inventory.", item.Reason, item.Path, err))
				break
			}
			// These are disclosed literal/directory/simple-glob matches, not a
			// reimplementation of Tessl ignore rules (negation and ** included).
			if matched || name == strings.TrimSuffix(pattern, "/") || strings.HasPrefix(name, strings.TrimSuffix(pattern, "/")+"/") {
				matches = append(matches, name)
			}
		}
		notes = append(notes, fmt.Sprintf("Retired .%s entry %q no longer filters publication. Literal, directory or simple-glob matches in publishedFiles: %v. Review the complete inventory for other ignore syntax.", item.Reason, item.Path, matches))
	}
	return notes
}

func (plan *Plan) sealReceipt() error {
	if err := validateOutputModes(plan.changes); err != nil {
		return err
	}
	rec := receiptV4{
		receipt: receipt{
			SchemaVersion: currentReceiptVersion, Options: plan.options, SourcePackage: plan.Report.SourcePackage, SourceVersion: plan.Report.SourceVersion,
			Package: plan.Report.Package, Version: plan.Report.Version, PublishedFiles: plan.Report.PublishedFiles, Artifacts: plan.Report.Artifacts,
			Source: receiptFingerprints(plan.before), Output: receiptFingerprints(plan.after),
		},
		InputDigest: plan.inputDigest,
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	plan.receipt = append(data, '\n')
	sort.Slice(plan.changes, func(i, j int) bool { return plan.changes[i].Path < plan.changes[j].Path })
	plan.Report.Changes = append([]Change(nil), plan.changes...)
	plan.Report.Changes = append(plan.Report.Changes, makeChange(ReceiptPath, fileState{}, plan.receipt, 0o600, false, false))
	return nil
}
