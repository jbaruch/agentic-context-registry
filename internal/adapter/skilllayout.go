package adapter

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// skillReaders lists the project skill trees each agent loads, its own tree
// first, from each host's discovery docs and the installed CLIs (2026-12-24):
//
//   - Claude Code 2.1.352 loads .claude/skills only.
//     https://code.claude.com/docs/en/skills
//   - Codex 0.180.0 loads .codex/skills and .agents/skills (codex debug
//     prompt-input). https://learn.chatgpt.com/docs/build-skills
//   - Copilot 1.0.129 loads .github/skills, .agents/skills and .claude/skills
//     (copilot skill list).
//     https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/add-skills
//   - Cursor desktop loads .cursor/skills and .agents/skills, and
//     .claude/skills, .codex/skills and .grok/skills while its third-party
//     setting is on, the default.
//     https://docs.grok.com/build/agents-window/skills
//   - Grok 1.0.116 loads .grok/skills, .agents/skills, .claude/skills and
//     .cursor/skills (grok inspect).
//     https://docs.grok.com/build/features/skills-plugins-marketplaces.md
//   - Antigravity 1.6.4 loads .agent/skills and .agents/skills (agy listed a
//     skill from each). https://antigravity.google/docs/skills
var skillReaders = map[string][]string{
	"claude-code": {".claude/skills"},
	"codex":       {".codex/skills", realize.SharedSurfaceRoot},
	"copilot":     {".github/skills", realize.SharedSurfaceRoot, ".claude/skills"},
	"cursor":      {".cursor/skills", realize.SharedSurfaceRoot, ".claude/skills", ".codex/skills", ".grok/skills"},
	"grok":        {".grok/skills", realize.SharedSurfaceRoot, ".claude/skills", ".cursor/skills"},
	"antigravity": {".agent/skills", realize.SharedSurfaceRoot},
}

// skillSwitches are the user settings that stop an agent loading some trees.
// No project file sets them.
var skillSwitches = map[string][]skillSwitch{
	"cursor": {{
		setting: `Cursor's "Include Third-Party Plugins, Skills, and Other Configs" setting`,
		trees:   []string{".claude/skills", ".codex/skills", ".grok/skills"},
	}},
	"grok": {
		{setting: "[compat.claude] skills (overridden by GROK_CLAUDE_SKILLS_ENABLED)", trees: []string{".claude/skills"}},
		{setting: "[compat.cursor] skills (overridden by GROK_CURSOR_SKILLS_ENABLED)", trees: []string{".cursor/skills"}},
	},
}

type skillSwitch struct {
	setting string
	trees   []string
}

var agentNames = map[string]string{
	"claude-code": "Claude Code", "codex": "Codex", "copilot": "Copilot",
	"cursor": "Cursor", "grok": "Grok", "antigravity": "Antigravity",
}

// SkillLayout is where package skills land for one agent set.
type SkillLayout struct {
	readers map[string][]string
	// loaded maps each agent to the written trees it loads, its own first.
	loaded   map[string][]string
	problems map[string]error
	written  []string
}

// OwnSkillTree is the tree agent writes when the layout gives it one, or ""
// for an agent without skills.
func OwnSkillTree(agent string) string {
	if trees := skillReaders[agent]; len(trees) != 0 {
		return trees[0]
	}
	return ""
}

// SkillTreeOwners names the agents whose own tree is tree.
func SkillTreeOwners(tree string) []string {
	var owners []string
	for _, agent := range slices.Sorted(maps.Keys(skillReaders)) {
		if OwnSkillTree(agent) == tree {
			owners = append(owners, agent)
		}
	}
	return owners
}

// Tree is the tree agent reads package skills from, and links them to.
func (layout SkillLayout) Tree(agent string) string {
	if trees := layout.loaded[agent]; len(trees) != 0 {
		return trees[0]
	}
	return OwnSkillTree(agent)
}

