package adapter

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Selection is an agent set in a project layout, and what the packages
// realized into it ship. It is the one statement of which agents realization
// accepts together: realization asks it with the artifacts its packages
// carry. Setup uses the same predicate to choose compatible defaults.
type Selection struct {
	// Agents is every agent whose outputs the project holds.
	Agents []string
	// SharedSkills is the sharedSkills layout of agents.yaml.
	SharedSkills bool
	// Rules, Skills and Scripts report which kinds the packages ship.
	Rules, Skills, Scripts bool
}

// ConflictKind names one reason realization refuses a selection.
type ConflictKind string

const (
	// ConflictAntigravitySkills: Antigravity loads package skills only from
	// the shared skill surface.
	ConflictAntigravitySkills ConflictKind = "antigravity_skills"
	// ConflictAntigravityRules: Antigravity loads package rules only through
	// the instruction host of codex or claude-code.
	ConflictAntigravityRules ConflictKind = "antigravity_rules"
	// ConflictAntigravityRuleHost: that host is not the root AGENTS.md.
	ConflictAntigravityRuleHost ConflictKind = "antigravity_rule_host"
	// ConflictAntigravityRuleContent: the root already exceeds the rule limit
	// or includes content whose expanded size cannot be verified.
	ConflictAntigravityRuleContent ConflictKind = "antigravity_rule_content"
	// ConflictCursorRules: Cursor would load the rules Antigravity needs in
	// root AGENTS.md a second time from .cursor/rules.
	ConflictCursorRules ConflictKind = "cursor_rules"
	// ConflictGrokSkillTrees: Grok loads more than one realized skill tree.
	ConflictGrokSkillTrees ConflictKind = "grok_skill_trees"
	// ConflictGrokRuleHost: package rules land in a file Grok does not load,
	// or in two files it loads both of.
	ConflictGrokRuleHost      ConflictKind = "grok_rule_host"
	ConflictCopilotSkillTrees ConflictKind = "copilot_skill_trees"
	ConflictCopilotRuleHost   ConflictKind = "copilot_rule_host"
	// ConflictOpencodeRuleHost: package rules land in a file OpenCode does not
	// load. OpenCode reads one of AGENTS.md or CLAUDE.md in a directory.
	ConflictOpencodeRuleHost ConflictKind = "opencode_rule_host"
	// ConflictPackageScripts means the agent cannot expose standalone scripts.
	ConflictPackageScripts ConflictKind = "package_scripts"
)

// AntigravityRuleFile is the only file Antigravity reads package rules from.
const AntigravityRuleFile = "AGENTS.md"

// SelectionConflict is one refusal. Agents lists the selected agents that
// form it, ordered so the first is the one realization tells the operator to
// remove.
type SelectionConflict struct {
	Kind   ConflictKind
	Agents []string
}

// Equal reports whether both conflicts are the same refusal of the same agents.
func (conflict SelectionConflict) Equal(other SelectionConflict) bool {
	return conflict.Kind == other.Kind && slices.Equal(conflict.Agents, other.Agents)
}

func (selection Selection) has(agent string) bool {
	return slices.Contains(selection.Agents, agent)
}

// present filters agents down to the selected ones, keeping their order.
func (selection Selection) present(agents ...string) []string {
	return slices.DeleteFunc(agents, func(agent string) bool { return !selection.has(agent) })
}

// GrokHookCompanions lists the selected agents whose hook files Grok also
// discovers.
func (selection Selection) GrokHookCompanions() []string {
	return selection.present("claude-code", "cursor")
}

// HookImporters lists the other selected hosts that also run the package
// hooks agent writes. Grok runs .claude/settings.json and .cursor/hooks.json
// entries, and Cursor runs .claude/settings.json entries; each also runs its
// own native copy, so agent's copy stands down under them.
func (selection Selection) HookImporters(agent string) []string {
	switch agent {
	case "claude-code":
		return selection.present("grok", "cursor")
	case "cursor":
		return selection.present("grok")
	}
	return nil
}

// GrokSkillTrees lists the skill trees that other agents or the shared
// surface write and that Grok also loads. grok 1.0.92 inspect listed an ACR
// skill once per tree, so Grok keeps one of them instead of its own.
func (selection Selection) GrokSkillTrees() []string {
	var trees []string
	if selection.has("claude-code") {
		trees = append(trees, ".claude/skills")
	}
	if selection.has("cursor") {
		trees = append(trees, ".cursor/skills")
	}
	if selection.SharedSkills {
		trees = append(trees, realize.SharedSurfaceRoot)
	}
	return trees
}

// CopilotSkillTrees lists the skill trees Copilot can reuse.
func (selection Selection) CopilotSkillTrees() []string {
	var trees []string
	if selection.has("claude-code") {
		trees = append(trees, ".claude/skills")
	}
	if selection.SharedSkills {
		trees = append(trees, realize.SharedSurfaceRoot)
	}
	return trees
}

// OpencodeSkillTree names the skill tree OpenCode reuses, or "" when it keeps
// its own. OpenCode discovers .claude/skills and .agents/skills beside
// .opencode/skills and keys skills by name, so a skill another agent or the
// shared surface already writes there needs no second copy.
func (selection Selection) OpencodeSkillTree() string {
	if selection.has("claude-code") {
		return ".claude/skills"
	}
	if selection.SharedSkills {
		return realize.SharedSurfaceRoot
	}
	return ""
}

// AntigravityRuleProducers lists the selected agents whose instruction host
// can carry package rules to Antigravity.
func (selection Selection) AntigravityRuleProducers() []string {
	return selection.present("codex", "claude-code")
}

// AntigravityScripts reports whether a selected companion exposes standalone scripts.
func (selection Selection) AntigravityScripts() bool {
	return len(selection.AntigravityRuleProducers()) > 0 || selection.has("cursor")
}

