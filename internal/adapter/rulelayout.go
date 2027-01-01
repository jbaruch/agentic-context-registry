package adapter

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"slices"
	"strings"
)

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

// Keep a released placement whenever the selected native readers each receive one copy.
func planRuleHosts(project Snapshot, planned map[string]bool, compiler SharedCompiler, candidates map[string][]byte, selected map[string]bool) ([]ruleHost, error) {
	if candidates == nil && !planned["claude-code"] && !planned["codex"] && !planned["grok"] && !planned["copilot"] && !planned["antigravity"] {
		return nil, nil
	}
	provider, ok := compiler.(IncludeGraphProvider)
	if !ok {
		return nil, fmt.Errorf("shared preservation compiler does not provide an instruction include graph")
	}
	hosts, roots, graph, err := releasedRuleHosts(project, planned, provider, candidates)
	var refusal *visibleRuleHostError
	if err != nil && !errors.As(err, &refusal) {
		return nil, err
	}
	if err == nil {
		if candidates != nil {
			// Source mode has a canonical host even when its contents import another file.
			return hosts, nil
		}
		ok, err := releasedDelivery(project, planned, hosts, roots, graph)
		if err != nil {
			return nil, err
		}
		if ok {
			for i, h := range hosts {
				if h.owner == "codex" && !selected["codex"] && selected["claude-code"] && claudeReaches(roots, graph, h.path) {
					hosts[i].owner = "claude-code"
				}
				if strings.EqualFold(h.path, "AGENTS.md") {
					root, err := SharedRuleRoot(project)
					if err != nil {
						return nil, err
					}
					hosts[i].shared = h.path == root
				}
			}
			return hosts, nil
		}
	}
	hosts, err = sharedRuleHosts(project, planned, provider, roots, candidates)
	var sharedRefusal *visibleRuleHostError
	if errors.As(err, &sharedRefusal) {
		// Refusal writes no hosts. Validate user imports against the files
		// actually present, without counting any proposed output as a target.
		paths, err := instructionFiles(project, instructionPaths(roots))
		if err != nil {
			return nil, err
		}
		existing, err := provider.DiscoverIncludeGraph(project, paths, nil)
		if err != nil {
			return nil, err
		}
		if err := existing.ValidateSelected(paths); err != nil {
			return nil, err
		}
		// Setup prefers to keep existing project readers. Include the reader
		// that rejected the released layout and those that require sharing.
		first := sharedRefusal.agents[0]
		if refusal != nil {
			first = refusal.agents[0]
		}
		sharedRefusal.agents = []string{first}
		for _, id := range slices.Sorted(maps.Keys(planned)) {
			if !slices.Contains(sharedRefusal.agents, id) {
				sharedRefusal.agents = append(sharedRefusal.agents, id)
			}
		}
	}
	return hosts, err
}

func claudeReaches(roots []instructionRoot, graph InstructionIncludeGraph, host string) bool {
	return slices.ContainsFunc(roots, func(r instructionRoot) bool {
		return r.adapterID == "claude-code" && (r.path == host || graph.Reachable(r.path, host))
	})
}

func releasedDelivery(project Snapshot, planned map[string]bool, hosts []ruleHost, roots []instructionRoot, graph InstructionIncludeGraph) (bool, error) {
	has := func(path string) bool {
		return slices.ContainsFunc(hosts, func(h ruleHost) bool { return h.path == path })
	}
	if planned["codex"] {
		file, err := readRuleInstructionRoot(project, "AGENTS.override.md")
		if errors.Is(err, fs.ErrNotExist) || err == nil && len(file.Content) == 0 && !has(file.Path) {
			file.Path, err = SharedRuleRoot(project)
		}
		if err != nil {
			return false, err
		}
		if !has(file.Path) {
			return false, nil
		}
	}
	if planned["claude-code"] {
		n := 0
		for _, h := range hosts {
			if claudeReaches(roots, graph, h.path) {
				n++
			}
		}
		if n != 1 {
			return false, nil
		}
	}
	if planned["cursor"] && len(hosts) > 0 {
		// MDC is an additional copy beside either root consumed by Cursor.
		if planned["grok"] || has("AGENTS.md") || has("CLAUDE.md") {
			return false, nil
		}
		for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
			root, err := inspectRuleRoot(project, name, false)
			// An absent root or dangling alias contributes no additional copy.
			if errors.Is(err, fs.ErrNotExist) || errors.Is(err, errSymlinkDangling) {
				continue
			}
			if err != nil {
				return false, err
			}
			if has(root.Path) {
				return false, nil
			}
		}
	}
	if planned["antigravity"] {
		root, err := SharedRuleRoot(project)
		return has(root), err
	}
	return true, nil
}