// Writes reports whether agent writes its own tree.
func (layout SkillLayout) Writes(agent string) bool {
	return layout.Tree(agent) == OwnSkillTree(agent)
}

// SkillLayout writes each agent's own tree, in a fixed order, unless a tree already written serves it.
func (selection Selection) SkillLayout(ctx context.Context) SkillLayout {
	agents := slices.DeleteFunc(slices.Clone(selection.Agents), func(agent string) bool { return skillReaders[agent] == nil })
	slices.Sort(agents)
	agents = slices.Compact(agents)
	readers, problems := skillDiscovery(ctx, agents)
	// Trees from single-root readers can also supply later readers.
	order := []string{"claude-code", "codex", "antigravity", "copilot", "cursor", "grok"}
	if !slices.Contains(readers["grok"], OwnSkillTree("cursor")) {
		order[4], order[5] = "grok", "cursor"
	}
	var written []string
	if selection.SharedSkills {
		written = append(written, realize.SharedSurfaceRoot)
	}
	for _, agent := range order {
		if trees := readers[agent]; len(trees) > 0 && len(loadedTrees(trees, written)) == 0 {
			written = append(written, OwnSkillTree(agent))
		}
	}
	// Unknown settings require an unconditional delivery path, but a host might
	// still see retained imports. Include them in subset checks.
	for agent := range problems {
		readers[agent] = skillReaders[agent]
	}
	return (SkillLayout{readers: readers, problems: problems}).VisibleTrees(written)
}

// VisibleTrees filters this settings snapshot to the trees actually present.
func (layout SkillLayout) VisibleTrees(written []string) SkillLayout {
	layout.loaded, layout.written = make(map[string][]string), written
	for agent, reads := range layout.readers {
		if loaded := loadedTrees(reads, written); len(loaded) > 0 {
			layout.loaded[agent] = loaded
		}
	}
	return layout
}

// SubsetTrees includes every project tree that can supply the running client.
// Cursor CLI 2026.12.23-045d656 (3978.index.js, loadCommandsAndSkills)
// constructs the loader without the desktop setting. In 140.index.js,
// loadCommands defaults imports on and loadSkillsFromDirectory replaces
// earlier entries with the same skill ID. A retained tree can win.
func (layout SkillLayout) SubsetTrees(agent string, written []string) []string {
	trees := loadedTrees(layout.readers[agent], written)
	if agent == "cursor" {
		if tree := cursorCLISkillTree(written); tree != "" && !slices.Contains(trees, tree) {
			trees = append(trees, tree)
		}
	}
	return trees
}

// UnownedRoots returns absent discovery trees that can duplicate or mask an ACR skill.
// Desktop merges enabled roots by relative path. The CLI picks the first
// available root in its own precedence order regardless of desktop settings.
func (layout SkillLayout) UnownedRoots(agent string, written []string) []string {
	if layout.readers[agent] == nil {
		return nil
	}
	var roots []string
	for _, tree := range layout.readers[agent] {
		if !slices.Contains(written, tree) {
			roots = append(roots, tree)
		}
	}
	if agent != "cursor" {
		return roots
	}
	for _, tree := range cursorCLISkillRoots {
		if slices.Contains(written, tree) {
			break
		}
		if !slices.Contains(roots, tree) {
			roots = append(roots, tree)
		}
	}
	return roots
}

var cursorCLISkillRoots = []string{realize.SharedSurfaceRoot, ".grok/skills", ".codex/skills", ".claude/skills", ".cursor/skills"}

func cursorCLISkillTree(written []string) string {
	for _, tree := range cursorCLISkillRoots {
		if slices.Contains(written, tree) {
			return tree
		}
	}
	return ""
}

