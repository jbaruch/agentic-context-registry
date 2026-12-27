package adapter

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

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
//   - Cursor 2026.12.23 loads .cursor/skills and .agents/skills, and
//     .claude/skills and .codex/skills while its third-party
//     setting is on, the default (skill roots in the cursor-agent bundle).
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
	"cursor":      {".cursor/skills", realize.SharedSurfaceRoot, ".claude/skills", ".codex/skills"},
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
	// loaded maps each agent to the written trees it loads, its own first.
	readers  map[string][]string
	loaded   map[string][]string
	problems map[string]error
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

// SkillLayout chooses the written trees so that every agent loads each
// package skill, never writing a copy into a tree a selected agent already
// loads another copy from when one copy can serve. Among layouts with the
// fewest extra copies it prefers copies a user setting can remove, then
// agents reading their copy without depending on such a setting, then fewer
// trees. The shared surface is written whenever sharedSkills is on.
func (selection Selection) SkillLayout(ctx context.Context) SkillLayout {
	agents := slices.DeleteFunc(slices.Clone(selection.Agents), func(agent string) bool { return skillReaders[agent] == nil })
	slices.Sort(agents)
	agents = slices.Compact(agents)
	readers, problems := skillDiscovery(ctx, agents)
	var best []string
	var bestScore [4]int
	for mask := 0; mask < 1<<len(agents); mask++ {
		var written []string
		if selection.SharedSkills {
			written = append(written, realize.SharedSurfaceRoot)
		}
		for index, agent := range agents {
			if mask&(1<<index) != 0 {
				written = append(written, OwnSkillTree(agent))
			}
		}
		score, ok := scoreSkillLayout(agents, written, readers)
		if ok && (best == nil || slices.Compare(score[:], bestScore[:]) < 0) {
			best, bestScore = written, score
		}
	}
	// Unknown settings require a native delivery path, but a host might
	// still see retained imports. Include them in subset checks.
	for agent := range problems {
		readers[agent] = skillReaders[agent]
	}
	// The CLI additionally scans Grok's tree with imports on (index.js,
	// cursor-agent 2026.12.23). Count it for visibility and subset safety
	// after choosing a delivery path supported by the documented hosts.
	if slices.Contains(readers["cursor"], ".claude/skills") {
		readers["cursor"] = append(slices.Clone(readers["cursor"]), ".grok/skills")
	}
	return (SkillLayout{readers: readers, problems: problems}).VisibleTrees(best)
}

// VisibleTrees filters this settings snapshot to the trees actually present.
func (layout SkillLayout) VisibleTrees(written []string) SkillLayout {
	layout.loaded = make(map[string][]string)
	for agent, reads := range layout.readers {
		if loaded := loadedTrees(reads, written); len(loaded) > 0 {
			layout.loaded[agent] = loaded
		}
	}
	return layout
}

// Loaded returns the chosen skill trees an agent discovers, in priority order.
func (layout SkillLayout) Loaded(agent string) []string { return layout.loaded[agent] }

func loadedTrees(reads, written []string) []string {
	return slices.DeleteFunc(slices.Clone(reads), func(tree string) bool { return !slices.Contains(written, tree) })
}

// scoreSkillLayout counts extra copies, extra copies no user setting removes,
// agents whose only copy a user setting removes, and written trees. A layout
// where some agent loads nothing fails.
func scoreSkillLayout(agents, written []string, readers map[string][]string) ([4]int, bool) {
	score := [4]int{3: len(written)}
	for _, agent := range agents {
		loaded := loadedTrees(readers[agent], written)
		switch {
		case len(loaded) == 0:
			return score, false
		case len(loaded) > 1:
			score[0] += len(loaded) - 1
			if _, ok := resolvingSettings(agent, loaded); !ok {
				score[1]++
			}
		case switchFor(agent, loaded[0]) != "":
			score[2]++
		}
	}
	return score, true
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

// resolvingSettings finds settings that, turned off, leave agent exactly one
// of loaded.
func resolvingSettings(agent string, loaded []string) ([]string, bool) {
	switches := skillSwitches[agent]
	for mask := 1; mask < 1<<len(switches); mask++ {
		remaining := slices.Clone(loaded)
		var settings []string
		for index, candidate := range switches {
			if mask&(1<<index) != 0 {
				settings = append(settings, candidate.setting)
				remaining = slices.DeleteFunc(remaining, func(tree string) bool { return slices.Contains(candidate.trees, tree) })
			}
		}
		if len(remaining) == 1 {
			return settings, true
		}
	}
	return nil, false
}

// Notices tells the operator about each agent that loads a package skill
// more than once, borrows its only copy through a user setting, or needs
// its native tree because that setting could not be determined.
func (layout SkillLayout) Notices() []Notice {
	var notices []Notice
	for _, agent := range slices.Sorted(maps.Keys(layout.loaded)) {
		loaded, name := layout.loaded[agent], agentNames[agent]
		if agent == "cursor" && slices.Contains(loaded, ".grok/skills") {
			name = "Cursor CLI"
		}
		if err := layout.problems[agent]; err != nil {
			if !slices.Contains(loaded, OwnSkillTree(agent)) {
				notices = append(notices, Notice{Code: CodeSkillLayout, Message: fmt.Sprintf("%s skill settings could not be determined (%s). Run acr realize without --agent to provide %s.", name, err, OwnSkillTree(agent))})
				continue
			}
			notices = append(notices, Notice{Code: CodeSkillLayout, Message: fmt.Sprintf("%s skill settings could not be determined (%s). Using %s so package skills remain available. Extra copies may be visible. Check the setting and run acr realize again.", name, err, OwnSkillTree(agent))})
			continue
		}
		if len(loaded) == 1 {
			if setting := switchFor(agent, loaded[0]); setting != "" {
				notices = append(notices, Notice{Code: CodeSkillLayout, Message: fmt.Sprintf("%s loads package skills only from %s, which it reads while %s is on, the default. Run acr realize after changing the setting to refresh its skill tree.", name, loaded[0], setting)})
			}
			continue
		}
		message := fmt.Sprintf("%s loads each package skill from %s, and the agents selected beside it leave no layout with one copy.", name, strings.Join(loaded, " and "))
		if settings, ok := resolvingSettings(agent, loaded); ok {
			message += " Turn off " + strings.Join(settings, " and ") + " to load each once."
		} else if agent == "cursor" {
			message += " Turn off " + skillSwitches[agent][0].setting + " and run acr realize to use .cursor/skills."
		} else {
			message += fmt.Sprintf(" No %s setting leaves exactly one copy.", name)
		}
		notices = append(notices, Notice{Code: CodeSkillLayout, Message: message})
	}
	return notices
}