func sharedRuleHosts(project Snapshot, planned map[string]bool, provider IncludeGraphProvider, roots []instructionRoot, candidates map[string][]byte) ([]ruleHost, error) {
	refuse := func(agent, msg string) error {
		return visibleRuleHostErrorf(agent, ConflictRootRuleHost, roots, "%s", msg)
	}
	if planned["codex"] {
		f, err := readRuleInstructionRoot(project, "AGENTS.override.md")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if len(f.Content) > 0 {
			return nil, refuse("codex", "Move AGENTS.override.md aside so Codex reads AGENTS.md. Preserve any needed notes in the project instructions.")
		}
	}
	names := []string{"AGENTS.md"}
	if planned["claude-code"] {
		names = append(names, "CLAUDE.md")
	}
	var owner string
	for _, id := range []string{"codex", "antigravity", "cursor", "grok", "copilot", "claude-code"} {
		if planned[id] {
			owner = id
			break
		}
	}
	agentsPath, claudePath := "AGENTS.md", "CLAUDE.md"
	for i, name := range names {
		f, err := readRuleInstructionRoot(project, name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// A case-folding disk serves a released host such as claude.md under
		// the conventional name, so keep the spelling its ledger records.
		if !strings.EqualFold(f.Path, name) || !f.Mode.IsRegular() {
			return nil, refuse(owner, fmt.Sprintf("Use a regular root file named %s for the shared rules (found %s).", name, f.Path))
		}
		names[i] = f.Path
		if name == "CLAUDE.md" {
			claudePath = f.Path
		} else {
			agentsPath = f.Path
		}
	}
	host := ruleHost{owner: owner, path: agentsPath, shared: true, viaImport: planned["claude-code"]}
	paths := append(instructionPaths(roots), names...)
	graph, err := provider.DiscoverIncludeGraph(project, paths, candidates)
	if err != nil {
		return nil, err
	}
	if err := graph.ValidateSelected(paths); err != nil {
		return nil, err
	}
	if planned["claude-code"] && !claudeReaches(roots, graph, agentsPath) {
		if graph.Reachable(agentsPath, claudePath) {
			return nil, refuse("claude-code", "Replace the import from AGENTS.md back to CLAUDE.md with an ordinary Markdown link, then run acr realize.")
		}
		proposed := maps.Clone(candidates)
		if proposed == nil {
			proposed = map[string][]byte{}
		}
		// The user's imports were validated above. Claude loads a file once
		// even if CLAUDE.md and AGENTS.md both import it.
		proposed[claudePath] = []byte("@" + agentsPath + "\n")
		graph, err := provider.DiscoverIncludeGraph(project, paths, proposed)
		if err != nil {
			return nil, err
		}
		if err := graph.ValidateSelected(paths); err != nil {
			return nil, err
		}
		return []ruleHost{host, {owner: "claude-code", path: claudePath, importLine: "@" + agentsPath}}, nil
	}
	return []ruleHost{host}, nil
}

// A root containing only supplemental package blocks retires with its writer.
// Let the released planner use the native roots that survive that retirement.
func releasedInstructionFiles(project Snapshot, provider IncludeGraphProvider, names []string) ([]string, error) {
	files, err := instructionFiles(project, names)
	if err != nil || len(files) < 2 {
		return files, err
	}
	for i, name := range files {
		if !strings.EqualFold(name, AntigravityRuleFile) {
			continue
		}
		f, err := project.ReadFile(name)
		if err != nil {
			return nil, err
		}
		supplemental, err := provider.SupplementalRuleRoot(name, f.Content)
		if err != nil {
			return nil, err
		}
		if supplemental {
			return slices.Delete(files, i, i+1), nil
		}
	}
	return files, nil
}
