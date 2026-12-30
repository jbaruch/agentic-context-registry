package adapter

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

type ruleBundleContributions struct {
	cursorReadsRoot bool
	items           []PlanItem
	outputs         []Output
}

type instructionRoot struct {
	adapterID string
	path      string
}

// RetainedRuleError identifies an omitted writer whose rule is still in use.
type RetainedRuleError struct {
	Path, Adapter    string
	UnrecordedBlocks []string
}

func (e *RetainedRuleError) Error() string {
	if len(e.UnrecordedBlocks) != 0 {
		return fmt.Sprintf("Package blocks absent from the ledger: %s. Restore the previous realization ledger or back up the listed files and remove only the reviewed spans with these IDs, then run a full realization", strings.Join(e.UnrecordedBlocks, ", "))
	}
	return fmt.Sprintf("this selection keeps package rules in %s owned by %s; add --agent %s or run without --agent", e.Path, e.Adapter, e.Adapter)
}

// buildRuleBundles plans package rule blocks for the selected adapters.
// visible names every agent whose instruction files the project keeps:
// configured, selected and retained. Grok and Copilot read their files, and
// Cursor reads root AGENTS.md, so when one of them is visible or selected the
// hosts are planned across every visible Markdown adapter and refused there,
// while only selected adapters receive outputs. That keeps an --agent subset
// from writing a copy the whole project would refuse.
func (coordinator *Coordinator) buildRuleBundles(ctx context.Context, project Snapshot, packages []Package) (map[string]ruleBundleContributions, error) {
	source := coordinator.ProjectInstructions
	visible, configured := coordinator.visible, coordinator.configured

	selected := make(map[string]bool)
	for _, candidate := range coordinator.adapters {
		selected[candidate.Descriptor().ID] = true
	}
	planned := selected
	if len(source) != 0 || selected["antigravity"] || selected["claude-code"] && slices.Contains(visible, "antigravity") || slices.ContainsFunc([]string{"cursor", "grok", "copilot"}, func(id string) bool {
		return selected[id] || slices.Contains(visible, id)
	}) {
		planned = maps.Clone(selected)
		for _, id := range visible {
			planned[id] = true
		}
	}
	packages = slices.DeleteFunc(SortedPackages(packages), func(pkg Package) bool { return len(pkg.Manifest.Artifacts.Rules) == 0 })
	if len(source) == 0 && len(packages) == 0 {
		return nil, nil
	}
	hosts, err := planRuleHosts(project, planned, coordinator.compiler, sourceCandidates(source, planned), selected, configured)
	if err != nil {
		return nil, err
	}
	result := make(map[string]ruleBundleContributions)
	var importedOwner string
	importedPath := "AGENTS.md"
	if len(source) != 0 {
		for _, id := range []string{"codex", "claude-code", "grok", "copilot", "cursor", "antigravity"} {
			if !slices.Contains(configured, id) && (len(configured) > 0 || !selected[id]) {
				continue
			}
			if !selected[id] && (selected["claude-code"] || selected["cursor"]) {
				importedOwner = id
			}
			if selected[id] || importedOwner == id {
				addProjectBlock(result, id, "AGENTS.md", "project-instructions", source)
			} else if len(selected) != 0 {
				if _, err := readRuleInstructionRoot(project, "AGENTS.md"); errors.Is(err, fs.ErrNotExist) {
					return nil, diagnostic.WithAdvice(fmt.Errorf("source-mode host AGENTS.md is missing"), fmt.Sprintf("run a full %s or include its owner with --agent %s", cli.ProjectCommand(ProjectDirectory(project), "acr", "realize"), id))
				} else if err != nil {
					return nil, err
				}
			}
			if id != "cursor" || len(planned) > 1 {
				hosts = []ruleHost{{owner: id, path: "AGENTS.md", shared: true}}
			}
			break
		}
		if selected["claude-code"] {
			addProjectBlock(result, "claude-code", "CLAUDE.md", "project-instructions-import", []byte("@AGENTS.md"))
		}
	}
	for _, target := range hosts {
		host, ownerAdapter := target.path, target.owner
		if target.shared && selected["cursor"] {
			bundle := result["cursor"]
			bundle.cursorReadsRoot = true
			result["cursor"] = bundle
		}
		if target.importLine != "" {
			if selected["claude-code"] {
				addRuleBlock(result, ownerAdapter, host, claudeImportOwner, []byte(target.importLine), false)
			}
			continue
		}
		if target.viaImport && !selected[ownerAdapter] && selected["claude-code"] {
			ownerAdapter = "claude-code"
			if kept, ok := findLedgerTarget(coordinator.carried, host); ok {
				importedPath, importedOwner = host, kept.Entries[0].Adapter
				ownerAdapter = importedOwner
			}
		}
		if importedOwner == "" && !selected[ownerAdapter] && selected["cursor"] && target.shared {
			ownerAdapter = "cursor" // The caller refuses a carried owner before rendering.
		}
		if !selected[ownerAdapter] && importedOwner != ownerAdapter {
			// The host belongs to an agent this run leaves alone.
			continue
		}
		if target.shared && planned["claude-code"] && !selected["claude-code"] &&
			(planned["cursor"] || planned["grok"] || planned["copilot"]) {
			if err := checkRetainedClaudeRules(project, host, coordinator.carried, coordinator.compiler, packages); err != nil {
				return nil, err
			}
		}
		if kept, ok := findLedgerTarget(coordinator.carried, host); ok && ownerAdapter != importedOwner {
			return nil, &RetainedRuleError{Path: host, Adapter: kept.Entries[0].Adapter}
		}
		for _, pkg := range packages {
			if target.shared && !selected["cursor"] {
				if err := checkRetainedCursorRules(coordinator.carried, host, pkg.Source); err != nil {
					return nil, err
				}
			}
			tree := nativeSkillsRoot(coordinator.adapters, ownerAdapter)
			if importedOwner == ownerAdapter {
				tree = coordinator.skillLayout.Tree(ownerAdapter)
			}
			references, err := PackageSkillReferences(pkg, tree)
			if err != nil {
				return nil, err
			}
			body, err := renderRuleBundle(pkg, references)
			if err != nil {
				return nil, err
			}
			owner := OwnerRef{
				Source: pkg.Source, ArtifactID: packageRulesID(pkg.Source), SourcePath: manifest.Filename, Kind: ArtifactRule,
			}
			addRuleBlock(result, ownerAdapter, host, owner, body, false)
		}
	}
	if importedOwner != "" {
		// A selected reader cannot rewrite another adapter's blocks.
		// Compare the same candidate that the owning adapter would publish.
		root, err := readRuleInstructionRoot(project, importedPath)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, diagnostic.WithAdvice(fmt.Errorf("imported host %s is missing", importedPath), fmt.Sprintf("run a full %s or include its owner with --agent %s", cli.ProjectCommand(ProjectDirectory(project), "acr", "realize"), importedOwner))
		}
		if err != nil {
			return nil, err
		}
		request := MarkdownCompileRequest{Target: SharedTarget{Path: importedPath, Observed: &root}}
		if target, ok := findLedgerTarget(coordinator.carried, importedPath); ok {
			request.Target.Previous = &target
		}
		for _, output := range result[importedOwner].outputs {
			for _, insertion := range output.Markdown {
				insertion.AdapterID = importedOwner
				request.Desired = append(request.Desired, insertion)
			}
		}
		comparison, err := coordinator.compiler.CompileMarkdown(ctx, request)
		if err != nil {
			return nil, err
		}
		if comparison.Candidate == nil || !bytes.Equal(comparison.Candidate.Content, root.Content) {
			return nil, &RetainedRuleError{Path: importedPath, Adapter: importedOwner}
		}
		delete(result, importedOwner)
	}
	for adapterID, bundle := range result {
		sort.Slice(bundle.items, func(left, right int) bool {
			return contributionKey(contribution{Target: bundle.items[left].Target, Kind: bundle.items[left].Kind, Mode: bundle.items[left].Mode, Owner: bundle.items[left].Owner}) <
				contributionKey(contribution{Target: bundle.items[right].Target, Kind: bundle.items[right].Kind, Mode: bundle.items[right].Mode, Owner: bundle.items[right].Owner})
		})
		sort.Slice(bundle.outputs, func(left, right int) bool {
			if bundle.outputs[left].Target != bundle.outputs[right].Target {
				return bundle.outputs[left].Target < bundle.outputs[right].Target
			}
			return bundle.outputs[left].Markdown[0].BlockID < bundle.outputs[right].Markdown[0].BlockID
		})
		result[adapterID] = bundle
	}
	return result, nil
}

