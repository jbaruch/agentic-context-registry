package adapter

import (
	"encoding/base64"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestSkillLayoutLoadsEachSkillOnceWherePossible(t *testing.T) {
	defaultSkillSettings(t)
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
			notices: []string{"Grok loads package skills only from .cursor/skills, which it reads while [compat.cursor] skills (overridden by GROK_CURSOR_SKILLS_ENABLED) is on, the default."},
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
				`Cursor loads each package skill from .claude/skills and .codex/skills, and the agents selected beside it leave no layout with one copy. Turn off Cursor's "Include Third-Party Plugins, Skills, and Other Configs" setting and run acr realize to use .cursor/skills.`,
				"Grok loads package skills only from .claude/skills, which it reads while [compat.claude] skills (overridden by GROK_CLAUDE_SKILLS_ENABLED) is on, the default.",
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
				"Grok loads each package skill from .agents/skills and .claude/skills, and the agents selected beside it leave no layout with one copy. Turn off [compat.claude] skills (overridden by GROK_CLAUDE_SKILLS_ENABLED) to load each once.",
			},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			layout := Selection{Agents: test.agents, SharedSkills: test.shared}.SkillLayout(t.Context())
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
	defaultSkillSettings(t)
	agents := slices.Sorted(maps.Keys(skillReaders))
	for mask := 1; mask < 1<<len(agents); mask++ {
		var selected []string
		for index, agent := range agents {
			if mask&(1<<index) != 0 {
				selected = append(selected, agent)
			}
		}
		for _, shared := range []bool{false, true} {
			layout := Selection{Agents: selected, SharedSkills: shared}.SkillLayout(t.Context())
			notices := layout.Notices()
			for _, agent := range selected {
				loaded := layout.loaded[agent]
				if len(loaded) == 0 {
					t.Fatalf("%v shared=%t: %s loads no skill tree", selected, shared, agent)
				}
				name := agentNames[agent]
				if agent == "cursor" && slices.Contains(loaded, ".grok/skills") {
					name = "Cursor CLI"
				}
				named := slices.ContainsFunc(notices, func(notice Notice) bool {
					return strings.HasPrefix(notice.Message, name+" loads each package skill from "+strings.Join(loaded, " and "))
				})
				if (len(loaded) > 1) != named {
					t.Fatalf("%v shared=%t: %s loads %v, notices %+v", selected, shared, agent, loaded, notices)
				}
				gated := slices.ContainsFunc(notices, func(notice Notice) bool {
					return strings.HasPrefix(notice.Message, name+" loads package skills only from "+loaded[0]+", which it reads while ")
				})
				if (len(loaded) == 1 && switchFor(agent, loaded[0]) != "") != gated {
					t.Fatalf("%v shared=%t: %s loads only %v through a setting, notices %+v", selected, shared, agent, loaded, notices)
				}
			}
		}
	}
}

func defaultSkillSettings(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("AppData", home)
	t.Setenv("CURSOR_USER_DATA_DIR", "")
	t.Setenv("GROK_HOME", filepath.Join(home, ".grok"))
	for _, key := range []string{"GROK_CURSOR_SKILLS_ENABLED", "GROK_CLAUDE_SKILLS_ENABLED"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGrokSkillSourcesAndSharedLayout(t *testing.T) {
	defaultSkillSettings(t)
	dir := t.TempDir()
	t.Setenv("GROK_HOME", dir)
	file := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	selection := Selection{Agents: []string{"claude-code", "cursor", "grok"}}
	file("managed_config.toml", "[compat.claude]\nskills = false\n[compat.cursor]\nskills = false\n")
	if got := selection.SkillLayout(t.Context()).Tree("grok"); got != ".grok/skills" {
		t.Fatalf("managed defaults: got %s", got)
	}
	file("config.toml", "[compat.claude]\nskills = true\n")
	if got := selection.SkillLayout(t.Context()).Tree("grok"); got != ".claude/skills" {
		t.Fatalf("user override: got %s", got)
	}
	file("requirements.toml", "[compat.claude]\nskills = false\n")
	if got := selection.SkillLayout(t.Context()).Tree("grok"); got != ".grok/skills" {
		t.Fatalf("requirements: got %s", got)
	}
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	requireConflict := func() {
		t.Helper()
		layout := selection.SkillLayout(t.Context())
		if !layout.Writes("grok") || !slices.ContainsFunc(layout.Notices(), func(n Notice) bool {
			return n.Code == CodeSkillLayout && strings.Contains(n.Message, "GROK_CLAUDE_SKILLS_ENABLED") && strings.Contains(n.Message, "requirements.toml")
		}) {
			t.Fatalf("Grok needs a native tree and a notice for conflicting requirements: %+v", layout)
		}
	}
	requireConflict() // requirements off, environment on
	file("requirements.toml", "[compat.claude]\nskills = true\n")
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "0")
	requireConflict() // requirements on, environment off
	file("requirements.toml", "")
	file("config.toml", "[compat.claude]\nskills = false\n")
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	if got := selection.SkillLayout(t.Context()).Tree("grok"); got != ".claude/skills" {
		t.Fatalf("environment override of ordinary user config: got %s", got)
	}
	selection.Agents = []string{"cursor", "grok"}
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "true")
	if got := selection.SkillLayout(t.Context()).Tree("grok"); got != ".cursor/skills" {
		t.Fatalf("Cursor compatibility enabled: got %s", got)
	}
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "0")
	if got := selection.SkillLayout(t.Context()).Tree("grok"); got != ".grok/skills" {
		t.Fatalf("Cursor compatibility disabled: got %s", got)
	}
	selection.SharedSkills = true
	if got := selection.SkillLayout(t.Context()).Tree("grok"); got != ".agents/skills" {
		t.Fatalf("shared tree with compatibility disabled: got %s", got)
	}
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "broken")
	layout := selection.SkillLayout(t.Context())
	if !layout.Writes("grok") || !slices.ContainsFunc(layout.Notices(), func(n Notice) bool {
		return n.Code == CodeSkillLayout && strings.Contains(n.Message, "invalid GROK_CURSOR_SKILLS_ENABLED")
	}) {
		t.Fatalf("uncertain shared layout: %+v", layout)
	}
}

