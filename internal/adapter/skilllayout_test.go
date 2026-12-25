package adapter

import (
	"maps"
	"slices"
	"strings"
	"testing"
)

func TestSkillLayoutLoadsEachSkillOnceWherePossible(t *testing.T) {
	tests := map[string]struct {
		agents  []string
		shared  bool
		trees   map[string]string
		notices []string
	}{
		"claude-code alone": {agents: []string{"claude-code"}, trees: map[string]string{"claude-code": ".claude/skills"}},
		"copilot reuses claude-code": {
			agents: []string{"claude-code", "copilot"},
			trees:  map[string]string{"claude-code": ".claude/skills", "copilot": ".claude/skills"},
		},
		"cursor reads claude-code": {
			agents:  []string{"claude-code", "cursor"},
			trees:   map[string]string{"claude-code": ".claude/skills", "cursor": ".claude/skills"},
			notices: []string{`Cursor loads package skills only from .claude/skills, which it reads while Cursor's "Include Third-Party Plugins, Skills, and Other Configs" setting is on, the default.`},
		},
		"cursor reads codex": {
			agents:  []string{"codex", "cursor"},
			trees:   map[string]string{"codex": ".codex/skills", "cursor": ".codex/skills"},
			notices: []string{`Cursor loads package skills only from .codex/skills, which it reads while Cursor's "Include Third-Party Plugins, Skills, and Other Configs" setting is on, the default.`},
		},
		"grok reads cursor": {
			agents:  []string{"cursor", "grok"},
			trees:   map[string]string{"cursor": ".cursor/skills", "grok": ".cursor/skills"},
			notices: []string{"Grok loads package skills only from .cursor/skills, which it reads while [compat.cursor] skills in ~/.grok/config.toml is on, the default."},
		},
		"antigravity writes its own tree beside codex": {
			agents: []string{"antigravity", "codex"},
			trees:  map[string]string{"antigravity": ".agent/skills", "codex": ".codex/skills"},
		},
		"antigravity reuses the shared surface": {
			agents: []string{"antigravity", "codex"}, shared: true,
			trees: map[string]string{"antigravity": ".agents/skills", "codex": ".agents/skills"},
		},
		"all six": {
			agents: []string{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"},
			trees: map[string]string{
				"antigravity": ".agent/skills", "claude-code": ".claude/skills", "codex": ".codex/skills",
				"copilot": ".claude/skills", "cursor": ".claude/skills", "grok": ".claude/skills",
			},
			notices: []string{
				"Cursor loads each package skill from .claude/skills and .codex/skills, and the agents selected beside it leave no layout with one copy. No Cursor setting leaves exactly one copy.",
				"Grok loads package skills only from .claude/skills, which it reads while [compat.claude] skills in ~/.grok/config.toml is on, the default.",
			},
		},
		"all six with sharedSkills": {
			agents: []string{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"}, shared: true,
			trees: map[string]string{
				"antigravity": ".agents/skills", "claude-code": ".claude/skills", "codex": ".agents/skills",
				"copilot": ".agents/skills", "cursor": ".agents/skills", "grok": ".agents/skills",
			},
			notices: []string{
				"Copilot loads each package skill from .agents/skills and .claude/skills, and the agents selected beside it leave no layout with one copy. No Copilot setting leaves exactly one copy.",
				`Cursor loads each package skill from .agents/skills and .claude/skills, and the agents selected beside it leave no layout with one copy. Turn off Cursor's "Include Third-Party Plugins, Skills, and Other Configs" setting to load each once.`,
				"Grok loads each package skill from .agents/skills and .claude/skills, and the agents selected beside it leave no layout with one copy. Turn off [compat.claude] skills in ~/.grok/config.toml to load each once.",
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			layout := Selection{Agents: test.agents, SharedSkills: test.shared}.SkillLayout()
			for _, agent := range slices.Sorted(maps.Keys(test.trees)) {
				if got := layout.Tree(agent); got != test.trees[agent] {
					t.Errorf("%s tree = %q, want %q", agent, got, test.trees[agent])
				}
				if got, want := layout.Writes(agent), test.trees[agent] == OwnSkillTree(agent); got != want {
					t.Errorf("%s writes = %t, want %t", agent, got, want)
				}
			}
			notices := layout.Notices()
			if len(notices) != len(test.notices) {
				t.Fatalf("notices = %+v, want %d", notices, len(test.notices))
			}
			for index, notice := range notices {
				if notice.Code != CodeSkillLayout || !strings.HasPrefix(notice.Message, test.notices[index]) {
					t.Errorf("notice %d = %+v, want %q", index, notice, test.notices[index])
				}
			}
		})
	}
}

// Every selection gives each agent at least one tree it loads, and names
// each agent left loading more than one, or loading its only copy through a
// user setting.
func TestSkillLayoutServesEverySelection(t *testing.T) {
	agents := slices.Sorted(maps.Keys(skillReaders))
	for mask := 1; mask < 1<<len(agents); mask++ {
		var selected []string
		for index, agent := range agents {
			if mask&(1<<index) != 0 {
				selected = append(selected, agent)
			}
		}
		for _, shared := range []bool{false, true} {
			layout := Selection{Agents: selected, SharedSkills: shared}.SkillLayout()
			notices := layout.Notices()
			for _, agent := range selected {
				loaded := layout.loaded[agent]
				if len(loaded) == 0 {
					t.Fatalf("%v shared=%t: %s loads no skill tree", selected, shared, agent)
				}
				named := slices.ContainsFunc(notices, func(notice Notice) bool {
					return strings.HasPrefix(notice.Message, agentNames[agent]+" loads each package skill from "+strings.Join(loaded, " and "))
				})
				if (len(loaded) > 1) != named {
					t.Fatalf("%v shared=%t: %s loads %v, notices %+v", selected, shared, agent, loaded, notices)
				}
				gated := slices.ContainsFunc(notices, func(notice Notice) bool {
					return strings.HasPrefix(notice.Message, agentNames[agent]+" loads package skills only from "+loaded[0]+", which it reads while ")
				})
				if (len(loaded) == 1 && switchFor(agent, loaded[0]) != "") != gated {
					t.Fatalf("%v shared=%t: %s loads only %v through a setting, notices %+v", selected, shared, agent, loaded, notices)
				}
			}
		}
	}
}