func checkRetainedClaudeRules(project Snapshot, sharedRoot string, carried realize.Ledger, compiler SharedCompiler, packages []Package) error {
	active := map[string]bool{}
	for _, pkg := range packages {
		active[CanonicalMarkdownBlockID(OwnerRef{Source: pkg.Source, ArtifactID: packageRulesID(pkg.Source)}, "claude-code")] = true
	}
	refusal := &RetainedRuleError{Adapter: "claude-code"}
	seen := map[string]bool{}
	for _, candidate := range []string{"CLAUDE.md", ".claude/CLAUDE.md"} {
		file, err := readRuleInstructionRoot(project, candidate)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		host := file.Path
		if host == sharedRoot || seen[host] {
			continue
		}
		seen[host] = true
		if !bytes.Contains(file.Content, []byte("<!-- acr:begin ")) {
			continue
		}
		reader, ok := compiler.(interface {
			PackageRuleBlockIDs(string, []byte, string) ([]string, error)
		})
		if !ok {
			return fmt.Errorf("shared preservation compiler cannot inspect package rule blocks in %s", host)
		}
		ids, err := reader.PackageRuleBlockIDs(host, file.Content, "claude-code")
		if err != nil {
			return err
		}
		recorded := map[string]bool{}
		kept, _ := findLedgerTarget(carried, host)
		for _, entry := range kept.Entries {
			owner := OwnerRef{Source: entry.Source, ArtifactID: entry.ArtifactID}
			recorded[CanonicalMarkdownBlockID(owner, entry.Adapter)] = true
		}
		for _, id := range ids {
			if active[id] {
				refusal.Path = host
			}
			if !recorded[id] {
				refusal.UnrecordedBlocks = append(refusal.UnrecordedBlocks, host+" "+id)
			}
		}
	}
	if refusal.Path != "" {
		return refusal
	}
	return nil
}

