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
	result := make(map[string]ruleBundleContributions)
	var hosts []ruleHost
	var importedOwner string
	if len(source) != 0 {
		candidates := sourceCandidates(source, planned)
		if _, err := planRuleHosts(project, planned, coordinator.compiler, candidates, selected, configured); err != nil {
			return nil, err
		}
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
				if _, _, err := readRuleInstructionRoot(project, "AGENTS.md"); errors.Is(err, fs.ErrNotExist) {
					return nil, diagnostic.WithAdvice(fmt.Errorf("source-mode host AGENTS.md is missing"), fmt.Sprintf("run a full %s or include its owner with --agent %s", cli.ProjectCommand(ProjectDirectory(project), "acr", "realize"), id))
				} else if err != nil {
					return nil, err
				}
			}
			if id != "cursor" || len(planned) > 1 {
				hosts = []ruleHost{{owner: id, path: "AGENTS.md"}}
			}
			break
		}
		if selected["claude-code"] {
			addProjectBlock(result, "claude-code", "CLAUDE.md", "project-instructions-import", []byte("@AGENTS.md"))
		}
	} else {
		if !planned["claude-code"] && !planned["codex"] && !planned["grok"] && !planned["copilot"] && !planned["cursor"] && !planned["antigravity"] {
			return nil, nil
		}
		hasRules := false
		for _, pkg := range packages {
			hasRules = hasRules || len(pkg.Manifest.Artifacts.Rules) != 0
		}
		if !hasRules {
			return nil, nil
		}
		var err error
		hosts, err = planRuleHosts(project, planned, coordinator.compiler, nil, selected, configured)
		if err != nil {
			return nil, err
		}
	}
	for _, target := range hosts {
		host, ownerAdapter := target.path, target.owner
		if host == "AGENTS.md" && selected["cursor"] {
			bundle := result["cursor"]
			bundle.cursorReadsRoot = true
			result["cursor"] = bundle
		}
		if target.forward {
			if selected["claude-code"] {
				addRuleBlock(result, ownerAdapter, host, claudeImportOwner, []byte("@AGENTS.md"), false)
			}
			continue
		}
		if len(source) == 0 && host == "AGENTS.md" && !selected[ownerAdapter] && selected["claude-code"] &&
			slices.ContainsFunc(hosts, func(target ruleHost) bool { return target.forward }) {
			ownerAdapter = "claude-code"
			for _, kept := range coordinator.carried.Targets {
				if kept.Path == host {
					importedOwner = kept.Entries[0].Adapter
					ownerAdapter = importedOwner
					break
				}
			}
		}
		if importedOwner == "" && !selected[ownerAdapter] && selected["cursor"] && host == "AGENTS.md" {
			ownerAdapter = "cursor" // The caller refuses a carried owner before rendering.
		}
		if !selected[ownerAdapter] && importedOwner != ownerAdapter {
			// The host belongs to an agent this run leaves alone.
			continue
		}
		if host == "AGENTS.md" && planned["claude-code"] && !selected["claude-code"] &&
			(planned["cursor"] || planned["grok"] || planned["copilot"]) {
			if err := checkRetainedClaudeRules(project, coordinator.carried, coordinator.compiler, packages, planned["grok"] || planned["copilot"]); err != nil {
				return nil, err
			}
		}
		for _, kept := range coordinator.carried.Targets {
			if kept.Path == host && ownerAdapter != importedOwner {
				return nil, &RetainedRuleError{Path: host, Adapter: kept.Entries[0].Adapter}
			}
		}
		for _, pkg := range SortedPackages(packages) {
			if len(pkg.Manifest.Artifacts.Rules) == 0 {
				continue
			}
			if host == "AGENTS.md" && !selected["cursor"] {
				if err := checkRetainedCursorRules(coordinator.carried, pkg.Source); err != nil {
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
		root, _, err := readRuleInstructionRoot(project, "AGENTS.md")
		if errors.Is(err, fs.ErrNotExist) {
			return nil, diagnostic.WithAdvice(fmt.Errorf("source-mode host AGENTS.md is missing"), fmt.Sprintf("run a full %s or include its owner with --agent %s", cli.ProjectCommand(ProjectDirectory(project), "acr", "realize"), importedOwner))
		}
		if err != nil {
			return nil, err
		}
		request := MarkdownCompileRequest{Target: SharedTarget{Path: "AGENTS.md", Observed: &root}}
		for _, target := range coordinator.carried.Targets {
			if target.Path == "AGENTS.md" {
				request.Target.Previous = &target
				break
			}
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
			return nil, &RetainedRuleError{Path: "AGENTS.md", Adapter: importedOwner}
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

func checkRetainedClaudeRules(project Snapshot, carried realize.Ledger, compiler SharedCompiler, packages []Package, readsNested bool) error {
	active := map[string]bool{}
	for _, pkg := range packages {
		if len(pkg.Manifest.Artifacts.Rules) != 0 {
			active[CanonicalMarkdownBlockID(OwnerRef{Source: pkg.Source, ArtifactID: packageRulesID(pkg.Source)}, "claude-code")] = true
		}
	}
	refusal := &RetainedRuleError{Adapter: "claude-code"}
	seen := map[string]bool{}
	for _, candidate := range []string{"CLAUDE.md", ".claude/CLAUDE.md"} {
		triggersConflict := candidate == "CLAUDE.md" || readsNested
		if !triggersConflict && refusal.Path == "" {
			continue
		}
		file, alias, err := readRuleInstructionRoot(project, candidate)
		if err == nil && alias != "" {
			file, _, err = readRuleInstructionRoot(project, alias)
		}
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		host := file.Path
		if host == "AGENTS.md" || seen[host] {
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
		for _, kept := range carried.Targets {
			if kept.Path == host {
				for _, entry := range kept.Entries {
					owner := OwnerRef{Source: entry.Source, ArtifactID: entry.ArtifactID}
					recorded[CanonicalMarkdownBlockID(owner, entry.Adapter)] = true
				}
			}
		}
		for _, id := range ids {
			if active[id] && triggersConflict {
				refusal.Path = host
			}
			if !recorded[id] && (triggersConflict || !active[id]) {
				refusal.UnrecordedBlocks = append(refusal.UnrecordedBlocks, host+" "+id)
			}
		}
	}
	if refusal.Path != "" {
		return refusal
	}
	return nil
}

func checkRetainedCursorRules(carried realize.Ledger, source string) error {
	for _, target := range carried.Targets {
		legacy := strings.HasPrefix(target.Path, ".cursor/rules/")
		if target.Path != "AGENTS.md" && !legacy {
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
	owner   string
	path    string
	forward bool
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
		claudeRoots, err := existingInstructionRoots(project, []string{".claude/CLAUDE.md", "CLAUDE.md"}, "CLAUDE.md")
		if err != nil {
			return nil, err
		}
		for _, root := range claudeRoots {
			roots = append(roots, instructionRoot{adapterID: "claude-code", path: root})
		}
	}
	if planned["codex"] {
		if candidates != nil {
			override, _, err := readRuleInstructionRoot(project, "AGENTS.override.md")
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return nil, err
			}
			if len(override.Content) > 0 {
				return nil, fmt.Errorf("move AGENTS.override.md instructions to AGENTS.source.md and remove the override so Codex loads AGENTS.md")
			}
		}
		codexRoots, err := existingInstructionRoots(project, []string{"AGENTS.md", "AGENTS.override.md"}, "AGENTS.md")
		if err != nil {
			return nil, err
		}
		// Codex reads its override first. Only another reader can require
		// a shared root block that displaces Cursor's scoped rules.
		if planned["cursor"] && slices.Contains(codexRoots, "AGENTS.override.md") {
			codexRoots = []string{"AGENTS.override.md"}
		} else if planned["antigravity"] && !slices.Contains(codexRoots, "AGENTS.md") {
			codexRoots = append(codexRoots, "AGENTS.md")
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
		if grokFiles, err = instructionFiles(project, grokInstructionNames); err != nil {
			return nil, err
		}
	}
	if planned["grok"] && !planned["claude-code"] && !planned["codex"] {
		root := "AGENTS.md"
		if len(grokFiles) != 0 && !planned["cursor"] && !planned["antigravity"] {
			root = grokFiles[0]
		}
		roots = append(roots, instructionRoot{adapterID: "grok", path: root})
	}
	if planned["copilot"] && len(roots) == 0 {
		roots = append(roots, instructionRoot{adapterID: "copilot", path: "AGENTS.md"})
	}
	// A root AGENTS.md symlink is unsupported even when another reader
	// would resolve it to its own instruction file.
	if planned["cursor"] || planned["antigravity"] {
		if _, _, err := readRuleInstructionRoot(project, "AGENTS.md"); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	if planned["cursor"] {
		roots = append(roots, instructionRoot{"cursor", "AGENTS.md"})
	}
	if planned["antigravity"] {
		roots = append(roots, instructionRoot{"antigravity", AntigravityRuleFile})
	}
	if candidates != nil {
		// The canonical host is planned even if only an alternate native root exists on disk.
		roots = append(roots, instructionRoot{path: "AGENTS.md"})
		if _, ok := candidates["CLAUDE.md"]; ok {
			roots = append(roots, instructionRoot{adapterID: "claude-code", path: "CLAUDE.md"})
		}
	}
	var selectedRoots []string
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
	forward := false
	needsSharedRoot := planned["cursor"] || planned["antigravity"] || (planned["grok"] || planned["copilot"]) && slices.Contains(selectedRoots, "AGENTS.md")
	if candidates == nil && needsSharedRoot && planned["claude-code"] && slices.Contains(selectedRoots, "CLAUDE.md") && !graph.Reachable("CLAUDE.md", "AGENTS.md") {
		claude, _, err := readRuleInstructionRoot(project, "CLAUDE.md")
		missing := errors.Is(err, fs.ErrNotExist)
		if err != nil && !missing {
			return nil, err
		}
		// The graph ignores managed blocks. Include the import we will create
		// on a fresh checkout or maintain on the next realization.
		marker := "<!-- acr:begin id=" + CanonicalMarkdownBlockID(claudeImportOwner, "claude-code") + " "
		forward = missing && selected["claude-code"] || bytes.Contains(claude.Content, []byte(marker))
		// Cursor reads both files. A managed import can coexist with the
		// operator's notes, including when replacing an old package block.
		if planned["cursor"] && (missing || selected["claude-code"] || slices.Contains(configured, "cursor")) {
			forward = true
		}
		if forward {
			// Validate the operator's imports before projecting the managed rule
			// route. Claude loads a file once even if both roots import it.
			if err := graph.ValidateSelected(selectedRoots); err != nil {
				return nil, err
			}
			graphCandidates := map[string][]byte{"CLAUDE.md": []byte("@AGENTS.md\n")}
			graph, err = provider.DiscoverIncludeGraph(project, selectedRoots, graphCandidates)
			if err != nil {
				return nil, err
			}
		}
	}
	if err := graph.ValidateSelected(selectedRoots); err != nil {
		return nil, err
	}

	groups := groupInstructionRoots(roots, graph)
	if planned["grok"] && len(groups) > 1 {
		return nil, visibleRuleHostErrorf("grok", ConflictGrokRuleHost, roots, "Grok loads every one of the instruction files %q, so package rules realized into each would show twice in Grok. Make one import the other, for example add a standalone @AGENTS.md line to CLAUDE.md, or remove grok from agents.yaml, then run %s", selectedRoots, RealizeCommand(project, "--dry-run"))
	}
	if planned["copilot"] && len(groups) > 1 {
		return nil, visibleRuleHostErrorf("copilot", ConflictCopilotRuleHost, roots, "Copilot loads the instruction files %q, so package rules realized into each would show twice in Copilot. Make one import the other, for example add a standalone @AGENTS.md line to CLAUDE.md, or remove copilot from agents.yaml, then run %s", selectedRoots, RealizeCommand(project, "--dry-run"))
	}
	if planned["cursor"] && planned["claude-code"] && slices.Contains(selectedRoots, "CLAUDE.md") && !graph.Reachable("CLAUDE.md", "AGENTS.md") {
		return nil, visibleRuleHostErrorf("cursor", ConflictRootRuleHost, roots, "Cursor loads independent instruction hosts %q. Make the Claude instruction host import AGENTS.md and run %s. No native files were written", selectedRoots, RealizeCommand(project))
	}
	if candidates != nil {
		// Source mode writes one host visible to both Grok and Copilot. Imports in
		// the project source affect discovery but never redirect package output.
		return []ruleHost{{path: "AGENTS.md"}}, nil
	}
	var copilotFiles []string
	if planned["copilot"] {
		copilotFiles, err = instructionFiles(project, copilotInstructionNames)
		if err != nil {
			return nil, err
		}
	}
	var hosts []ruleHost
	for _, group := range groups {
		if len(group) == 1 && group[0].adapterID == "cursor" {
			continue // Cursor can apply native glob activation when no other reader needs this host.
		}
		groupRoots := make([]string, len(group))
		for index, root := range group {
			groupRoots[index] = root.path
		}
		host, ok := graph.DeepestSharedHost(groupRoots)
		if !ok {
			return nil, fmt.Errorf("selected instruction roots %q have no shared host", groupRoots)
		}
		if slices.ContainsFunc(group, func(root instructionRoot) bool {
			return root.path == AntigravityRuleFile && (root.adapterID == "cursor" || root.adapterID == "antigravity")
		}) {
			host = "AGENTS.md"
			for _, root := range group {
				if !graph.Reachable(root.path, host) {
					reader := "antigravity"
					if planned["cursor"] {
						reader = "cursor"
					}
					return nil, visibleRuleHostErrorf(root.adapterID, ConflictRootRuleHost, group, "%s reads root AGENTS.md. Make %s import AGENTS.md so both agents can load the package rules", agentNames[reader], root.path)
				}
			}
		}
		ownerAdapter := instructionHostOwner(group, host, graph)
		// A Claude subset can supply its imported host. buildRuleBundles
		// refuses to replace a block owned by an omitted adapter.
		if !selected[ownerAdapter] && !forward {
			for _, root := range group {
				if root.adapterID == "claude-code" && selected[root.adapterID] && graph.Reachable(root.path, host) {
					ownerAdapter = root.adapterID
					break
				}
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
	if forward {
		hosts = append(hosts, ruleHost{owner: "claude-code", path: "CLAUDE.md", forward: true})
	}
	return hosts, nil
}

func readRuleInstructionRoot(project Snapshot, candidate string) (ObservedFile, string, error) {
	observed, alias, err := readInstructionCandidate(project, candidate)
	if rooted, ok := project.(*RootSnapshot); ok && err == nil && alias == "" && observed.Mode.IsRegular() {
		stored, err := rooted.observedInstructionSpelling(candidate, nil)
		if err != nil {
			return ObservedFile{}, "", fmt.Errorf("cannot confirm the spelling of an existing instruction root: %v", diagnostic.FilesystemCause(err))
		}
		observed.Path = stored
	}
	return observed, alias, err
}

func existingInstructionRoots(project Snapshot, candidates []string, fallback string) ([]string, error) {
	var roots []string
	for _, candidate := range candidates {
		observed, alias, err := readRuleInstructionRoot(project, candidate)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("inspect instruction root %q: %w", candidate, err)
		}
		if alias != "" {
			// Classification already resolved the link. Only its destination
			// becomes a root; the symlink remains untouched.
			observed.Path = alias
		} else if !observed.Mode.IsRegular() {
			continue
		}
		roots = append(roots, observed.Path)
	}
	if len(roots) == 0 {
		roots = []string{fallback}
	}
	sort.Strings(roots)
	compact := roots[:0]
	for _, root := range roots {
		if len(compact) == 0 || compact[len(compact)-1] != root {
			compact = append(compact, root)
		}
	}
	return compact, nil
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

func instructionHostOwner(group []instructionRoot, host string, graph InstructionIncludeGraph) string {
	for _, root := range group {
		if root.adapterID == "codex" && graph.Reachable(root.path, host) {
			return "codex"
		}
	}
	for _, root := range group {
		if root.adapterID == "claude-code" {
			return "claude-code"
		}
	}
	for _, root := range group {
		if root.adapterID == "grok" || root.adapterID == "copilot" {
			return root.adapterID
		}
	}
	if slices.ContainsFunc(group, func(root instructionRoot) bool { return root.adapterID == "cursor" }) {
		return "cursor"
	}
	return "antigravity"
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
		observed, alias, err := readRuleInstructionRoot(project, candidate)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("inspect instruction root %q: %w", candidate, err)
		}
		if alias != "" {
			files = append(files, alias)
		} else if observed.Mode.IsRegular() {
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

// ProposedRuleRoot renders the first install's root without touching the project.
func (coordinator *Coordinator) ProposedRuleRoot(ctx context.Context, project Snapshot, pkg Package) ([]byte, error) {
	bundles, err := coordinator.buildRuleBundles(ctx, project, []Package{pkg})
	if err != nil {
		return nil, err
	}
	var outputs []taggedOutput
	for _, agent := range coordinator.adapters {
		descriptor := agent.Descriptor()
		for _, out := range bundles[descriptor.ID].outputs {
			if out.Target == AntigravityRuleFile {
				outputs = append(outputs, taggedOutput{descriptor: descriptor, output: out})
			}
		}
	}
	if len(outputs) == 0 {
		return nil, nil
	}
	intent, _, err := compileMarkdown(ctx, project, coordinator.compiler, AntigravityRuleFile, outputs, nil)
	return intent.Content, err
}