func TestGrokConditionalSkillSetting(t *testing.T) {
	defaultSkillSettings(t)
	config := filepath.Join(os.Getenv("GROK_HOME"), "config.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o755); err != nil {
		t.Fatal(err)
	}
	const patch = "[[version_overrides]]\nminimum_version = '1.0.116'\n"
	for _, test := range []struct{ body, tree string }{
		{patch + "[version_overrides.compat.claude]\nhooks = false\n", ".claude/skills"},
		{patch + "[version_overrides.compat.claude]\nskills = false\n", ".grok/skills"},
	} {
		if err := os.WriteFile(config, []byte(test.body), 0o600); err != nil {
			t.Fatal(err)
		}
		layout := Selection{Agents: []string{"claude-code", "grok"}}.SkillLayout(t.Context())
		if tree := layout.Tree("grok"); tree != test.tree {
			t.Fatalf("tree = %s, want %s", tree, test.tree)
		}
	}
}

func TestCompatibilityUsesAvailableProjectTrees(t *testing.T) {
	defaultSkillSettings(t)
	for _, tc := range []struct {
		env    string
		agents []string
		cursor string
	}{
		{"GROK_CLAUDE_SKILLS_ENABLED", []string{"claude-code", "cursor", "grok"}, ".claude/skills"},
		{"GROK_CURSOR_SKILLS_ENABLED", []string{"cursor", "grok"}, ".cursor/skills"},
	} {
		t.Run(tc.env, func(t *testing.T) {
			t.Setenv(tc.env, "false")
			layout := Selection{Agents: tc.agents}.SkillLayout(t.Context())
			if layout.Tree("cursor") != tc.cursor || layout.Tree("grok") != ".grok/skills" {
				t.Fatalf("Cursor reads %s, Grok reads %s", layout.Tree("cursor"), layout.Tree("grok"))
			}
			if !slices.ContainsFunc(layout.Notices(), func(n Notice) bool {
				return strings.Contains(n.Message, "Cursor CLI loads each package skill from "+tc.cursor+" and .grok/skills")
			}) {
				t.Fatalf("missing CLI discovery notice: %v", layout.Notices())
			}
		})
	}
}

func TestGrokManagedRequirements(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS preferences domain")
	}
	defaultSkillSettings(t)
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, payload := range []string{base64.StdEncoding.EncodeToString([]byte("[compat.claude]\nskills = false\n")), "malformed!"} {
		body := "#!/bin/sh\n[ \"$5 $6\" = 'ai.x.grok requirements_toml_base64' ] || exit 2\nprintf '%s\\n' 'base64:" + payload + "'\n"
		if err := os.WriteFile(filepath.Join(dir, "osascript"), []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
		layout := Selection{Agents: []string{"claude-code", "grok"}}.SkillLayout(t.Context())
		if !layout.Writes("grok") || (layout.problems["grok"] != nil) != (payload == "malformed!") {
			t.Fatalf("payload %q: %+v", payload, layout)
		}
	}
}