func checkRetainedCursorRules(carried realize.Ledger, host, source string) error {
	for _, target := range carried.Targets {
		legacy := strings.HasPrefix(target.Path, ".cursor/rules/")
		if target.Path != host && !legacy {
			continue
		}
		for _, entry := range target.Entries {
			if entry.Adapter == "cursor" && entry.Source == source && (legacy || IsPackageRulesID(entry.ArtifactID)) {
				return &RetainedRuleError{Path: target.Path, Adapter: "cursor"}
			}
		}
	}
	return nil
}

// ProjectInstructionSource reads the opt-in file in a Git worktree.
func ProjectInstructionSource(ctx context.Context, root *os.Root) ([]byte, error) {
	info, err := root.Lstat(realize.ProjectInstructionsPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, nil
	}
	if _, found, err := realize.GitProjectPrefix(ctx, root); err != nil || !found {
		return nil, err
	}
	file, err := SnapshotFromRoot(root).ReadFile(realize.ProjectInstructionsPath)
	return file.Content, err
}

func sourceCandidates(source []byte, planned map[string]bool) map[string][]byte {
	if len(source) == 0 {
		return nil
	}
	candidates := map[string][]byte{"AGENTS.md": source}
	if planned["claude-code"] {
		candidates["CLAUDE.md"] = []byte("@AGENTS.md\n")
	}
	return candidates
}

const ProjectBlockSource = "github:jbaruch/agentic-context-registry"