// DuplicateSkills reports confirmed duplicate delivery by clients whose
// current settings are known. Cursor CLI selects one entry per skill ID.
func (layout SkillLayout) DuplicateSkills() []SelectionConflict {
	var conflicts []SelectionConflict
	for _, agent := range slices.Sorted(maps.Keys(layout.loaded)) {
		trees := layout.Loaded(agent)
		// Cursor desktop coalesces workspace copies by their path below
		// the agent root. Its CLI coalesces them by skill ID. Copilot
		// CLI lists one entry per name across its project roots.
		if agent == "cursor" || agent == "copilot" || len(layout.confirmed(trees)) < 2 || layout.problems[agent] != nil {
			continue
		}
		agents := []string{agent}
		for _, tree := range trees {
			for _, owner := range SkillTreeOwners(tree) {
				if owner != agent {
					agents = append(agents, owner)
				}
			}
		}
		conflict := SelectionConflict{Kind: ConflictSkillCopies, Agents: agents, Trees: trees}
		conflict.Detail = layout.duplicateSkillRemedy(conflict)
		conflicts = append(conflicts, conflict)
	}
	return conflicts
}

// confirmed drops trees written only because their owner's settings are
// unknown; Notices reports the extra copies those may add.
func (layout SkillLayout) confirmed(trees []string) []string {
	return slices.DeleteFunc(slices.Clone(trees), func(tree string) bool { return layout.fallbackTree(tree) != "" })
}

// fallbackTree names the owner of tree whose skill settings are unknown.
func (layout SkillLayout) fallbackTree(tree string) string {
	for _, owner := range SkillTreeOwners(tree) {
		if layout.problems[owner] != nil {
			return owner
		}
	}
	return ""
}

func (layout SkillLayout) duplicateSkillRemedy(conflict SelectionConflict) string {
	agent := conflict.Agents[0]
	var parts []string
	for _, id := range slices.Sorted(maps.Keys(layout.problems)) {
		parts = append(parts, fmt.Sprintf("Cannot determine %s skill settings: %v.", agentNames[id], layout.problems[id]))
	}
	if cursor, ok := layout.readers["cursor"]; agent == "grok" && ok && layout.problems["cursor"] == nil &&
		slices.Contains(conflict.Trees, OwnSkillTree("cursor")) && !slices.Contains(cursor, ".claude/skills") {
		return strings.Join(append(parts, "Cursor's third-party import is off, so Cursor needs .cursor/skills, which Grok also loads. Set GROK_CURSOR_SKILLS_ENABLED=0 for Grok and ACR, or turn Cursor's import on."), " ")
	}
	parts = append(parts, fmt.Sprintf("%s loads %s.", agentNames[agent], strings.Join(conflict.Trees, " and ")))
	var switches []string
	for _, tree := range conflict.Trees {
		if setting := switchFor(agent, tree); setting != "" {
			switches = append(switches, fmt.Sprintf("%s for %s", setting, tree))
		}
	}
	if len(switches) != 0 {
		parts = append(parts, "Disable one import: "+strings.Join(switches, " or ")+".")
		if agent == "grok" {
			parts = append(parts, "A switch pinned in requirements.toml requires a policy change.")
		}
		return strings.Join(parts, " ")
	}
	return strings.Join(append(parts, "Remove one of the tree producers from agents.yaml."), " ")
}

// SingleDelivery reports whether each selected client presents exactly one
// copy, including clients that coalesce copies across discovery directories.
func (layout SkillLayout) SingleDelivery() bool {
	for agent := range layout.readers {
		if len(layout.Loaded(agent)) == 0 || len(layout.Loaded(agent)) > 1 && agent != "cursor" && agent != "copilot" {
			return false
		}
	}
	return true
}

// Loaded returns the chosen skill trees an agent discovers, in priority order.
func (layout SkillLayout) Loaded(agent string) []string { return layout.loaded[agent] }

func loadedTrees(reads, written []string) []string {
	return slices.DeleteFunc(slices.Clone(reads), func(tree string) bool { return !slices.Contains(written, tree) })
}

