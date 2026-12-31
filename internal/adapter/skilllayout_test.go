package adapter

import (
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestSkillLayoutLoadsEachSkillOnceWherePossible(t *testing.T) {
	ctx := WithGrokSystemFiles(t.Context(), defaultSkillSettings(t))
	tests := map[string]struct {
		agents    []string
		shared    bool
		trees     map[string]string
		conflicts []string
	}{
		"claude-code alone": {agents: []string{"claude-code"}, trees: map[string]string{"claude-code": ".claude/skills"}},
		"copilot reuses claude-code": {
			agents: []string{"claude-code", "copilot"},
			trees:  map[string]string{"claude-code": ".claude/skills", "copilot": ".claude/skills"},
		},
		"cursor reads claude-code": {
			agents: []string{"claude-code", "cursor"},
			trees:  map[string]string{"claude-code": ".claude/skills", "cursor": ".claude/skills"},
		},
		"cursor reads codex": {
			agents: []string{"codex", "cursor"},
			trees:  map[string]string{"codex": ".codex/skills", "cursor": ".codex/skills"},
		},
		"grok reads cursor": {
			agents: []string{"cursor", "grok"},
			trees:  map[string]string{"cursor": ".cursor/skills", "grok": ".cursor/skills"},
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
		},
		"all six with sharedSkills": {
			agents: []string{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"}, shared: true,
			trees: map[string]string{
				"antigravity": ".agents/skills", "claude-code": ".claude/skills", "codex": ".agents/skills",
				"copilot": ".agents/skills", "cursor": ".agents/skills", "grok": ".agents/skills",
			},
			conflicts: []string{"grok"},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			layout := Selection{Agents: test.agents, SharedSkills: test.shared}.SkillLayout(ctx)
			for _, agent := range slices.Sorted(maps.Keys(test.trees)) {
				if got := layout.Tree(agent); got != test.trees[agent] {
					t.Errorf("%s tree = %q, want %q", agent, got, test.trees[agent])
				}
				if got, want := layout.Writes(agent), test.trees[agent] == OwnSkillTree(agent); got != want {
					t.Errorf("%s writes = %t, want %t", agent, got, want)
				}
			}
			var conflicted []string
			for _, conflict := range layout.DuplicateSkills() {
				conflicted = append(conflicted, conflict.Agents[0])
			}
			if !slices.Equal(conflicted, test.conflicts) {
				t.Fatalf("conflicted agents = %v, want %v", conflicted, test.conflicts)
			}
			if notices := layout.Notices("."); len(notices) != 0 {
				t.Fatalf("notices with readable settings = %+v", notices)
			}
		})
	}
}

// Every selection gives each agent at least one tree it loads, and names
// each agent left loading more than one.
func TestSkillLayoutServesEverySelection(t *testing.T) {
	ctx := WithGrokSystemFiles(t.Context(), defaultSkillSettings(t))
	agents := slices.Sorted(maps.Keys(skillReaders))
	for mask := 1; mask < 1<<len(agents); mask++ {
		var selected []string
		for index, agent := range agents {
			if mask&(1<<index) != 0 {
				selected = append(selected, agent)
			}
		}
		for _, shared := range []bool{false, true} {
			layout := Selection{Agents: selected, SharedSkills: shared}.SkillLayout(ctx)
			notices := layout.Notices(".")
			for _, agent := range selected {
				loaded := layout.loaded[agent]
				if len(loaded) == 0 {
					t.Fatalf("%v shared=%t: %s loads no skill tree", selected, shared, agent)
				}
				named := slices.ContainsFunc(layout.DuplicateSkills(), func(c SelectionConflict) bool {
					return c.Agents[0] == agent && slices.Equal(c.Trees, loaded)
				})
				if (agent != "cursor" && agent != "copilot" && len(loaded) > 1) != named {
					t.Fatalf("%v shared=%t: %s loads %v, notices %+v", selected, shared, agent, loaded, notices)
				}
			}
		}
	}
}

func defaultSkillSettings(t *testing.T) string {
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

	return filepath.Join(home, "etc", "grok")
}

func TestGrokSkillSourcesAndSharedLayout(t *testing.T) {
	ctx := WithGrokSystemFiles(t.Context(), defaultSkillSettings(t))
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
	if got := selection.SkillLayout(ctx).Tree("grok"); got != ".grok/skills" {
		t.Fatalf("managed defaults: got %s", got)
	}
	file("config.toml", "[compat.claude]\nskills = true\n")
	if got := selection.SkillLayout(ctx).Tree("grok"); got != ".claude/skills" {
		t.Fatalf("user override: got %s", got)
	}
	file("requirements.toml", "[compat.claude]\nskills = false\n")
	if got := selection.SkillLayout(ctx).Tree("grok"); got != ".grok/skills" {
		t.Fatalf("requirements: got %s", got)
	}
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	requireConflict := func() {
		t.Helper()
		layout := selection.SkillLayout(ctx)
		if !layout.Writes("grok") || !slices.ContainsFunc(layout.Notices("."), func(n Notice) bool {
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
	if got := selection.SkillLayout(ctx).Tree("grok"); got != ".claude/skills" {
		t.Fatalf("environment override of ordinary user config: got %s", got)
	}
	selection.Agents = []string{"cursor", "grok"}
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "true")
	if got := selection.SkillLayout(ctx).Tree("grok"); got != ".cursor/skills" {
		t.Fatalf("Cursor compatibility enabled: got %s", got)
	}
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "0")
	if got := selection.SkillLayout(ctx).Tree("grok"); got != ".grok/skills" {
		t.Fatalf("Cursor compatibility disabled: got %s", got)
	}
	selection.SharedSkills = true
	if got := selection.SkillLayout(ctx).Tree("grok"); got != ".agents/skills" {
		t.Fatalf("shared tree with compatibility disabled: got %s", got)
	}
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "broken")
	layout := selection.SkillLayout(ctx)
	if layout.Tree("grok") != ".agents/skills" || !slices.ContainsFunc(layout.Notices("."), func(n Notice) bool {
		return n.Code == CodeSkillLayout && strings.Contains(n.Message, "invalid GROK_CURSOR_SKILLS_ENABLED")
	}) {
		t.Fatalf("uncertain shared layout: %+v", layout)
	}
}

func TestGrokConditionalSkillSetting(t *testing.T) {
	ctx := WithGrokSystemFiles(t.Context(), defaultSkillSettings(t))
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
		layout := Selection{Agents: []string{"claude-code", "grok"}}.SkillLayout(ctx)
		if tree := layout.Tree("grok"); tree != test.tree {
			t.Fatalf("tree = %s, want %s", tree, test.tree)
		}
	}
}