func addProjectBlock(result map[string]ruleBundleContributions, id, target, artifact string, body []byte) {
	owner := OwnerRef{Source: ProjectBlockSource, ArtifactID: artifact, SourcePath: "AGENTS.source.md", Kind: ArtifactRule}
	addRuleBlock(result, id, target, owner, body, true)
}

func addRuleBlock(result map[string]ruleBundleContributions, id, target string, owner OwnerRef, body []byte, projectHost bool) {
	bundle := result[id]
	bundle.items = append(bundle.items, PlanItem{Owner: owner, Target: target, Kind: OutputMarkdownInclude, Mode: 0o644})
	bundle.outputs = append(bundle.outputs, Output{
		Target: target, Kind: OutputMarkdownInclude, Mode: 0o644,
		Markdown: []MarkdownInsertion{{Owner: owner, BlockID: CanonicalMarkdownBlockID(owner, id), Body: body, projectHost: projectHost}},
	})
	result[id] = bundle
}

// ruleHost is one instruction file that receives package rule blocks and the
// adapter that owns it.
type ruleHost struct {
	owner      string
	path       string
	shared     bool
	viaImport  bool
	importLine string
}

var claudeImportOwner = OwnerRef{Source: ProjectBlockSource, ArtifactID: "shared-rule-import", SourcePath: "agents.yaml", Kind: ArtifactRule}

// visibleRuleHostError identifies an instruction host a consumer cannot load exactly once.
type visibleRuleHostError struct {
	kind    ConflictKind
	message string
	agents  []string
}

func (err *visibleRuleHostError) Error() string { return err.message }

func visibleRuleHostErrorf(agent string, kind ConflictKind, roots []instructionRoot, format string, arguments ...any) error {
	agents := []string{agent}
	for _, root := range roots {
		if !slices.Contains(agents, root.adapterID) {
			agents = append(agents, root.adapterID)
		}
	}
	return &visibleRuleHostError{kind: kind, message: fmt.Sprintf(format, arguments...), agents: agents}
}

// ProjectDirectory returns the checkout represented by the snapshot.
func ProjectDirectory(project Snapshot) string {
	if rooted, ok := project.(interface{ RootPath() string }); ok {
		return rooted.RootPath()
	}
	return "."
}

// RealizeCommand retains the selection of the run that supplied the snapshot.
func RealizeCommand(project Snapshot, args ...string) string {
	var agents []string
	if rooted, ok := project.(*RootSnapshot); ok {
		agents = rooted.agents
	}
	return cli.AgentProjectCommand(ProjectDirectory(project), agents, "realize", args...)
}