// switchFor names the setting that stops agent loading tree.
func switchFor(agent, tree string) string {
	for _, candidate := range skillSwitches[agent] {
		if slices.Contains(candidate.trees, tree) {
			return candidate.setting
		}
	}
	return ""
}

// Notices reports agents whose skill settings could not be determined.
func (layout SkillLayout) Notices(projectDirectory string) []Notice {
	var notices []Notice
	for _, agent := range slices.Sorted(maps.Keys(layout.problems)) {
		loaded, name, err := layout.loaded[agent], agentNames[agent], layout.problems[agent]
		if len(loaded) == 0 {
			continue
		}
		tree := OwnSkillTree(agent)
		if slices.Contains(loaded, realize.SharedSurfaceRoot) {
			tree = realize.SharedSurfaceRoot
		}
		if !slices.Contains(loaded, tree) {
			notices = append(notices, Notice{Code: CodeSkillLayout, Message: fmt.Sprintf("%s skill settings could not be determined (%s). Run %s without --agent to provide %s.", name, err, cli.ProjectCommand(projectDirectory, "acr", "realize"), tree)})
			continue
		}
		var extra []string
		for _, other := range slices.Sorted(maps.Keys(layout.loaded)) {
			if trees := layout.loaded[other]; other != agent && other != "cursor" && other != "copilot" && len(trees) > 1 && slices.Contains(trees, tree) && layout.fallbackTree(tree) == agent {
				extra = append(extra, agentNames[other])
			}
		}
		copies := "Extra copies may be visible."
		if len(extra) != 0 {
			copies = strings.Join(extra, " and ") + " may show each skill twice."
		}
		if _, ok := errors.AsType[missingSQLiteError](err); ok {
			copies += " After installing sqlite3, run " + cli.ProjectCommand(projectDirectory, "acr", "realize") + "."
		}
		notices = append(notices, Notice{Code: CodeSkillLayout, Message: fmt.Sprintf("%s skill settings could not be determined (%s). Using %s so package skills remain available. %s", name, err, tree, copies)})
	}
	return notices
}

// LocalNotices reports agents whose settings on this machine hide every tree
// that a layout chosen with the default settings gives them.
func (layout SkillLayout) LocalNotices(ctx context.Context) []Notice {
	agents := slices.Sorted(maps.Keys(layout.loaded))
	readers, problems := skillDiscovery(ctx, agents)
	var notices []Notice
	for _, agent := range agents {
		trees := layout.loaded[agent]
		if len(loadedTrees(readers[agent], layout.written)) != 0 {
			continue
		}
		from := fmt.Sprintf("this project's skills from %s", strings.Join(trees, " and "))
		message := fmt.Sprintf("%s will not load %s: its skill import is off. %s", agentNames[agent], from, importFix(agent, trees[0]))
		if err := problems[agent]; err != nil {
			message = fmt.Sprintf("%s may not load %s: ACR could not read its import setting (%v). If skills are missing: %s", agentNames[agent], from, err, importFix(agent, trees[0]))
		}
		notices = append(notices, Notice{Code: CodeSkillLayout, Message: message})
	}
	return notices
}

// importFix says how to turn on the user setting that lets agent load tree.
func importFix(agent, tree string) string {
	if agent == "cursor" {
		return `Turn on "Include Third-Party Plugins, Skills, and Other Configs" in Cursor Settings.`
	}
	host := strings.TrimSuffix(strings.TrimPrefix(tree, "."), "/skills")
	key := "GROK_" + strings.ToUpper(host) + "_SKILLS_ENABLED"
	if _, ok := os.LookupEnv(key); ok {
		return "Set " + key + "=1."
	}
	config := "~/.grok/config.toml"
	if dir := os.Getenv("GROK_HOME"); dir != "" {
		config = filepath.Join(dir, "config.toml")
	}
	return fmt.Sprintf("Set skills = true under [compat.%s] in %s, unless your organization's requirements.toml turns it off.", host, config)
}
