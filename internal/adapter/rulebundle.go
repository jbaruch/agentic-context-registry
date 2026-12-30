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
	if len(source) != 0 || selected["antigravity"] || slices.Contains(visible, "antigravity") || slices.ContainsFunc([]string{"cursor", "grok", "copilot"}, func(id string) bool {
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
	if planned["claude-code"] {
		claudeRoots, err := existingInstructionRoots(project, compiler, []string{".claude/CLAUDE.md", "CLAUDE.md"}, "CLAUDE.md")
		if err != nil {
			return nil, err
		}
		for _, root := range claudeRoots {
			roots = append(roots, instructionRoot{adapterID: "claude-code", path: root})
		}
	}
	if planned["codex"] {
		if candidates != nil {
			_, err := readRuleInstructionRoot(project, "AGENTS.override.md")
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if err == nil {
				return nil, fmt.Errorf("preserve any override instructions in AGENTS.source.md and remove AGENTS.override.md so Codex loads AGENTS.md")
			}
		}
		codexRoots, err := existingInstructionRoots(project, compiler, []string{"AGENTS.md", "AGENTS.override.md"}, "AGENTS.md")
		if err != nil {
			return nil, err
		}
		for _, root := range codexRoots {
			roots = append(roots, instructionRoot{adapterID: "codex", path: root})
		}
	}
	// Grok loads every instruction file it finds. A second copy would show
	// the same rules twice, so Grok adds a root only when it is the only
	// Markdown adapter and then keeps a single host.
	var grokFiles []string
	if planned["grok"] {
		var err error
		if grokFiles, err = releasedInstructionFiles(project, compiler, grokInstructionNames); err != nil {
			return nil, err
		}
	}
	if planned["grok"] && !planned["claude-code"] && !planned["codex"] {
		root := "AGENTS.md"
		if len(grokFiles) != 0 {
			root = grokFiles[0]
		}
		roots = append(roots, instructionRoot{adapterID: "grok", path: root})
	}
	if planned["copilot"] && len(roots) == 0 {
		roots = append(roots, instructionRoot{adapterID: "copilot", path: "AGENTS.md"})
	}
	if candidates != nil {
		// The canonical host is planned even if only an alternate native root exists on disk.
		roots = append(roots, instructionRoot{path: "AGENTS.md"})
		if _, ok := candidates["CLAUDE.md"]; ok {
			roots = append(roots, instructionRoot{adapterID: "claude-code", path: "CLAUDE.md"})
		}
	}
	if len(roots) == 0 && !planned["antigravity"] {
		return nil, nil
	}
	selectedRoots := instructionPaths(roots)
	provider, ok := compiler.(IncludeGraphProvider)
	if !ok {
		return nil, fmt.Errorf("shared preservation compiler does not provide an instruction include graph")
	}
	graph, err := provider.DiscoverIncludeGraph(project, selectedRoots, candidates)
	if err != nil {
		return nil, err
	}
	if err := graph.ValidateSelected(selectedRoots); err != nil {
		return nil, err
	}

	groups := groupInstructionRoots(roots, graph)
	hosts, decisionErr := markdownRuleHosts(project, planned, roots, groups, graph, grokFiles)
	if candidates != nil {
		return nil, decisionErr // Source mode has its own canonical host and Claude import.
	}
	var conflict *visibleRuleHostError
	if decisionErr != nil && !errors.As(decisionErr, &conflict) {
		return nil, decisionErr
	}
	// MDC is independent of Markdown imports. Inspect a new root only when a
	// native reader would miss the released blocks or load an additional copy.
	rootShared, claudeCopy := false, false
	for i, host := range hosts {
		if strings.EqualFold(host.path, AntigravityRuleFile) {
			root, err := SharedRuleRoot(project)
			if err != nil {
				return nil, err
			}
			hosts[i].shared = host.path == root
			rootShared = rootShared || hosts[i].shared
		}
		claudeCopy = claudeCopy || slices.Contains(grokInstructionNames[1:], host.path)
		if host.owner == "codex" && !selected["codex"] && selected["claude-code"] &&
			slices.ContainsFunc(roots, func(r instructionRoot) bool {
				return r.adapterID == "claude-code" && graph.Reachable(r.path, host.path)
			}) {
			hosts[i].owner = "claude-code"
		}
	}
	verify := func(hosts []ruleHost, err error) ([]ruleHost, error) {
		if err == nil && planned["antigravity"] {
			err = verifySharedRuleHosts(project, planned, roots, graph, hosts)
		}
		return hosts, err
	}
	needsRoot := planned["antigravity"] && !rootShared || rootShared && planned["cursor"] && claudeCopy
	if !needsRoot && conflict == nil {
		return verify(hosts, nil)
	}
	directCompanion := planned["grok"] || planned["copilot"]
	// A conflict between independent Claude and Codex roots can be resolved
	// by a Claude import. Other released refusals retain their diagnostics.
	if conflict != nil && !(planned["claude-code"] && planned["codex"] && len(groups) > 1) {
		return nil, decisionErr
	}
	root, err := SharedRuleRoot(project)
	if err != nil {
		return nil, err
	}
	// An additional writer must not take ownership under a second spelling
	// of an existing root. The released writer can keep its original target.
	if planned["antigravity"] && root != AntigravityRuleFile && !rootShared && !slices.ContainsFunc(roots, func(r instructionRoot) bool { return r.path == root }) {
		return nil, visibleRuleHostErrorf("antigravity", ConflictRootRuleHost, roots, "use the native spelling %s before adding an Antigravity rule block to %s", AntigravityRuleFile, root)
	}
	owner := "antigravity"
	for _, id := range []string{"codex", "antigravity", "cursor", "grok", "copilot"} {
		if planned[id] {
			owner = id
			break
		}
	}
	var shared []ruleHost
	if planned["codex"] {
		for _, r := range roots {
			if r.adapterID == "codex" && strings.EqualFold(r.path, "AGENTS.override.md") {
				if directCompanion {
					return verify(hosts, decisionErr)
				}
				shared = append(shared, ruleHost{owner: "codex", path: r.path})
				if !planned["antigravity"] {
					return verify(hosts, decisionErr)
				}
				owner = "antigravity"
			}
		}
	}
	target := ruleHost{owner: owner, path: root, shared: true}
	if planned["claude-code"] {
		var claudeRoots []string
		for _, r := range roots {
			if r.adapterID == "claude-code" {
				claudeRoots = append(claudeRoots, r.path)
			}
		}
		if !slices.ContainsFunc(claudeRoots, func(p string) bool { return graph.Reachable(p, root) }) {
			if !planned["cursor"] && !directCompanion && len(hosts) > 0 {
				for _, h := range hosts {
					if h.owner == "claude-code" {
						shared = append(shared, h)
					}
				}
			} else {
				// Do not manufacture the reverse of an operator import. When the
				// optional shared layout is unusable, keep the released delivery.
				claude, err := readRuleInstructionRoot(project, "CLAUDE.md")
				if errors.Is(err, fs.ErrNotExist) {
					claude.Path = "CLAUDE.md"
				} else if err != nil {
					return nil, err
				}
				// An ad hoc Cursor run cannot change the configured Claude host.
				shareNotes := planned["cursor"] && (selected["claude-code"] || slices.Contains(configured, "cursor"))
				if conflict != nil && !shareNotes && len(claude.Content) > 0 {
					reader, ok := compiler.(interface {
						MarkdownUnmanagedFragments(string, []byte) ([][]byte, error)
					})
					if !ok {
						return nil, decisionErr
					}
					fragments, err := reader.MarkdownUnmanagedFragments(claude.Path, claude.Content)
					if err != nil {
						return nil, err
					}
					if len(fragments) != 0 {
						return nil, decisionErr
					}
				}
				line := "@" + strings.Repeat("../", strings.Count(claude.Path, "/")) + root
				// Validate the import against the actual project, including the
				// unmanaged directives the insertion preserves.
				forwardRoots := append(slices.Clone(selectedRoots), root, claude.Path)
				graph, err := provider.DiscoverIncludeGraph(project, forwardRoots, map[string][]byte{
					claude.Path: []byte(string(claude.Content) + "\n" + line),
				})
				if err != nil {
					return nil, err
				}
				if err := graph.ValidateSelected(forwardRoots); err != nil {
					if planned["antigravity"] || decisionErr != nil {
						return nil, err
					}
					return verify(hosts, nil)
				}
				shared = append(shared, ruleHost{owner: "claude-code", path: claude.Path, importLine: line})
				target.viaImport = true
			}
		}
	}
	return verify(append(shared, target), nil)
}

// A Markdown import group may put a block below a native reader's file.
func verifySharedRuleHosts(project Snapshot, planned map[string]bool, roots []instructionRoot, graph InstructionIncludeGraph, hosts []ruleHost) error {
	refuse := func(agent string) error {
		return visibleRuleHostErrorf("antigravity", ConflictRootRuleHost, roots, "the shared rule layout does not deliver exactly one package block to %s; select a common instruction host", agent)
	}
	if !slices.ContainsFunc(hosts, func(h ruleHost) bool { return h.shared }) {
		return refuse("antigravity")
	}
	if planned["codex"] {
		file, err := readRuleInstructionRoot(project, "AGENTS.override.md")
		if errors.Is(err, fs.ErrNotExist) {
			file.Path, err = SharedRuleRoot(project)
		}
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(hosts, func(h ruleHost) bool { return h.importLine == "" && h.path == file.Path }) {
			return refuse("codex")
		}
	}
	if planned["claude-code"] {
		count := 0
		for _, h := range hosts {
			if h.importLine == "" && (h.viaImport || slices.ContainsFunc(roots, func(r instructionRoot) bool {
				return r.adapterID == "claude-code" && (r.path == h.path || graph.Reachable(r.path, h.path))
			})) {
				count++
			}
		}
		if count != 1 {
			return refuse("claude-code")
		}
	}
	if planned["cursor"] && slices.ContainsFunc(hosts, func(h ruleHost) bool { return !h.shared && h.importLine == "" }) {
		claude, err := readRuleInstructionRoot(project, "CLAUDE.md")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if slices.ContainsFunc(hosts, func(h ruleHost) bool { return !h.shared && h.importLine == "" && h.path == claude.Path }) {
			return refuse("cursor")
		}
	}
	return nil
}

func markdownRuleHosts(project Snapshot, planned map[string]bool, roots []instructionRoot, groups [][]instructionRoot, graph InstructionIncludeGraph, grokFiles []string) ([]ruleHost, error) {
	if planned["grok"] && len(groups) > 1 {
		return nil, visibleRuleHostErrorf("grok", ConflictGrokRuleHost, roots, "Grok loads every one of the instruction files %q, so package rules realized into each would show twice in Grok. Make one import the other, for example add a standalone @AGENTS.md line to CLAUDE.md, or remove grok from agents.yaml, then run %s", instructionPaths(roots), RealizeCommand(project, "--dry-run"))
	}
	if planned["copilot"] && len(groups) > 1 {
		return nil, visibleRuleHostErrorf("copilot", ConflictCopilotRuleHost, roots, "Copilot loads the instruction files %q, so package rules realized into each would show twice in Copilot. Make one import the other, for example add a standalone @AGENTS.md line to CLAUDE.md, or remove copilot from agents.yaml, then run %s", instructionPaths(roots), RealizeCommand(project, "--dry-run"))
	}
	var copilotFiles []string
	if planned["copilot"] {
		var err error
		copilotFiles, err = instructionFiles(project, copilotInstructionNames)
		if err != nil {
			return nil, err
		}
	}
	var hosts []ruleHost
	for _, group := range groups {
		groupRoots := instructionPaths(group)
		host, ok := graph.DeepestSharedHost(groupRoots)
		if !ok {
			return nil, fmt.Errorf("selected instruction roots %q have no shared host", groupRoots)
		}
		ownerAdapter := group[0].adapterID
		for _, r := range group {
			if r.adapterID == "codex" {
				ownerAdapter = r.adapterID
				break
			}
		}
		if ownerAdapter == "grok" || ownerAdapter == "copilot" {
			// Grok reads its root and not the files that root imports, so the
			// block stays in the root and the user's imports stay as written.
			host = group[0].path
		} else if planned["grok"] && !slices.Contains(grokFiles, host) && !slices.Contains(grokInstructionNames, host) {
			return nil, visibleRuleHostErrorf("grok", ConflictGrokRuleHost, group, "Grok does not load %q, where package rules for %s are planned: grok 1.0.92 loads root AGENTS.md, CLAUDE.md and .claude/CLAUDE.md but not AGENTS.override.md or a file they import. Replace the standalone @import that redirects package rules with an ordinary Markdown link, or remove grok from agents.yaml, then run %s", host, ownerAdapter, RealizeCommand(project, "--dry-run"))
		}
		if planned["copilot"] && !slices.Contains(copilotFiles, host) && !CopilotInstructionHost(host) {
			return nil, visibleRuleHostErrorf("copilot", ConflictCopilotRuleHost, group, "Copilot does not load %q, where package rules for %s are planned. Replace the standalone @import that redirects package rules with an ordinary Markdown link, or remove copilot from agents.yaml, then run %s", host, ownerAdapter, RealizeCommand(project, "--dry-run"))
		}
		hosts = append(hosts, ruleHost{owner: ownerAdapter, path: host})
	}
	return hosts, nil
}

func instructionPaths(roots []instructionRoot) []string {
	paths := make([]string, len(roots))
	for i, r := range roots {
		paths[i] = r.path
	}
	return paths
}

func groupInstructionRoots(roots []instructionRoot, graph InstructionIncludeGraph) [][]instructionRoot {
	var groups [][]instructionRoot
	for _, root := range roots {
		matching := -1
		for index, group := range groups {
			if _, shared := graph.DeepestSharedHost([]string{root.path, group[0].path}); shared {
				matching = index
				break
			}
		}
		if matching < 0 {
			groups = append(groups, []instructionRoot{root})
		} else {
			groups[matching] = append(groups[matching], root)
		}
	}
	return groups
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

func existingInstructionRoots(project Snapshot, compiler SharedCompiler, candidates []string, fallback string) ([]string, error) {
	roots, err := releasedInstructionFiles(project, compiler, candidates)
	slices.Sort(roots)
	roots = slices.Compact(roots)
	if err == nil && len(roots) == 0 {
		return []string{fallback}, nil
	}
	return roots, err
}

// A root generated solely for a supplemental reader must not become the
// preferred existing file of another agent when the selection changes.
func releasedInstructionFiles(project Snapshot, compiler SharedCompiler, names []string) ([]string, error) {
	files, err := instructionFiles(project, names)
	if err != nil || len(files) < 2 {
		return files, err
	}
	reader, ok := compiler.(interface {
		SupplementalRuleRoot(string, []byte) (bool, error)
	})
	if !ok {
		return files, nil
	}
	for i, name := range files {
		if !strings.EqualFold(name, AntigravityRuleFile) {
			continue
		}
		f, err := project.ReadFile(name)
		if err != nil {
			return nil, err
		}
		supplemental, err := reader.SupplementalRuleRoot(name, f.Content)
		if err != nil {
			return nil, err
		}
		if supplemental {
			return slices.Delete(files, i, i+1), nil
		}
	}
	return files, nil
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