// planRuleHosts decides where package rules land for the planned Markdown
// adapters, from the project's instruction files and their imports. It is the
// whole of the decision that does not depend on a package, so
// RuleHostConflicts answers from it before any package is resolved.
func planRuleHosts(project Snapshot, planned map[string]bool, compiler SharedCompiler, candidates map[string][]byte, selected map[string]bool, configured []string) ([]ruleHost, error) {
	var roots []instructionRoot
	var claudeRoots []string
	var codexHost string
	if planned["claude-code"] {
		var err error
		claudeRoots, err = existingInstructionRoots(project, []string{"CLAUDE.md", ".claude/CLAUDE.md"}, "CLAUDE.md")
		if err != nil {
			return nil, err
		}
		if candidates != nil && !slices.Contains(claudeRoots, "CLAUDE.md") {
			claudeRoots = append(claudeRoots, "CLAUDE.md")
		}
	}
	if planned["codex"] {
		codexRoots, err := existingInstructionRoots(project, []string{"AGENTS.override.md", "AGENTS.md"}, "AGENTS.md")
		if err != nil {
			return nil, err
		}
		codexHost = codexRoots[0]
		if candidates != nil && strings.EqualFold(codexHost, "AGENTS.override.md") {
			return nil, fmt.Errorf("%s hides AGENTS.md from Codex. Preserve any override instructions in AGENTS.source.md and remove %s", codexHost, codexHost)
		}
		roots = append(roots, instructionRoot{adapterID: "codex", path: codexHost})
	}
	sharedRoot := "AGENTS.md"
	if planned["cursor"] || planned["antigravity"] || planned["copilot"] || planned["grok"] {
		var err error
		sharedRoot, err = SharedRuleRoot(project)
		if err != nil {
			return nil, err
		}
	}
	// Grok loads every instruction file it finds. A second copy would show
	// the same rules twice, so Grok adds a root only when it is the only
	// Markdown adapter and then keeps a single host.
	var grokFiles []string
	if planned["grok"] {
		var err error
		if grokFiles, err = instructionFiles(project, grokInstructionNames); err != nil {
			return nil, err
		}
	}
	if planned["grok"] && !planned["claude-code"] && !planned["codex"] {
		root := sharedRoot
		if len(grokFiles) != 0 && !planned["cursor"] && !planned["antigravity"] {
			root = grokFiles[0]
		}
		roots = append(roots, instructionRoot{adapterID: "grok", path: root})
	}
	if planned["copilot"] && len(roots) == 0 && len(claudeRoots) == 0 {
		roots = append(roots, instructionRoot{adapterID: "copilot", path: sharedRoot})
	}
	if planned["cursor"] {
		if len(roots) == 0 && len(claudeRoots) == 0 && !planned["antigravity"] && candidates == nil {
			return nil, nil // Native MDC has no Markdown imports to validate.
		}
		roots = append(roots, instructionRoot{"cursor", sharedRoot})
	}
	if planned["antigravity"] {
		roots = append(roots, instructionRoot{"antigravity", sharedRoot})
	}
	if candidates != nil {
		// The canonical host is planned even if only an alternate native root exists on disk.
		roots = append(roots, instructionRoot{path: "AGENTS.md"})
	}
	if len(roots) == 0 && len(claudeRoots) == 0 {
		return nil, nil
	}
	selectedRoots := slices.Clone(claudeRoots)
	for _, root := range roots {
		if !slices.Contains(selectedRoots, root.path) {
			selectedRoots = append(selectedRoots, root.path)
		}
	}
	provider, ok := compiler.(IncludeGraphProvider)
	if !ok {
		return nil, fmt.Errorf("shared preservation compiler does not provide an instruction include graph")
	}
	graph, err := provider.DiscoverIncludeGraph(project, selectedRoots, candidates)
	if err != nil {
		return nil, err
	}
	claudeReads := func(host string) bool {
		return slices.ContainsFunc(claudeRoots, func(root string) bool { return graph.Reachable(root, host) })
	}
	var forward ruleHost
	if len(claudeRoots) != 0 {
		host, ok := graph.DeepestSharedHost(claudeRoots)
		if !ok {
			host, ok = graph.DeepestSharedHost(claudeRoots[:1])
		}
		if !ok {
			return nil, fmt.Errorf("Claude instruction roots %q have no writable host", claudeRoots)
		}
		needsRoot := planned["cursor"] || planned["antigravity"] || slices.Contains(selectedRoots, sharedRoot) && (planned["grok"] || planned["copilot"])
		// Directly discoverable Claude notes would duplicate a companion's rules.
		// Project the shared import before assigning any reader to a host.
		destination := sharedRoot
		forwardNotes := needsRoot && slices.Contains(claudeRoots, host) && !claudeReads(sharedRoot) && !claudeReads(codexHost)
		// When the released include graph joins Claude and Codex, Codex must
		// receive the block directly. Give Claude an explicit route to that file.
		shareCodex := codexHost != "" && !graph.Reachable(claudeRoots[0], codexHost) && !graph.Reachable(codexHost, claudeRoots[0]) &&
			(codexHost == sharedRoot || !(planned["antigravity"] || planned["grok"] || planned["copilot"])) &&
			slices.ContainsFunc(claudeRoots, func(root string) bool {
				_, common := graph.DeepestSharedHost([]string{root, codexHost})
				return common
			})
		if shareCodex {
			destination = codexHost
		}
		if candidates == nil && (forwardNotes || shareCodex) {
			claude, err := readRuleInstructionRoot(project, "CLAUDE.md")
			missing := errors.Is(err, fs.ErrNotExist)
			if err != nil && !missing {
				return nil, err
			}
			if missing {
				claude.Path = "CLAUDE.md"
			}
			marker := "<!-- acr:begin id=" + CanonicalMarkdownBlockID(claudeImportOwner, "claude-code") + " "
			if (missing || shareCodex) && selected["claude-code"] || bytes.Contains(claude.Content, []byte(marker)) ||
				planned["cursor"] && (missing || selected["claude-code"] || slices.Contains(configured, "cursor")) {
				relative := strings.Repeat("../", strings.Count(claude.Path, "/")) + destination
				forward = ruleHost{owner: "claude-code", path: claude.Path, importLine: "@" + relative}
				// Validate operator imports separately. Both roots may already import
				// the same guide, which Claude loads once.
				if !slices.Contains(claudeRoots, claude.Path) {
					claudeRoots = append(claudeRoots, claude.Path)
					selectedRoots = append(selectedRoots, claude.Path)
				}
				if err := graph.ValidateSelected(selectedRoots); err != nil {
					return nil, err
				}
				graph, err = provider.DiscoverIncludeGraph(project, selectedRoots, map[string][]byte{claude.Path: []byte(forward.importLine)})
				if err != nil {
					return nil, err
				}
			} else if planned["cursor"] && !planned["grok"] && !planned["copilot"] {
				return nil, visibleRuleHostErrorf("cursor", ConflictRootRuleHost, roots, "Cursor loads independent instruction hosts %q. Make the Claude instruction host import AGENTS.md and run %s. No native files were written", selectedRoots, RealizeCommand(project))
			}
		}
		for _, root := range roots {
			if claudeReads(root.path) {
				host = root.path
				break
			}
		}
		roots = append(roots, instructionRoot{"claude-code", host})
	}
	if err := graph.ValidateSelected(selectedRoots); err != nil {
		return nil, err
	}
	groups := make(map[string][]instructionRoot)
	for _, root := range roots {
		groups[root.path] = append(groups[root.path], root)
	}
	if planned["grok"] && len(groups) > 1 {
		return nil, visibleRuleHostErrorf("grok", ConflictGrokRuleHost, roots, "Grok loads every one of the instruction files %q, so package rules realized into each would show twice in Grok. Make one import the other, for example add a standalone @AGENTS.md line to CLAUDE.md, or remove grok from agents.yaml, then run %s", selectedRoots, RealizeCommand(project, "--dry-run"))
	}
	if planned["copilot"] && len(groups) > 1 {
		return nil, visibleRuleHostErrorf("copilot", ConflictCopilotRuleHost, roots, "Copilot loads the instruction files %q, so package rules realized into each would show twice in Copilot. Make one import the other, for example add a standalone @AGENTS.md line to CLAUDE.md, or remove copilot from agents.yaml, then run %s", selectedRoots, RealizeCommand(project, "--dry-run"))
	}
	if candidates != nil {
		// Source mode writes one host visible to both Grok and Copilot. Imports in
		// the project source affect discovery but never redirect package output.
		return nil, nil
	}
	var copilotFiles []string
	if planned["copilot"] {
		copilotFiles, err = instructionFiles(project, copilotInstructionNames)
		if err != nil {
			return nil, err
		}
	}
	var hosts []ruleHost
	var claudeHost string
	for _, host := range slices.Sorted(maps.Keys(groups)) {
		group := groups[host]
		if len(group) == 1 && group[0].adapterID == "cursor" {
			continue // Cursor can apply native glob activation when no other reader needs this host.
		}
		// Direct readers are in ownership order (Codex first). Claude can
		// supply a shared host, subject to the carried-owner check.
		ownerAdapter := group[0].adapterID
		claude := slices.Contains(group, instructionRoot{"claude-code", host})
		if claude &&
			(ownerAdapter != "codex" || selected["claude-code"] && !selected["codex"] && forward.importLine == "") {
			ownerAdapter = "claude-code"
		}
		if planned["grok"] && !slices.Contains(grokFiles, host) && !slices.Contains(grokInstructionNames, host) {
			return nil, visibleRuleHostErrorf("grok", ConflictGrokRuleHost, group, "Grok does not load %q, where package rules for %s are planned: grok 1.0.92 loads root AGENTS.md, CLAUDE.md and .claude/CLAUDE.md but not AGENTS.override.md or a file they import. Replace the standalone @import that redirects package rules with an ordinary Markdown link, or remove grok from agents.yaml, then run %s", host, ownerAdapter, RealizeCommand(project, "--dry-run"))
		}
		if planned["copilot"] && !slices.Contains(copilotFiles, host) && !CopilotInstructionHost(host) {
			return nil, visibleRuleHostErrorf("copilot", ConflictCopilotRuleHost, group, "Copilot does not load %q, where package rules for %s are planned. Replace the standalone @import that redirects package rules with an ordinary Markdown link, or remove copilot from agents.yaml, then run %s", host, ownerAdapter, RealizeCommand(project, "--dry-run"))
		}
		if claudeReads(host) {
			if claudeHost != "" {
				return nil, visibleRuleHostErrorf("claude-code", ConflictRootRuleHost, roots, "Claude Code loads package rules from both %s and %s. Keep a Claude import of only one rule host, then run %s", claudeHost, host, RealizeCommand(project, "--dry-run"))
			}
			claudeHost = host
		}
		hosts = append(hosts, ruleHost{owner: ownerAdapter, path: host, shared: host == sharedRoot, viaImport: claude && forward.importLine != ""})
	}
	if forward.importLine != "" {
		hosts = append(hosts, forward)
	}
	return hosts, nil
}