// Conflicts lists the refusals that follow from the agent set, the layout and
// the shipped artifact kinds alone. RuleHostConflicts adds the ones that
// depend on the project's instruction files. Antigravity's own requirements
// come first: a selection that drops Antigravity for them has no Cursor
// conflict left.
func (selection Selection) Conflicts() []SelectionConflict {
	var conflicts []SelectionConflict
	if selection.has("antigravity") {
		if selection.Skills && !selection.SharedSkills {
			conflicts = append(conflicts, SelectionConflict{Kind: ConflictAntigravitySkills, Agents: []string{"antigravity"}})
		}
		if selection.Rules && len(selection.AntigravityRuleProducers()) == 0 {
			conflicts = append(conflicts, SelectionConflict{Kind: ConflictAntigravityRules, Agents: []string{"antigravity"}})
		}
		if selection.Rules && len(selection.AntigravityRuleProducers()) != 0 && selection.has("cursor") {
			conflicts = append(conflicts, SelectionConflict{Kind: ConflictCursorRules, Agents: []string{"cursor", "antigravity"}})
		}
	}
	if selection.has("grok") {
		if selection.Skills && len(selection.GrokSkillTrees()) > 1 {
			conflicts = append(conflicts, SelectionConflict{Kind: ConflictGrokSkillTrees, Agents: append([]string{"grok"}, selection.GrokHookCompanions()...)})
		}
	}
	if selection.has("copilot") && selection.has("claude-code") {
		if selection.Skills && len(selection.CopilotSkillTrees()) > 1 {
			conflicts = append(conflicts, SelectionConflict{Kind: ConflictCopilotSkillTrees, Agents: []string{"copilot", "claude-code"}})
		}
	}
	if selection.Scripts {
		for _, agent := range selection.present("grok", "copilot", "opencode", "antigravity") {
			if agent != "antigravity" || !selection.AntigravityScripts() {
				conflicts = append(conflicts, SelectionConflict{Kind: ConflictPackageScripts, Agents: []string{agent}})
			}
		}
	}
	return conflicts
}

// Refuses reports whether Conflicts holds a conflict of kind.
func (selection Selection) Refuses(kind ConflictKind) bool {
	return slices.ContainsFunc(selection.Conflicts(), func(conflict SelectionConflict) bool { return conflict.Kind == kind })
}

// RuleHostConflicts lists the refusals of a rule-shipping package that depend
// on where the project's instruction files put package rules for agents. It
// runs the host planning realization runs, so it reads the project and writes
// nothing. An error is a project realization cannot plan at all.
func RuleHostConflicts(project Snapshot, agents []string, compiler interface {
	SharedCompiler
	MarkdownUnmanagedFragments(filename string, content []byte) ([][]byte, error)
}, source []byte) ([]SelectionConflict, error) {
	selection := Selection{Agents: agents}
	planned := make(map[string]bool, len(agents))
	for _, agent := range agents {
		planned[agent] = true
	}
	hosts, err := planRuleHosts(project, planned, compiler, sourceCandidates(source, planned))
	var refused *visibleRuleHostError
	if errors.As(err, &refused) {
		return []SelectionConflict{{Kind: refused.kind, Agents: refused.agents}}, nil
	}
	if err != nil {
		return nil, err
	}
	reachesAntigravity := slices.ContainsFunc(hosts, func(host ruleHost) bool { return host.path == AntigravityRuleFile })
	if !selection.has("antigravity") || len(selection.AntigravityRuleProducers()) == 0 {
		return nil, nil
	}
	if !reachesAntigravity {
		return []SelectionConflict{{Kind: ConflictAntigravityRuleHost, Agents: []string{"antigravity"}}}, nil
	}
	root, err := project.ReadFile(AntigravityRuleFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if VerifyAntigravityRuleContent(root.Content) == nil {
		return nil, nil
	}
	// Package resolution can replace managed blocks. Check the bytes that
	// must survive, keeping fragments separate when scanning for includes.
	fragments, err := compiler.MarkdownUnmanagedFragments(AntigravityRuleFile, root.Content)
	if err != nil {
		return nil, err
	}
	size := 0
	for _, fragment := range fragments {
		size += len(fragment)
		if size > AntigravityRuleFileLimit || VerifyAntigravityRuleContent(fragment) != nil {
			return []SelectionConflict{{Kind: ConflictAntigravityRuleContent, Agents: []string{"antigravity"}}}, nil
		}
	}
	return nil, nil
}

// AntigravityRuleFileLimit is the native byte limit for root instructions.
const AntigravityRuleFileLimit = 24_000

var antigravityInlineInclude = regexp.MustCompile(`@\[[^\]]*\]\([^)]+\)`)

// VerifyAntigravityRuleContent checks the root bytes Antigravity will load.
func VerifyAntigravityRuleContent(content []byte) error {
	if match := antigravityInlineInclude.FindIndex(content); match != nil {
		line := bytes.Count(content[:match[0]], []byte{'\n'}) + 1
		return fmt.Errorf("AGENTS.md:%d: ACR cannot verify Antigravity's %d-byte rule limit after expanding @[label](path). Replace the inline include with an ordinary Markdown link or move it to a separate native rule file, then run acr realize --dry-run. If the include comes from a package rule, update that package first", line, AntigravityRuleFileLimit)
	}
	if size := len(content); size > AntigravityRuleFileLimit {
		return fmt.Errorf("Antigravity would truncate AGENTS.md (%d bytes; limit %d bytes). Preserve existing instructions in a separate document and shorten root AGENTS.md or the package rules, then run acr realize --dry-run", size, AntigravityRuleFileLimit)
	}
	return nil
}