func TestCompatibilityUsesAvailableProjectTrees(t *testing.T) {
	ctx := WithGrokSystemFiles(t.Context(), defaultSkillSettings(t))
	for _, tc := range []struct {
		env    string
		agents []string
		cursor string
	}{
		{"GROK_CLAUDE_SKILLS_ENABLED", []string{"claude-code", "cursor", "grok"}, ".claude/skills"},
		{"GROK_CURSOR_SKILLS_ENABLED", []string{"cursor", "grok"}, ".grok/skills"},
	} {
		t.Run(tc.env, func(t *testing.T) {
			t.Setenv(tc.env, "false")
			layout := Selection{Agents: tc.agents}.SkillLayout(ctx)
			if layout.Tree("cursor") != tc.cursor || layout.Tree("grok") != ".grok/skills" {
				t.Fatalf("Cursor reads %s, Grok reads %s", layout.Tree("cursor"), layout.Tree("grok"))
			}
		})
	}
}

func TestGrokManagedRequirements(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS managed preferences")
	}
	systemDir := defaultSkillSettings(t)
	managed := t.TempDir()
	previous := grokManagedPreferences
	grokManagedPreferences = managed
	t.Cleanup(func() { grokManagedPreferences = previous })
	agents := []string{"claude-code", "grok"}
	if layout := (Selection{Agents: agents}).SkillLayout(withSkillSettings(t.Context(), systemDir)); layout.Writes("grok") || layout.problems["grok"] != nil {
		t.Fatalf("without a managed preference: %+v", layout)
	}
	if err := os.WriteFile(filepath.Join(managed, "ai.x.grok.plist"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	// A pinned import can hide .claude/skills, so Grok gets its own copy.
	layout := Selection{Agents: agents}.SkillLayout(withSkillSettings(t.Context(), systemDir))
	if !layout.Writes("grok") || layout.problems["grok"] == nil {
		t.Fatalf("with a managed preference: %+v", layout)
	}
}

// Without sqlite3, Cursor's import setting is unknown. The native tree that
// fallback adds is reported, not refused as a Grok duplicate.
func TestUnreadableCursorSettingIsANoticeNotARefusal(t *testing.T) {
	systemDir := defaultSkillSettings(t)
	profile := t.TempDir()
	t.Setenv("CURSOR_USER_DATA_DIR", profile)
	db := filepath.Join(profile, "User", "globalStorage", "state.vscdb")
	if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(db, []byte("SQLite format 3\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())

	layout := Selection{Agents: []string{"claude-code", "cursor", "grok"}}.SkillLayout(withSkillSettings(t.Context(), systemDir))

	if conflicts := layout.DuplicateSkills(); len(conflicts) != 0 {
		t.Fatalf("DuplicateSkills() = %+v, want no refusal", conflicts)
	}
	if layout.Tree("cursor") != ".cursor/skills" || !slices.Equal(layout.Loaded("grok"), []string{".claude/skills", ".cursor/skills"}) {
		t.Fatalf("Cursor reads %s, Grok loads %v; want the native fallback", layout.Tree("cursor"), layout.Loaded("grok"))
	}
	notices := layout.Notices("project")
	next := "After installing sqlite3, run " + cli.ProjectCommand("project", "acr", "realize") + "."
	if len(notices) != 1 || !strings.Contains(notices[0].Message, "sqlite3") || !strings.Contains(notices[0].Message, "Grok") || !strings.HasSuffix(notices[0].Message, " "+next) {
		t.Fatalf("Notices() = %+v, want one skill_layout notice naming sqlite3, Grok's extra copy and %q", notices, next)
	}
}

// The notice names a change that really restores the import.
func TestLocalNoticeNamesTheGrokSwitch(t *testing.T) {
	ctx := WithGrokSystemFiles(t.Context(), defaultSkillSettings(t))
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	config := filepath.Join(home, "config.toml")
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(config, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("[compat.claude]\nskills = false\n")
	layout := Selection{Agents: []string{"claude-code", "grok"}}.SkillLayout(WithDefaultSkillSettings(ctx))
	require := func(want string) {
		t.Helper()
		notices := layout.LocalNotices(ctx)
		if len(notices) != 1 || !strings.Contains(notices[0].Message, want) {
			t.Fatalf("notices = %+v, want %q", notices, want)
		}
	}
	require("Set skills = true under [compat.claude] in " + config)
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "0")
	require("Set GROK_CLAUDE_SKILLS_ENABLED=1.")
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	if notices := layout.LocalNotices(ctx); len(notices) != 0 {
		t.Fatalf("notices after the named change = %+v", notices)
	}
}