func readRuleInstructionRoot(project Snapshot, candidate string) (ObservedFile, error) {
	observed, alias, err := readInstructionCandidate(project, candidate)
	if alias != "" && err == nil {
		return project.ReadFile(alias)
	}
	if rooted, ok := project.(*RootSnapshot); ok && err == nil && observed.Mode.IsRegular() {
		stored, err := rooted.observedInstructionSpelling(candidate, nil)
		if err != nil {
			return ObservedFile{}, fmt.Errorf("cannot confirm the spelling of an existing instruction root: %v", diagnostic.FilesystemCause(err))
		}
		observed.Path = stored
	}
	return observed, err
}

func existingInstructionRoots(project Snapshot, candidates []string, fallback string) ([]string, error) {
	roots, err := instructionFiles(project, candidates)
	if err == nil && len(roots) == 0 {
		return []string{fallback}, nil
	}
	return roots, err
}

var copilotInstructionNames = []string{"AGENTS.md", "CLAUDE.md", ".claude/CLAUDE.md", ".github/copilot-instructions.md"}

// CopilotInstructionHost reports whether Copilot reads this native path.
func CopilotInstructionHost(path string) bool {
	return slices.Contains(copilotInstructionNames, path)
}

// CopilotInstructionHosts lists the instruction files Copilot loads in this
// project, resolving CLAUDE.md aliases to the files they point at.
func CopilotInstructionHosts(project Snapshot) ([]string, error) {
	return instructionFiles(project, copilotInstructionNames)
}

var grokInstructionNames = []string{"AGENTS.md", "CLAUDE.md", ".claude/CLAUDE.md"}

// GrokInstructionHosts returns the existing project instruction files read by Grok.
func GrokInstructionHosts(project Snapshot) ([]string, error) {
	return instructionFiles(project, grokInstructionNames)
}

// instructionFiles resolves the existing instruction paths through aliases.
func instructionFiles(project Snapshot, names []string) ([]string, error) {
	var files []string
	for _, candidate := range names {
		observed, err := readRuleInstructionRoot(project, candidate)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("inspect instruction root %q: %w", candidate, err)
		}
		if observed.Mode.IsRegular() {
			files = append(files, observed.Path)
		}
	}
	return files, nil
}

// nativeSkillsRoot is the installed skills tree of the adapter that owns one
// instruction host. A rule that names a bundled helper resolves against the
// tree the host's owning adapter installs; when Claude and Codex share one
// host, every client reading it reaches the owner's tree by the same
// project-relative path, so one contribution stays reachable to both. An
// owner that keeps another agent's tree, as Grok does, names it through
// SkillsRoot.
func nativeSkillsRoot(adapters []Adapter, adapterID string) string {
	for _, candidate := range adapters {
		if rooted, ok := candidate.(interface{ SkillsRoot() string }); ok && candidate.Descriptor().ID == adapterID {
			return rooted.SkillsRoot()
		}
	}
	if adapterID == "codex" {
		return ".codex/skills"
	}
	return ".claude/skills"
}

func renderRuleBundle(pkg Package, references SkillReferences) ([]byte, error) {
	rules := append([]manifest.RuleArtifact(nil), pkg.Manifest.Artifacts.Rules...)
	sort.SliceStable(rules, func(left, right int) bool { return rules[left].ID < rules[right].ID })
	var body bytes.Buffer
	fmt.Fprintf(&body, "## ACR package: %s\n", pkg.Source)
	for _, rule := range rules {
		source, err := ReadPackageFile(pkg, rule.Path)
		if err != nil {
			return nil, fmt.Errorf("read rule %q from %s: %w", rule.ID, pkg.Source, err)
		}
		content, err := StripLeadingFrontmatter(source.Content)
		if err != nil {
			return nil, fmt.Errorf("rule %q from %s: %w", rule.ID, pkg.Source, err)
		}
		fmt.Fprintf(&body, "\n### Rule: %s\n\n", rule.ID)
		if rule.Activation.Mode == manifest.ActivationPaths {
			fmt.Fprintf(&body, "Apply only when a working path matches: %s\n\n", strings.Join(rule.Activation.Paths, ", "))
		}
		body.Write(RebaseMarkdownReferences(content, references))
		if body.Len() != 0 && body.Bytes()[body.Len()-1] != '\n' {
			body.WriteByte('\n')
		}
	}
	return body.Bytes(), nil
}

const packageRulesPrefix = "package-rules-"

func packageRulesID(source string) string {
	digest := sha256.Sum256([]byte(source))
	return packageRulesPrefix + hex.EncodeToString(digest[:])
}

// IsPackageRulesID reports whether a ledger artifact ID names a package's
// rule block.
func IsPackageRulesID(id string) bool { return strings.HasPrefix(id, packageRulesPrefix) }

// SharedRuleRoot returns the on-disk spelling of the native AGENTS.md host.
func SharedRuleRoot(project Snapshot) (string, error) {
	file, err := readRuleInstructionRoot(project, AntigravityRuleFile)
	if errors.Is(err, fs.ErrNotExist) {
		return AntigravityRuleFile, nil
	}
	return file.Path, err
}

// ProposedRuleRoot renders the first install's root without touching the project.
func (coordinator *Coordinator) ProposedRuleRoot(ctx context.Context, project Snapshot, pkg Package) ([]byte, error) {
	bundles, err := coordinator.buildRuleBundles(ctx, project, []Package{pkg})
	if err != nil || len(bundles) == 0 {
		return nil, err
	}
	root, err := SharedRuleRoot(project)
	if err != nil {
		return nil, err
	}
	var outputs []taggedOutput
	for _, agent := range coordinator.adapters {
		descriptor := agent.Descriptor()
		for _, out := range bundles[descriptor.ID].outputs {
			if out.Target == root {
				outputs = append(outputs, taggedOutput{descriptor: descriptor, output: out})
			}
		}
	}
	if len(outputs) == 0 {
		return nil, nil
	}
	intent, _, err := compileMarkdown(ctx, project, coordinator.compiler, root, outputs, nil)
	return intent.Content, err
}
