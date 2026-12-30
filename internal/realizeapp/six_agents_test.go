//go:build !windows

package realizeapp

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adaptertest"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// sixAgents are every supported agent, as the issue's coding-policy and
// software-factory projects select them.
var sixAgents = []string{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"}

// Each host's project discovery, stated from its docs independently of the
// adapters: the skill trees it loads, the instruction files it reads package
// rules from, its hook files, and the clause that makes a hook it imports
// stand down.
var hostDiscovery = map[string]struct {
	skills, rules []string
	hooks         map[string]string
}{
	"antigravity": {skills: []string{".agent/skills", ".agents/skills"}, rules: []string{"AGENTS.md"}, hooks: map[string]string{".agent/hooks.json": ""}},
	"claude-code": {skills: []string{".claude/skills"}, rules: []string{"CLAUDE.md", "AGENTS.md"}, hooks: map[string]string{".claude/settings.json": ""}},
	"codex":       {skills: []string{".codex/skills", ".agents/skills"}, rules: []string{"AGENTS.md"}, hooks: map[string]string{".codex/config.toml": ""}},
	"copilot": {skills: []string{".github/skills", ".agents/skills", ".claude/skills"}, rules: []string{"AGENTS.md", "CLAUDE.md"},
		hooks: map[string]string{".github/hooks/acr.json": "", ".claude/settings.json": ""}},
	"cursor": {skills: []string{".cursor/skills", ".agents/skills", ".claude/skills", ".codex/skills", ".grok/skills"}, rules: []string{"AGENTS.md", ".cursor/rules"},
		hooks: map[string]string{".cursor/hooks.json": "", ".claude/settings.json": "CURSOR_VERSION"}},
	"grok": {skills: []string{".grok/skills", ".agents/skills", ".claude/skills", ".cursor/skills"}, rules: []string{"AGENTS.md", "CLAUDE.md", ".cursor/rules"},
		hooks: map[string]string{".grok/hooks/acr.json": "", ".claude/settings.json": "GROK_HOOK_EVENT", ".cursor/hooks.json": "GROK_HOOK_EVENT"}},
}

// policyPackage shapes the fixture like coding-policy and software-factory:
// skills with support files, an always-on and a path-scoped rule, and
// session-start, session-end, pre-tool-use and stop hooks.
func policyPackage(t *testing.T, packageRoot string, value *manifest.Manifest) {
	t.Helper()
	for _, skill := range []string{"coding-contracts", "release"} {
		writeFixture(t, filepath.Join(packageRoot, "skills", skill, "SKILL.md"), []byte("---\nname: "+skill+"\ndescription: Use for "+skill+"\n---\nRead skills/"+skill+"/references/contract.md\n"), 0o644)
		writeFixture(t, filepath.Join(packageRoot, "skills", skill, "references", "contract.md"), []byte("contract\n"), 0o644)
		writeFixture(t, filepath.Join(packageRoot, "skills", skill, "check.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
		value.Artifacts.Skills = append(value.Artifacts.Skills, manifest.SkillArtifact{ID: skill, Path: "skills/" + skill})
	}
	writeFixture(t, filepath.Join(packageRoot, "rules", "always.md"), []byte("rule-marker-always: see skills/release/SKILL.md\n"), 0o644)
	writeFixture(t, filepath.Join(packageRoot, "rules", "scoped.md"), []byte("rule-marker-scoped\n"), 0o644)
	value.Artifacts.Rules = []manifest.RuleArtifact{
		{ID: "always", Path: "rules/always.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationAlways}},
		{ID: "scoped", Path: "rules/scoped.md", Activation: manifest.RuleActivation{Mode: manifest.ActivationPaths, Paths: []string{"skills/**"}}},
	}
	writeFixture(t, filepath.Join(packageRoot, "hooks", "hook.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	value.Artifacts.Hooks = []manifest.HookArtifact{
		{ID: "session-start", Event: manifest.HookSessionStart, Path: "hooks/hook.sh"},
		{ID: "session-end", Event: manifest.HookSessionEnd, Path: "hooks/hook.sh"},
		{ID: "guard", Event: manifest.HookPreToolUse, Path: "hooks/hook.sh", Tool: manifest.HookToolShell},
		{ID: "stop", Event: manifest.HookStop, Path: "hooks/hook.sh"},
	}
}

var tomlCommand = regexp.MustCompile(`(?m)^command = (".*")$`)

// hookCommands lists every command string in a JSON or TOML hook file.
func hookCommands(t *testing.T, root, name string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, name))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var commands []string
	if strings.HasSuffix(name, ".toml") {
		for _, match := range tomlCommand.FindAllStringSubmatch(string(data), -1) {
			var command string
			if err := json.Unmarshal([]byte(match[1]), &command); err != nil {
				t.Fatal(err)
			}
			commands = append(commands, command)
		}
		return commands
	}
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				if command, ok := child.(string); ok && key == "command" {
					commands = append(commands, command)
				}
				walk(child)
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	var document any
	if err := json.Unmarshal(data, &document); err != nil {
		t.Fatal(err)
	}
	walk(document)
	return commands
}

// countIn counts marker in the named files and in every file below the
// named directories.
func countIn(t *testing.T, root string, names []string, marker string) int {
	t.Helper()
	count := 0
	for _, name := range names {
		err := filepath.WalkDir(filepath.Join(root, name), func(path string, entry os.DirEntry, err error) error {
			if os.IsNotExist(err) {
				return nil
			}
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			count += strings.Count(string(data), marker)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return count
}

// skillCopies counts the realized copies of skill in the trees a host loads.
func skillCopies(t *testing.T, root string, trees []string, skill string) []string {
	t.Helper()
	var copies []string
	for _, tree := range trees {
		if _, err := os.Stat(filepath.Join(root, tree, "acr__example__all-agents__"+skill, "SKILL.md")); err == nil {
			copies = append(copies, tree)
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	return copies
}

// All six agents use their default discovery settings.
func TestSixAgentsLoadEachArtifactOnce(t *testing.T) {
	t.Setenv("CURSOR_USER_DATA_DIR", t.TempDir())
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Grok and Copilot hook projection is scoped to Linux and macOS")
	}
	root, packageRoot, state, value := realizationFixture(t)
	initRepository(t, root)
	policyPackage(t, packageRoot, &value)
	state.Project.Agents, state.Project.Freshness = sixAgents, "none"
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	stdout, stderr, status := runCLI(t, application, "realize", "--project", root, "--json")
	if status != cli.ExitSuccess {
		t.Fatalf("realize exit = %d, stderr = %q", status, stderr)
	}
	var reply struct{ Result Result }
	if err := json.Unmarshal([]byte(stdout), &reply); err != nil {
		t.Fatal(err)
	}
	var layout []string
	for _, notice := range reply.Result.Notices {
		if notice.Code == adapter.CodeSkillLayout {
			layout = append(layout, notice.Message)
		}
	}
	if len(layout) != 2 || !strings.HasPrefix(layout[0], "Cursor desktop lists one skill per ID across .claude/skills and .codex/skills") || !strings.HasPrefix(layout[1], "Grok loads package skills only from .claude/skills") {
		t.Fatalf("skill layout notices = %q", layout)
	}

	if got := strings.Count(string(readProjectFile(t, root, "CLAUDE.md")), "\n@AGENTS.md\n"); got != 1 {
		t.Fatalf("Claude has %d imports of the package rule host, want 1", got)
	}
	for _, host := range sixAgents {
		discovery := hostDiscovery[host]
		for _, skill := range []string{"coding-contracts", "release"} {
			copies := skillCopies(t, root, discovery.skills, skill)
			if host == "cursor" {
				// Desktop coalesces by project-relative skill ID, CLI by name.
				if !reflect.DeepEqual(copies, []string{".claude/skills", ".codex/skills"}) {
					t.Errorf("Cursor discovery roots = %v", copies)
				}
			} else if len(copies) != 1 {
				t.Errorf("%s loads skill %s from %v", host, skill, copies)
			}
		}
		for _, marker := range []string{"rule-marker-always", "rule-marker-scoped"} {
			if got := countIn(t, root, discovery.rules, marker); got != 1 {
				t.Errorf("%s loads %s %d times", host, marker, got)
			}
		}
		for _, hook := range []string{"session-start", "session-end", "guard", "stop"} {
			dispatched := 0
			for file, standDown := range discovery.hooks {
				for _, command := range hookCommands(t, root, file) {
					if strings.Contains(command, "__"+hook+"/") && (standDown == "" || !strings.Contains(command, standDown)) {
						dispatched++
					}
				}
			}
			want := 1
			if host == "antigravity" && hook == "session-end" {
				want = 0 // no native event; reported as adapter_hook_skipped
			}
			if dispatched != want {
				t.Errorf("%s dispatches hook %s %d times", host, hook, dispatched)
			}
		}
	}
	if got := string(readProjectFile(t, root, "AGENTS.md")); !strings.Contains(got, "see .codex/skills/acr__example__all-agents__release/SKILL.md") {
		t.Errorf("root rule block links: %s", got)
	}
	if result, err := application.service.Run(isolatedSkillContext(t), root, nil, realize.ModeCheck); err != nil || result.Plan.HasChanges() {
		t.Fatalf("repeat check: %v", err)
	}
}

// Projects realized before the shared layout keep working: the next full
// realization removes ACR's own Cursor rules and skills, and Antigravity's
// shared copies once sharedSkills is off, and leaves user files alone.
func TestSixAgentsMigrateRealizedProjects(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Grok and Copilot hook projection is scoped to Linux and macOS")
	}
	root, packageRoot, state, value := realizationFixture(t)
	initRepository(t, root)
	policyPackage(t, packageRoot, &value)
	value.Artifacts.Hooks = nil
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(root, "AGENTS.md"), []byte("Project notes.\n"), 0o644)
	writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("@AGENTS.md\n"), 0o644)
	writeFixture(t, filepath.Join(root, ".cursor/rules/user.mdc"), []byte("---\nalwaysApply: true\n---\nmine\n"), 0o644)
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	realizeAgents := func(agents []string, shared bool) {
		t.Helper()
		current, err := dependency.LoadState(root)
		if err != nil {
			t.Fatal(err)
		}
		current.Project.SchemaVersion = dependency.CurrentSchemaVersion
		current.Project.Agents, current.Project.SharedSkills, current.Project.Freshness = agents, shared, "none"
		if err := dependency.WriteState(root, current); err != nil {
			t.Fatal(err)
		}
		if _, stderr, status := runCLI(t, application, "realize", "--project", root); status != cli.ExitSuccess {
			t.Fatalf("realize %v shared=%t exit = %d, stderr = %q", agents, shared, status, stderr)
		}
	}
	cursorRule := ".cursor/rules/acr__example__all-agents__always.mdc"
	cursorSkill := ".cursor/skills/acr__example__all-agents__release/SKILL.md"
	sharedSkill := ".agents/skills/acr__example__all-agents__release/SKILL.md"
	ownSkill := ".agent/skills/acr__example__all-agents__release/SKILL.md"

	realizeAgents([]string{"cursor"}, false)
	requireExists(t, root, true, "AGENTS.md", cursorSkill, cursorRule)
	realizeAgents([]string{"antigravity", "codex", "cursor"}, true)
	requireExists(t, root, false, cursorRule, cursorSkill, ownSkill)
	requireExists(t, root, true, sharedSkill, ".cursor/rules/user.mdc")
	adaptertest.DisableCursorImports(t)
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "false")
	realizeAgents(sixAgents, false)
	requireExists(t, root, false, sharedSkill, cursorRule)
	requireExists(t, root, true, ownSkill, cursorSkill, ".cursor/rules/user.mdc")

	realizeAgents([]string{"cursor"}, false)
	requireExists(t, root, true, cursorRule, ".cursor/rules/user.mdc")
	if body := string(readProjectFile(t, root, "AGENTS.md")); body != "Project notes.\n" {
		t.Fatalf("reverting to native Cursor rules left root content %q", body)
	}
}

// A subset whose agent would load skills or rules another agent writes, or
// the shared tree only a full run writes, is refused until it selects that
// agent, so a lock update, a removed skill or a fresh checkout never leaves it
// reading copies nothing refreshed.
func TestSubsetNeedsTheAgentsItReadsFrom(t *testing.T) {
	for _, test := range []struct {
		name                 string
		agents               []string
		subset               string
		shared, realized     bool
		noSkills, dropSkills bool
		refused              string
	}{
		{name: "skills on a fresh checkout", agents: []string{"claude-code", "cursor"}, subset: "cursor", refused: "--agent cursor also needs claude-code because cursor loads package skills from .claude/skills"},
		{name: "removed last skill", agents: []string{"claude-code", "cursor"}, subset: "cursor", realized: true, dropSkills: true, refused: "--agent cursor also needs claude-code because cursor loads package skills from .claude/skills"},
		{name: "kept root rules", agents: []string{"codex", "cursor"}, subset: "cursor", realized: true, noSkills: true, refused: "--agent cursor also needs codex because cursor loads package rules from AGENTS.md"},
		{name: "shared skills for codex", agents: []string{"claude-code", "codex"}, subset: "codex", shared: true, realized: true, refused: "--agent codex also needs claude-code because codex loads package skills from .agents/skills"},
		{name: "shared skills for cursor", agents: []string{"claude-code", "cursor"}, subset: "cursor", shared: true, realized: true, refused: "--agent cursor also needs claude-code because cursor loads package skills from .agents/skills"},
		{name: "shared skills for grok", agents: []string{"claude-code", "grok"}, subset: "grok", shared: true, realized: true, refused: "--agent grok also needs claude-code"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.shared && test.subset == "cursor" {
				adaptertest.DisableCursorImports(t)
			}
			if test.shared && test.subset == "grok" {
				t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "false")
			}
			root, packageRoot, state, value := realizationFixture(t)
			initRepository(t, root)
			policyPackage(t, packageRoot, &value)
			value.Artifacts.Hooks = nil
			if test.noSkills {
				value.Artifacts.Skills = nil
			}
			writeFixture(t, filepath.Join(root, "AGENTS.md"), []byte("Project notes.\n"), 0o644)
			writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("@AGENTS.md\n"), 0o644)
			state.Project.Agents, state.Project.SharedSkills, state.Project.Freshness = test.agents, test.shared, "none"
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			if test.realized {
				if stdout, stderr, status := runCLI(t, application, "realize", "--project", root); status != cli.ExitSuccess {
					t.Fatalf("full realize exit = %d, stdout = %q, stderr = %q", status, stdout, stderr)
				}
			}
			if test.dropSkills {
				value.Artifacts.Skills = nil
				application = &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			}
			before := hashProjectTree(t, root)
			for _, command := range []string{"realize", "check"} {
				stdout, stderr, status := runCLI(t, application, command, "--project", root, "--agent", test.subset)
				if status != cli.ExitUsage || stdout != "" || !strings.Contains(stderr, test.refused) {
					t.Fatalf("%s exit = %d, stdout = %q, stderr = %q, want %q", command, status, stdout, stderr, test.refused)
				}
			}
			if after := hashProjectTree(t, root); !reflect.DeepEqual(after, before) {
				t.Fatal("refused subset changed the project")
			}
			args := []string{"realize", "--project", root}
			for _, agent := range test.agents {
				args = append(args, "--agent", agent)
			}
			if stdout, stderr, status := runCLI(t, application, args...); status != cli.ExitSuccess {
				t.Fatalf("realize with every owner exit = %d, stdout = %q, stderr = %q", status, stdout, stderr)
			}
		})
	}
}

// Changing either host's setting must reconcile the actual package tree on
// disk, including its support files, in both directions on the same project.
func TestRealizeSkillsAfterCompatibilityChange(t *testing.T) {
	for _, agent := range []string{"cursor", "grok"} {
		t.Run(agent, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
			root, packageRoot, state, value := realizationFixture(t)
			initRepository(t, root)
			policyPackage(t, packageRoot, &value)
			value.Artifacts.Rules, value.Artifacts.Hooks = nil, nil
			state.Project.Agents, state.Project.Freshness = []string{"claude-code", agent}, "none"
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, filepath.Join(root, ".grok/config.toml"), []byte("[compat.claude]\nskills = false\n"), 0o600)
			service := NewService(fixtureLoader{root: packageRoot, manifest: value})
			native := "." + agent + "/skills/acr__example__all-agents__release"
			requireLayout := func(nativeExists bool, problem string) {
				t.Helper()
				result, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply)
				if err != nil {
					t.Fatal(err)
				}
				requireExists(t, root, nativeExists, native+"/SKILL.md", native+"/references/contract.md")
				requireExists(t, root, true, ".claude/skills/acr__example__all-agents__release/SKILL.md")
				var warning string
				for _, notice := range result.Notices {
					if notice.Code == adapter.CodeSkillLayout && strings.Contains(notice.Message, "could not be determined") {
						warning = notice.Message
					}
				}
				if problem == "" && warning != "" || problem != "" && (!strings.Contains(warning, problem) || !strings.Contains(warning, "."+agent+"/skills")) {
					t.Fatalf("unexpected fallback notice %q for problem %q", warning, problem)
				}
			}
			requireLayout(false, "") // no user config
			if agent == "cursor" {
				configDir, err := os.UserConfigDir()
				if err != nil {
					t.Fatal(err)
				}
				db := filepath.Join(configDir, "Cursor/User/globalStorage/state.vscdb")
				if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
					t.Fatal(err)
				}
				sql := func(statement string) {
					t.Helper()
					if out, err := exec.Command("sqlite3", "-batch", "-init", os.DevNull, db, statement).CombinedOutput(); err != nil {
						t.Fatalf("fixture database: %v: %s", err, out)
					}
				}
				sql("PRAGMA user_version = 2; CREATE TABLE ItemTable(key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)")
				requireLayout(true, "schema")
				sql("PRAGMA user_version = 1")
				requireLayout(false, "") // existing database, absent key
				sql("INSERT INTO ItemTable VALUES ('cursor/thirdPartyExtensibilityEnabled','false')")
				requireLayout(true, "")
				sql("UPDATE ItemTable SET value = 'true'")
				requireLayout(false, "")
				sql("UPDATE ItemTable SET value = 'invalid'")
				requireLayout(true, "thirdPartyExtensibilityEnabled")
				writeFixture(t, db, []byte("invalid sqlite database"), 0o600)
				requireLayout(true, "state.vscdb")
				// A separate profile has its own setting (absent defaults on).
				t.Setenv("CURSOR_USER_DATA_DIR", filepath.Join(home, "second profile"))
				requireLayout(false, "")
			} else {
				config := filepath.Join(home, ".grok/config.toml")
				writeFixture(t, config, []byte("[compat.claude]\nskills = false\n"), 0o600)
				requireLayout(true, "")
				writeFixture(t, config, []byte("[compat.claude]\nskills = true\n"), 0o600)
				requireLayout(false, "")
				writeFixture(t, config, []byte("[compat.claude]\nskills = 'true'\n"), 0o600)
				requireLayout(true, "compat.claude.skills")
				writeFixture(t, config, []byte("["), 0o600)
				requireLayout(true, "invalid TOML")
				if err := os.Remove(config); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(config, 0o700); err != nil {
					t.Fatal(err)
				}
				requireLayout(true, "config.toml")
			}
		})
	}
}

func TestSubsetCannotMixSkillRevisions(t *testing.T) {
	// Seed the two trees from a valid realization, then add Cursor as
	// could happen after pulling a new project selection.
	root, loader, service := sharedSkillFixture(t, []string{"claude-code", "codex"}, false, firstSource)
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"claude-code", "codex", "cursor", "grok"}
	lock := &state.Lock.Dependencies[0]
	lock.Commit, lock.ContentHash, lock.Tag, lock.PackageVersion = strings.Repeat("b", 40), "sha256:"+strings.Repeat("1", 64), "v2.0.0", "2.0.0"
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0/references/notes.md"), []byte("updated\n"), 0644)
	before := hashProjectTree(t, root)
	for _, subset := range [][]string{{"claude-code"}, {"claude-code", "cursor"}} {
		t.Run(strings.Join(subset, "+"), func(t *testing.T) {
			for _, mode := range []realize.Mode{realize.ModeCheck, realize.ModeApply} {
				_, err := service.Run(isolatedSkillContext(t), root, subset, mode)
				if err == nil || !strings.Contains(err.Error(), ".codex/skills") {
					t.Fatalf("mixed revisions accepted or wrong remedy: %v", err)
				}
				if !reflect.DeepEqual(before, hashProjectTree(t, root)) {
					t.Fatal("refusal wrote files")
				}
			}
		})
	}
	t.Run("unresolved imports", func(t *testing.T) {
		profile := t.TempDir()
		t.Setenv("CURSOR_USER_DATA_DIR", profile)
		writeFixture(t, filepath.Join(profile, "User/globalStorage/state.vscdb"), []byte("invalid"), 0600)
		if _, err := service.Run(isolatedSkillContext(t), root, []string{"claude-code"}, realize.ModeApply); err == nil || !strings.Contains(err.Error(), ".codex/skills") || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
			t.Fatalf("unresolved Cursor imports permit a mixed revision: %v", err)
		}
	})
	adaptertest.DisableCursorImports(t)
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "false")
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
}

func TestFreshSubsetReportsOnlyAvailableTrees(t *testing.T) {
	root, _, service := sharedSkillFixture(t, []string{"claude-code", "codex", "cursor"}, false, firstSource)
	for _, subset := range [][]string{{"claude-code"}, {"claude-code", "cursor"}} {
		result, err := service.Run(isolatedSkillContext(t), root, subset, realize.ModeApply)
		if err != nil {
			t.Fatal(err)
		}
		for _, n := range result.Notices {
			if n.Code == adapter.CodeSkillLayout && strings.Contains(n.Message, ".codex/skills") {
				t.Fatalf("unwritten tree in notice: %s", n.Message)
			}
		}
	}
}

func seedLegacyCursorRule(t *testing.T, root string) string {
	t.Helper()
	// Seed the Cursor whole-file projection produced before root rule blocks.
	const legacy = ".cursor/rules/acr__example__first__guidance.mdc"
	body := []byte("---\nalwaysApply: true\n---\n# Guidance from " + firstSource + "\n")
	writeFixture(t, filepath.Join(root, legacy), body, 0644)
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	hash := appliedHash(body)
	ledger := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{{
		Path: legacy, Mode: 0644, Ownership: realize.OwnershipGenerated, OutputHash: hash,
		Entries: []realize.Entry{{Source: firstSource, ArtifactID: "guidance", SourcePath: "rules/guidance.md", ArtifactKind: realize.ArtifactFile, Adapter: "cursor", AdapterVersion: "1.2.0", ManagedHash: hash}},
	}}}
	state.Lock.Realization, err = realize.EncodeLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	writeApplied(t, root, ledger)
	return legacy
}

func TestEditedCursorRuleRetryKeepsPreview(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"codex", "cursor"}, firstSource)
	legacy := seedLegacyCursorRule(t, root)
	writeFixture(t, filepath.Join(root, legacy), []byte("My local rule\n"), 0644)
	_, stderr, status := runCLI(t, app, "realize", "--dry-run", "--json", "--project", root)
	var failure struct {
		Error struct{ Message string }
	}
	if err := json.Unmarshal([]byte(stderr), &failure); err != nil {
		t.Fatal(err)
	}
	if status != cli.ExitConflict || !strings.Contains(failure.Error.Message, "edited Cursor rule") ||
		!strings.Contains(failure.Error.Message, "acr realize --dry-run --json --project ") {
		t.Fatalf("preview retry: exit %d, %s", status, failure.Error.Message)
	}
}

func TestCursorUsesNativeRulesAcrossSubsets(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"cursor"}, firstSource)
	legacy := seedLegacyCursorRule(t, root)
	before := hashProjectTree(t, root)
	if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"codex"}, realize.ModeApply); err == nil || !strings.Contains(err.Error(), "--agent cursor") || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("legacy rule survived beside new root: %v", err)
	}
	realizeProject(t, app, root)
	requireExists(t, root, true, legacy)
	if countIn(t, root, []string{"AGENTS.md"}, "# Guidance from") != 0 || countIn(t, root, []string{legacy}, "# Guidance from") != 1 {
		t.Fatal("Cursor must read exactly one native rule")
	}
	if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"codex"}, realize.ModeApply); err == nil || !strings.Contains(err.Error(), "cursor") {
		t.Fatalf("expected retained Cursor owner refusal: %v", err)
	}
}

func TestCursorSubsetRefreshesCLIWithDesktopImportsOff(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	root, loader, service := sharedSkillFixture(t, []string{"codex", "cursor"}, false, firstSource)
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	const updated = "Updated package skill\n"
	writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0/SKILL.md"), []byte(updated), 0644)
	before := hashProjectTree(t, root)
	if _, err := service.Run(isolatedSkillContext(t), root, []string{"cursor"}, realize.ModeApply); err == nil || !strings.Contains(err.Error(), "--agent codex") || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("Cursor CLI still selects the retained Codex copy: %v", err)
	}
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	for _, client := range []string{".cursor", ".codex"} {
		if got := string(readProjectFile(t, root, client+"/skills/acr__example__first__skill0/SKILL.md")); got != updated {
			t.Fatalf("%s has %q", client, got)
		}
	}
}

func TestCursorCoalescesDesktopImports(t *testing.T) {
	t.Setenv("CURSOR_USER_DATA_DIR", t.TempDir())
	root, _, service := sharedSkillFixture(t, []string{"claude-code", "codex", "cursor"}, false, firstSource)
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, ".cursor/skills")); !os.IsNotExist(err) {
		t.Fatalf("redundant Cursor skill tree: %v", err)
	}
	if result, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeCheck); err != nil || result.Plan.HasChanges() {
		t.Fatalf("repeat check: %v, %v", result.Plan, err)
	}
	const stale = ".cursor/skills/acr__example__first__skill0/SKILL.md"
	writeFixture(t, filepath.Join(root, stale), []byte("user-owned skill"), 0644)
	before := hashProjectTree(t, root)
	for _, mode := range []realize.Mode{realize.ModeCheck, realize.ModeApply} {
		if _, err := service.Run(isolatedSkillContext(t), root, nil, mode); err == nil || !strings.Contains(err.Error(), stale) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
			t.Fatalf("%s accepted a stale desktop skill or changed files: %v", mode, err)
		}
	}
}

func TestClaudeSubsetWritesImportedRootRules(t *testing.T) {
	for _, companion := range []string{"cursor", "grok"} {
		t.Run(companion, func(t *testing.T) {
			root, loader, app := uninstallFixture(t, []string{"claude-code", "codex", companion}, firstSource)
			writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("@AGENTS.md\n"), 0644)
			writeFixture(t, filepath.Join(root, "AGENTS.md"), []byte("Project notes\n"), 0644)
			check := func(body string) {
				t.Helper()
				if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"claude-code"}, realize.ModeApply); err != nil {
					t.Fatal(err)
				}
				if countIn(t, root, []string{"AGENTS.md"}, body) != 1 {
					t.Fatalf("Claude's imported host is missing %q", body)
				}
			}
			check("# Guidance from " + firstSource)
			state, err := dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			lock := &state.Lock.Dependencies[0]
			lock.Commit, lock.ContentHash = strings.Repeat("b", 40), "sha256:"+strings.Repeat("1", 64)
			lock.Tag, lock.PackageVersion, lock.ReleaseID = "v2.0.0", "2.0.0", 2
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			writeFixture(t, filepath.Join(loader.packages[firstSource].root, "rules/guidance.md"), []byte("# Revised guidance\n"), 0644)
			check("# Revised guidance")
			if countIn(t, root, []string{"AGENTS.md"}, "# Guidance from") != 0 {
				t.Fatal("Claude's imported host retained a stale package rule")
			}
		})
	}
}

func TestPulledRootRuleRetiresBoundLegacyCursorFile(t *testing.T) {
	for _, id := range []string{"guidance", "updated-guidance"} {
		t.Run(id, func(t *testing.T) {
			root, loader, app := uninstallFixture(t, []string{"codex", "cursor"}, firstSource)
			initRepository(t, root)
			writeFixture(t, filepath.Join(root, "AGENTS.md"), []byte("Project notes\n"), 0644)
			gitFixtureCommand(t, root, "add", "AGENTS.md")
			loader.packages[firstSource].manifest.Artifacts.Rules[0].ID = id
			realizeProject(t, app, root)
			const legacy = ".cursor/rules/acr__example__first__guidance.mdc"
			body := []byte("---\nalwaysApply: true\n---\n# Guidance from " + firstSource + "\n")
			writeFixture(t, filepath.Join(root, legacy), body, 0644)
			hash := appliedHash(body)
			receipt := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{{
				Path: legacy, Mode: 0644, Ownership: realize.OwnershipGenerated, OutputHash: hash,
				Entries: []realize.Entry{{Source: firstSource, ArtifactID: "guidance", SourcePath: "rules/guidance.md", ArtifactKind: realize.ArtifactFile, Adapter: "cursor", AdapterVersion: "1.2.0", ManagedHash: hash}},
			}}}
			writeApplied(t, root, receipt)
			for _, changed := range []string{"tracked", "edited"} {
				t.Run(changed, func(t *testing.T) {
					switch changed {
					case "tracked":
						gitFixtureCommand(t, root, "add", "-f", legacy)
						t.Cleanup(func() { gitFixtureCommand(t, root, "rm", "--cached", "--", legacy) })
					case "edited":
						writeFixture(t, filepath.Join(root, legacy), []byte("My local rule\n"), 0644)
						t.Cleanup(func() {
							writeFixture(t, filepath.Join(root, legacy), body, 0644)
							writeApplied(t, root, receipt)
						})
					}
					before := hashProjectTree(t, root)
					if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"codex"}, realize.ModeApply); err == nil || !strings.Contains(err.Error(), legacy) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
						t.Fatalf("expected to preserve the %s Cursor rule: %v", changed, err)
					}
				})
			}
			if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"codex"}, realize.ModeApply); err != nil {
				t.Fatal(err)
			}
			requireExists(t, root, false, legacy)
			if _, err := app.service.Run(isolatedSkillContext(t), root, nil, realize.ModeCheck); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLostLedgerRecoversNativeAntigravitySkill(t *testing.T) {
	root, loader, service := sharedSkillFixture(t, sixAgents, false, firstSource)
	const descriptor = "skills/skill0/SKILL.md"
	source := filepath.Join(loader.packages[firstSource].root, descriptor)
	const header = "---\nname: skill0\ndescription: Test skill.\n---\n"
	writeFixture(t, source, []byte(header+"First revision.\n"), 0644)
	before := loadStateForRecovery(t, root)
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	if err := dependency.WriteState(root, before); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, source, []byte(header+"Updated revision.\n"), 0644)
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	if got := string(readProjectFile(t, root, ".agent/skills/acr__example__first__skill0/SKILL.md")); got != header+"Updated revision.\n" {
		t.Fatal(got)
	}
}

func TestRebuiltLockMovesCodexSkillsToSharedTree(t *testing.T) {
	for _, receipt := range []string{"bound", "missing"} {
		t.Run(receipt, func(t *testing.T) {
			root, loader, service := sharedSkillFixture(t, []string{"codex"}, false, firstSource)
			writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0/SKILL.md"),
				[]byte("---\nname: skill0\ndescription: Test skill.\n---\n"), 0644)
			state := loadStateForRecovery(t, root)
			ctx := isolatedSkillContext(t)
			if _, err := service.Run(ctx, root, nil, realize.ModeApply); err != nil {
				t.Fatal(err)
			}
			// Dependency resolution rebuilt the lock without realization ownership.
			state.Project.Agents = []string{"antigravity", "codex", "grok"}
			state.Project.SchemaVersion = dependency.CurrentSchemaVersion
			state.Project.SharedSkills = true
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			const skill = "/skills/acr__example__first__skill0/"
			if receipt == "missing" {
				if err := os.Remove(filepath.Join(root, appliedPath)); err != nil {
					t.Fatal(err)
				}
				before := hashProjectTree(t, root)
				_, err := service.Run(ctx, root, nil, realize.ModeApply)
				var conflict *realize.ConflictError
				if !errors.As(err, &conflict) || !strings.Contains(err.Error(), ".codex"+skill+"SKILL.md") ||
					!reflect.DeepEqual(before, hashProjectTree(t, root)) {
					t.Fatalf("expected unverified native skill to block migration before writes: %v", err)
				}
				return
			}
			if _, err := service.Run(ctx, root, nil, realize.ModeApply); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{"SKILL.md", "references/notes.md", "run.sh"} {
				requireExists(t, root, false, ".codex"+skill+file)
				requireExists(t, root, true, ".agents"+skill+file)
			}
			if _, err := service.Run(ctx, root, nil, realize.ModeCheck); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestLostLedgerDetectsLegacyCursorRuleBeforeWriting(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"cursor"}, firstSource)
	const legacy = ".cursor/rules/acr__example__first__guidance.mdc"
	writeFixture(t, filepath.Join(root, legacy), []byte("My legacy rule\n"), 0644)
	before := hashProjectTree(t, root)
	if _, err := app.service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err == nil || !strings.Contains(err.Error(), legacy) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("first realization with unverified legacy rule: %v", err)
	}
}

func TestPulledLockRetiresBoundSkillTree(t *testing.T) {
	t.Setenv("CURSOR_USER_DATA_DIR", t.TempDir())
	for _, tc := range []struct {
		agent, replacement string
		agents             []string
		shared             bool
	}{
		{"cursor", ".codex", []string{"cursor", "codex"}, false},
		{"codex", ".agents", []string{"codex"}, true},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			root, _, old := sharedSkillFixture(t, []string{tc.agent}, false, firstSource)
			if _, err := old.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
				t.Fatal(err)
			}
			peer, _, current := sharedSkillFixture(t, tc.agents, tc.shared, firstSource)
			if _, err := current.Run(isolatedSkillContext(t), peer, nil, realize.ModeApply); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{dependency.ProjectFilename, dependency.LockFilename} {
				writeFixture(t, filepath.Join(root, file), readProjectFile(t, peer, file), 0644)
			}
			const skill = "/skills/acr__example__first__skill0/"
			if _, err := current.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"SKILL.md", "references/notes.md", "run.sh"} {
				requireExists(t, root, false, "."+tc.agent+skill+name)
				requireExists(t, root, true, tc.replacement+skill+name)
			}
		})
	}
}

func TestPulledLockReportsChangedLegacySkillFilesTogether(t *testing.T) {
	root, _, old := sharedSkillFixture(t, []string{"codex"}, false, firstSource)
	if _, err := old.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	peer, loader, current := sharedSkillFixture(t, []string{"codex"}, true, firstSource)
	files := []string{"SKILL.md", "references/notes.md"}
	for _, name := range files {
		writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0", name), []byte("New revision.\n"), 0644)
	}
	if _, err := current.Run(isolatedSkillContext(t), peer, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{dependency.ProjectFilename, dependency.LockFilename} {
		writeFixture(t, filepath.Join(root, file), readProjectFile(t, peer, file), 0644)
	}
	before := hashProjectTree(t, root)
	_, err := current.Run(isolatedSkillContext(t), root, nil, realize.ModeApply)
	if err == nil || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("expected migration to preserve all former files: %v", err)
	}
	for _, name := range files {
		if !strings.Contains(err.Error(), ".codex/skills/acr__example__first__skill0/"+name) {
			t.Fatalf("missing migration conflict for %s: %v", name, err)
		}
	}
}

func TestGrokAllowsExternalSupportFileLink(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"grok"}, false)
	dir := filepath.Join(root, ".grok/skills/manual")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	external := filepath.Join(t.TempDir(), "notes.md")
	writeFixture(t, external, []byte("User reference\n"), 0644)
	if err := os.Symlink(external, filepath.Join(dir, "notes.md")); err != nil {
		t.Fatal(err)
	}
	realizeGrokSubset(t, app, root)
	if err := os.Symlink(external, filepath.Join(dir, "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := runCLI(t, app, "check", "--project", root); code == 0 || !strings.Contains(stderr, "outside the project") {
		t.Fatalf("external descriptor: %d %s", code, stderr)
	}
}

func TestPulledCursorLockCannotHideStaleCLISkill(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	root, _, service := sharedSkillFixture(t, []string{"codex", "cursor"}, false, firstSource)
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}

	// Pull a Cursor-only lock already realized by a different checkout.
	peer, loader, updated := sharedSkillFixture(t, []string{"cursor"}, false, firstSource)
	const revision = "Updated skill instructions.\n"
	writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0/SKILL.md"), []byte(revision), 0644)
	if _, err := updated.Run(isolatedSkillContext(t), peer, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{dependency.ProjectFilename, dependency.LockFilename} {
		writeFixture(t, filepath.Join(root, file), readProjectFile(t, peer, file), 0644)
	}

	const stale = ".codex/skills/acr__example__first__skill0/SKILL.md"
	before := hashProjectTree(t, root)
	for _, mode := range []realize.Mode{realize.ModeApply, realize.ModeCheck} {
		if _, err := updated.Run(isolatedSkillContext(t), root, nil, mode); err == nil || !strings.Contains(err.Error(), stale) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
			t.Fatalf("%s accepted stale CLI winner or changed files: %v", mode, err)
		}
	}
	if err := os.Rename(filepath.Join(root, filepath.Dir(stale)), filepath.Join(root, "reviewed-old-skill")); err != nil {
		t.Fatal(err)
	}
	if _, err := updated.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	if got := string(readProjectFile(t, root, ".cursor/skills/acr__example__first__skill0/SKILL.md")); got != revision {
		t.Fatalf("Cursor skill: %q", got)
	}
}

func TestClaudeSubsetRecognizesManagedAntigravityImport(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"claude-code", "antigravity"}, firstSource)
	realizeProject(t, app, root)
	before := hashProjectTree(t, root)
	if result, err := app.service.Run(isolatedSkillContext(t), root, []string{"claude-code"}, realize.ModeCheck); err != nil ||
		result.Plan.HasChanges() || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("current Claude subset: %v, plan %+v", err, result.Plan)
	}
}

func TestFreshCodexSubsetPlansSharedRuleHost(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"claude-code", "codex", "cursor"}, firstSource)
	writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("Personal notes.\n"), 0644)
	if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"codex"}, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	if countIn(t, root, []string{"AGENTS.md"}, "# Guidance from "+firstSource) != 1 ||
		string(readProjectFile(t, root, "CLAUDE.md")) != "Personal notes.\n" {
		t.Fatal("Codex subset failed to deliver rules or changed omitted Claude notes")
	}
}

func TestCodexSubsetRetainsExistingClaudeRuleHost(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"claude-code"}, firstSource)
	realizeProject(t, app, root)
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"claude-code", "codex", "cursor", "grok"}
	prior := state.Lock
	for _, lost := range []bool{false, true} {
		remedy := "--agent claude-code"
		if lost {
			state.Lock.Realization, state.Lock.RealizationHash = nil, ""
			remedy = "Restore the previous realization ledger"
		}
		if err := dependency.WriteState(root, state); err != nil {
			t.Fatal(err)
		}
		before := hashProjectTree(t, root)
		if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"codex"}, realize.ModeApply); err == nil ||
			!strings.Contains(err.Error(), remedy) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
			t.Fatalf("expected retained Claude host conflict before writing: %v", err)
		}
	}
	state.Lock = prior
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	if _, err := app.service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatalf("full realization with restored ledger: %v", err)
	}
}

func TestSubsetReportsEveryOrphanClaudeBlock(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"claude-code"}, firstSource, secondSource)
	const host = "CLAUDE.md"
	const notes = "Personal notes.\n"
	writeFixture(t, filepath.Join(root, host), []byte(notes), 0644)
	const nested = ".claude/CLAUDE.md"
	writeFixture(t, filepath.Join(root, nested), []byte(notes), 0644)
	realizeProject(t, app, root)
	original := string(readProjectFile(t, root, host))
	// Earlier realizations wrote identical blocks to both independent Claude roots.
	writeFixture(t, filepath.Join(root, nested), []byte(original), 0644)
	ids := regexp.MustCompile(`<!-- acr:begin id=([0-9a-f]+) `).FindAllStringSubmatch(original, -1)
	if len(ids) != 2 {
		t.Fatalf("expected two rule blocks: %s", original)
	}
	state := loadStateForRecovery(t, root)
	state.Lock.Realization, state.Lock.RealizationHash = nil, ""
	state.Project.Dependencies = state.Project.Dependencies[:1]
	state.Lock.Dependencies = state.Lock.Dependencies[:1]
	state.Project.Agents = []string{"claude-code", "codex", "cursor"}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	_, err := app.service.Run(isolatedSkillContext(t), root, []string{"codex"}, realize.ModeApply)
	for _, file := range []string{host, nested} {
		for _, match := range ids {
			if err == nil || !strings.Contains(err.Error(), file+" "+match[1]) {
				t.Fatalf("missing reviewed span %s %s in refusal: %v", file, match[1], err)
			}
		}
		writeFixture(t, filepath.Join(root, file), []byte(notes), 0644)
	}
	writeFixture(t, filepath.Join(root, "reviewed-backup.md"), []byte(original), 0644)
	if _, err := app.service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readProjectFile(t, root, host)), notes) {
		t.Fatal("manual recovery lost personal notes")
	}
}

func TestAntigravityAllowsIndependentCodexRuleHost(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"claude-code", "codex", "antigravity"}, firstSource)
	writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("Personal notes.\n"), 0644)
	realizeProject(t, app, root)
	if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"codex"}, realize.ModeCheck); err != nil {
		t.Fatal(err)
	}
}

func TestDeselectedCursorKeepsTrackedRuleOnRerun(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"codex", "cursor"}, firstSource)
	initRepository(t, root)
	rule := seedLegacyCursorRule(t, root)
	gitFixtureCommand(t, root, "add", "-f", rule)
	state := loadStateForRecovery(t, root)
	state.Project.Agents = []string{"codex"}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []realize.Mode{realize.ModeApply, realize.ModeApply, realize.ModeCheck} {
		if _, err := app.service.Run(isolatedSkillContext(t), root, nil, mode); err != nil {
			t.Fatal(err)
		}
		requireExists(t, root, true, rule)
	}
	state = loadStateForRecovery(t, root)
	state.Project.Agents = []string{"codex", "grok"}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	if _, err := app.service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err == nil || !strings.Contains(err.Error(), rule) {
		t.Fatalf("Grok accepted the unbound legacy rule: %v", err)
	}
	requireExists(t, root, true, rule)
}

func TestCursorAcceptsIndependentNestedClaudeRoot(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"claude-code", "codex", "cursor"}, firstSource)
	writeFixture(t, filepath.Join(root, ".claude/CLAUDE.md"), []byte("Personal notes.\n"), 0644)
	realizeProject(t, app, root)
	if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"codex"}, realize.ModeCheck); err != nil {
		t.Fatal(err)
	}
}

func TestNestedSkillDoesNotClaimTopLevelDirectoryID(t *testing.T) {
	for _, agent := range []string{"cursor", "grok"} {
		t.Run(agent, func(t *testing.T) {
			root, loader, service := sharedSkillFixture(t, []string{agent}, false, firstSource)
			writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0/assets/template/SKILL.md"), []byte("---\nname: nested-example\ndescription: Example.\n---\n"), 0644)
			writeFixture(t, filepath.Join(root, ".claude/skills/template/SKILL.md"), []byte("---\nname: personal-template\ndescription: Local guide.\n---\n"), 0644)
			for _, mode := range []realize.Mode{realize.ModeApply, realize.ModeCheck} {
				if _, err := service.Run(isolatedSkillContext(t), root, nil, mode); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestUnknownGrokSettingsKeepNestedDescriptorIdentity(t *testing.T) {
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "")
	root, loader, service := sharedSkillFixture(t, []string{"grok", "claude-code"}, false, firstSource)
	writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0/assets/template/SKILL.md"), []byte("---\nname: sample\ndescription: Nested example.\n---\n"), 0644)
	for _, mode := range []realize.Mode{realize.ModeApply, realize.ModeCheck} {
		if _, err := service.Run(isolatedSkillContext(t), root, nil, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGrokOnlyRecognizesLegacyCursorRuleBesideClaudeHost(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"grok"}, firstSource)
	writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("Personal notes.\n"), 0644)
	const rule = ".cursor/rules/acr__example__first__guidance.mdc"
	writeFixture(t, filepath.Join(root, rule), []byte("Previous package rule.\n"), 0644)
	before := hashProjectTree(t, root)
	if _, err := app.service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err == nil ||
		!strings.Contains(err.Error(), rule) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("Grok-only rule conflict: %v", err)
	}
}

func TestDistinctCaseSensitiveTreesDoNotAliasPlannedSkill(t *testing.T) {
	root := t.TempDir()
	writer, reader := filepath.Join(root, "skills"), filepath.Join(root, "Skills")
	if err := os.Mkdir(writer, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(reader, 0755); os.IsExist(err) {
		t.Skip("requires distinct case-sensitive directories")
	} else if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(writer, "demo", "SKILL.md")
	visible := filepath.Join(reader, "demo", "SKILL.md")
	got, err := plannedDiscoveryPath(visible, map[string]bool{target: false})
	if err != nil || filepath.Clean(got) != visible {
		t.Fatalf("planned descriptor in a distinct tree: %q, %v", got, err)
	}
}

func TestRestoredSkillResolvesCursorDiscoveryLink(t *testing.T) {
	adaptertest.DisableCursorImports(t)
	root, _, service := sharedSkillFixture(t, []string{"claude-code", "codex", "cursor"}, false, firstSource)
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, ".grok"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../.claude/skills", filepath.Join(root, ".grok/skills")); err != nil {
		t.Fatal(err)
	}
	const skill = "acr__example__first__skill0"
	if err := os.RemoveAll(filepath.Join(root, ".claude/skills")); err != nil {
		t.Fatal(err)
	}
	result, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply)
	if err != nil || result.SkillAliases[skill][".grok/skills"] != ".claude/skills" {
		t.Fatalf("restored skill reader: %v, %v", result.SkillAliases, err)
	}
	requireExists(t, root, true, ".grok/skills/"+skill+"/SKILL.md")
}

func TestCursorLinkedSharedTreeFollowsNativeSkill(t *testing.T) {
	root, _, service := sharedSkillFixture(t, []string{"cursor", "claude-code"}, false, firstSource)
	if err := os.Symlink("../.claude/skills", filepath.Join(root, ".agents/skills")); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []realize.Mode{realize.ModeApply, realize.ModeApply, realize.ModeCheck} {
		result, err := service.Run(isolatedSkillContext(t), root, nil, mode)
		if err != nil || mode == realize.ModeCheck && result.Plan.HasChanges() {
			t.Fatalf("%s: %v, plan %+v", mode, err, result.Plan)
		}
		if mode == realize.ModeCheck && result.SkillAliases["acr__example__first__skill0"][".agents/skills"] != ".claude/skills" {
			t.Fatalf("linked skill not attributed to Claude: %v", result.SkillAliases)
		}
	}
}

func TestExternalDiscoveryDoesNotClaimLegacyFiles(t *testing.T) {
	t.Run("unselected Cursor rules", func(t *testing.T) {
		root, _, app := uninstallFixture(t, []string{"codex"}, firstSource)
		external := t.TempDir()
		writeFixture(t, filepath.Join(external, "rules/acr__example__first__guidance.mdc"), []byte("Personal rule\n"), 0644)
		if err := os.Symlink(external, filepath.Join(root, ".cursor")); err != nil {
			t.Fatal(err)
		}
		realizeProject(t, app, root)
		requireExists(t, external, true, "rules/acr__example__first__guidance.mdc")
	})
	t.Run("active Cursor external rule", func(t *testing.T) {
		root, _, app := uninstallFixture(t, []string{"cursor"}, firstSource)
		external := t.TempDir()
		const rule = "acr__example__first__guidance.mdc"
		writeFixture(t, filepath.Join(external, rule), []byte("Personal rule\n"), 0644)
		if err := os.MkdirAll(filepath.Join(root, ".cursor"), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(external, filepath.Join(root, ".cursor/rules")); err != nil {
			t.Fatal(err)
		}
		if _, err := app.service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err == nil || !strings.Contains(err.Error(), rule) {
			t.Fatalf("expected external legacy rule to be reported: %v", err)
		}
		requireExists(t, external, true, rule)
		requireExists(t, root, false, "AGENTS.md")
	})
	t.Run("Grok discovery through an external parent", func(t *testing.T) {
		root, _, service := sharedSkillFixture(t, []string{"grok"}, false, firstSource)
		external := t.TempDir()
		if err := os.Symlink(external, filepath.Join(root, ".cursor")); err != nil {
			t.Fatal(err)
		}
		link := filepath.Join(external, "skills")
		if err := os.Symlink(filepath.Join(root, ".grok/skills"), link); err != nil {
			t.Fatal(err)
		}
		before := readProjectFile(t, root, ".agents/registry.lock")
		if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err == nil ||
			!strings.Contains(err.Error(), "remove or redirect the discovery link") || !bytes.Equal(before, readProjectFile(t, root, ".agents/registry.lock")) {
			t.Fatalf("expected refusal before activating external link: %v", err)
		}
		requireExists(t, root, false, ".grok/skills")
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
		if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
			t.Fatal(err)
		}
		writeFixture(t, filepath.Join(external, "skills/example/SKILL.md"), []byte("User skill\n"), 0644)
		_, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeCheck)
		if err == nil || !strings.Contains(err.Error(), ".cursor/skills outside the project") {
			t.Fatalf("expected external skill tree refusal: %v", err)
		}
	})
	t.Run("Cursor skill import", func(t *testing.T) {
		root, _, service := sharedSkillFixture(t, []string{"cursor"}, false, firstSource)
		external := t.TempDir()
		if err := os.Symlink(external, filepath.Join(root, ".claude")); err != nil {
			t.Fatal(err)
		}
		if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
			t.Fatal(err)
		}
		const descriptor = "skills/acr__example__first__skill0/SKILL.md"
		writeFixture(t, filepath.Join(external, descriptor), []byte("Personal skill\n"), 0644)
		if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err == nil || !strings.Contains(err.Error(), ".claude/"+descriptor) {
			t.Fatalf("expected external discovered copy to be reported: %v", err)
		}
		requireExists(t, external, true, descriptor)
	})
}

func TestLinkedNativeSkillFollowsReplacement(t *testing.T) {
	for _, tc := range []struct {
		agents         []string
		native, target string
		shared         bool
	}{
		{[]string{"claude-code", "copilot"}, ".github", "../.claude/skills", false},
		{[]string{"antigravity"}, ".agent", "../.agents/skills", true},
	} {
		t.Run(tc.native, func(t *testing.T) {
			root, loader, service := sharedSkillFixture(t, tc.agents, tc.shared, firstSource)
			writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0/SKILL.md"), []byte("---\nname: skill0\ndescription: Linked skill.\n---\n"), 0644)
			if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(root, tc.native), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.target, filepath.Join(root, tc.native, "skills")); err != nil {
				t.Fatal(err)
			}
			for _, mode := range []realize.Mode{realize.ModeApply, realize.ModeCheck} {
				result, err := service.Run(isolatedSkillContext(t), root, nil, mode)
				if err != nil || result.Plan.HasChanges() {
					t.Fatalf("%s: %v, plan %+v", mode, err, result.Plan)
				}
			}
		})
	}
}

func TestUnreadableCursorImportsExplainGrokDuplicate(t *testing.T) {
	profile := t.TempDir()
	t.Setenv("CURSOR_USER_DATA_DIR", profile)
	writeFixture(t, filepath.Join(profile, "User/globalStorage/state.vscdb"), []byte("invalid"), 0600)
	root, _, service := sharedSkillFixture(t, []string{"cursor", "claude-code", "grok"}, false, firstSource)
	_, stderr, code := runCLI(t, &Application{service: service}, "realize", "--project", root)
	if code != cli.ExitUsage || !strings.Contains(stderr, "Cannot determine Cursor skill settings") || !strings.Contains(stderr, "[compat.") || strings.Contains(stderr, "Run acr realize") {
		t.Fatalf("unreadable Cursor settings: %d %s", code, stderr)
	}
}

func TestCursorUnknownImportsUsesOneSharedSkill(t *testing.T) {
	profile := t.TempDir()
	t.Setenv("CURSOR_USER_DATA_DIR", profile)
	writeFixture(t, filepath.Join(profile, "User/globalStorage/state.vscdb"), []byte("invalid"), 0600)
	root, _, service := sharedSkillFixture(t, []string{"cursor"}, true, firstSource)
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	requireExists(t, root, true, ".agents/skills/acr__example__first__skill0/SKILL.md")
	requireExists(t, root, false, ".cursor/skills/acr__example__first__skill0/SKILL.md")
}

func TestClaudeSubsetChecksSourceModeRuleRevision(t *testing.T) {
	root, loader, app := uninstallFixture(t, []string{"claude-code", "codex"}, firstSource)
	initRepository(t, root)
	writeFixture(t, filepath.Join(root, "AGENTS.source.md"), []byte("Project notes.\n"), 0644)
	realizeProject(t, app, root)
	writeFixture(t, filepath.Join(loader.packages[firstSource].root, "rules/guidance.md"), []byte("Updated guidance.\n"), 0644)
	before := hashProjectTree(t, root)
	for _, mode := range []realize.Mode{realize.ModeCheck, realize.ModeApply} {
		if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"claude-code"}, mode); err == nil || !strings.Contains(err.Error(), "codex") || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
			t.Fatalf("%s accepted stale imported rules or changed files: %v", mode, err)
		}
	}
}

func TestCursorClaudeRuleImport(t *testing.T) {
	root, _, app := uninstallFixture(t, []string{"claude-code", "cursor"}, firstSource)
	writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("Keep these project notes.\n"), 0644)
	for range 2 {
		realizeProject(t, app, root)
		if countIn(t, root, []string{"AGENTS.md", "CLAUDE.md"}, "# Guidance from") != 1 || countIn(t, root, []string{"CLAUDE.md"}, "@AGENTS.md") != 1 || countIn(t, root, []string{"CLAUDE.md"}, "Keep these project notes.") != 1 {
			t.Fatal("expected one rule body and a Claude import")
		}
	}
}

func TestRealizeRetiresSharedSkills(t *testing.T) {
	root, _, service := sharedSkillFixture(t, []string{"claude-code", "grok"}, true, firstSource)
	app := &Application{service: service}
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "0")
	realizeGrokSubset(t, app, root)
	const descriptor = ".agents/skills/acr__example__first__skill0/SKILL.md"
	original := readProjectFile(t, root, descriptor)
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	before := hashProjectTree(t, root)
	_, stderr, status := runCLI(t, app, "realize", "--dry-run", "--project", root)
	if status != 0 || strings.Count(stderr, "Would change sharedSkills from true to false") != 1 || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("preview exit %d: %s", status, stderr)
	}
	writeFixture(t, filepath.Join(root, descriptor), []byte(string(original)+"owner edit\n"), 0644)
	edited := hashProjectTree(t, root)
	_, stderr, status = runCLI(t, app, "realize", "--project", root)
	if status != cli.ExitConflict || !reflect.DeepEqual(edited, hashProjectTree(t, root)) {
		t.Fatalf("edited shared skill exit %d: %s", status, stderr)
	}
	writeFixture(t, filepath.Join(root, descriptor), original, 0644)
	realizeGrokSubset(t, app, root)
	requireExists(t, root, false, descriptor)
	requireExists(t, root, true, ".claude/skills/acr__example__first__skill0/SKILL.md")
}

func TestGrokRetiresOwnedSkillsAndRefusesUnowned(t *testing.T) {
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	root, _, service := sharedSkillFixture(t, []string{"claude-code", "grok"}, false, firstSource)
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"grok"}
	if err = dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	const stale = ".claude/skills/acr__example__first__skill0/SKILL.md"
	if _, err = service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	requireExists(t, root, false, stale)
	writeFixture(t, filepath.Join(root, stale), []byte("previous revision\n"), 0644)
	before := hashProjectTree(t, root)
	for _, mode := range []realize.Mode{realize.ModeCheck, realize.ModeApply} {
		if _, err = service.Run(isolatedSkillContext(t), root, nil, mode); err == nil || !strings.Contains(err.Error(), stale) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
			t.Fatalf("%s accepted stale skill: %v", mode, err)
		}
	}
}

func TestRealizeReportsSkillDestinations(t *testing.T) {
	root, pkg, state, value := realizationFixture(t)
	policyPackage(t, pkg, &value)
	state.Project.Agents = sixAgents
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	app := &Application{service: NewService(fixtureLoader{root: pkg, manifest: value})}
	out, err, status := runCLI(t, app, "realize", "--project", root)
	if status != 0 {
		t.Fatalf("destinations missing: %d %s %s", status, out, err)
	}
	for _, agent := range sixAgents {
		_, rest, ok := strings.Cut(out, "\n"+agent+": ")
		line, _, _ := strings.Cut(rest, "\n")
		if !ok || !strings.Contains(line, "/skills/") || (agent == "antigravity" && (!strings.Contains(line, ".agent/skills/") || !strings.Contains(line, "AGENTS.md"))) {
			t.Fatalf("%s destinations: %q", agent, line)
		}
	}
}

func TestGrokRenamedSkillAfterLockChange(t *testing.T) {
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "1")
	root, loader, service := sharedSkillFixture(t, []string{"claude-code", "grok"}, false, firstSource)
	pkg := loader.packages[firstSource]
	const header = "---\nname: deployment-guide\ndescription: Deployment guide\n---\n"
	source := filepath.Join(pkg.root, "skills/skill0/SKILL.md")
	writeFixture(t, source, []byte(header+"Old revision.\n"), 0644)
	app := &Application{service: service}
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	const old = ".claude/skills/acr__example__first__skill0/SKILL.md"
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"grok"}
	pkg.manifest.Artifacts.Skills[0].ID = "renamed"
	writeFixture(t, source, []byte(header+"Current revision.\n"), 0644)

	// A second checkout realizes the new lock while the first retains its old files.
	other := t.TempDir()
	if err := dependency.WriteState(other, state); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Run(isolatedSkillContext(t), other, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	pulled, err := dependency.LoadState(other)
	if err != nil {
		t.Fatal(err)
	}
	if err := dependency.WriteState(root, pulled); err != nil {
		t.Fatal(err)
	}
	// The current output can already be present (for example after realization
	// by an older CLI). The old descriptor alone must make check fail.
	if err := os.CopyFS(filepath.Join(root, ".grok"), os.DirFS(filepath.Join(other, ".grok"))); err != nil {
		t.Fatal(err)
	}
	before := hashProjectTree(t, root)
	for _, command := range []string{"check", "realize"} {
		_, stderr, status := runCLI(t, app, command, "--project", root)
		if status != cli.ExitOperational || !strings.Contains(stderr, old) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
			t.Fatalf("%s with a pulled lock: exit %d, %s", command, status, stderr)
		}
	}

	// With ownership still in the lock, ordinary realization retires the complete old skill.
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	requireExists(t, root, false, old, filepath.Join(filepath.Dir(old), "run.sh"))
	requireExists(t, root, true, ".grok/skills/acr__example__first__renamed/SKILL.md")
	if _, stderr, status := runCLI(t, app, "check", "--project", root); status != 0 {
		t.Fatalf("after retirement: exit %d, %s", status, stderr)
	}
	writeFixture(t, filepath.Join(root, "user-guide.md"), []byte("---\nname: Deployment_Guide\ndescription: User guide\n---\nUser revision.\n"), 0644)
	for _, tree := range []string{".agents/skills", ".cursor/skills", ".grok/skills"} {
		filename := filepath.Join(tree, "group", "user-copy", "SKILL.md")
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, filename)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../../../user-guide.md", filepath.Join(root, filename)); err != nil {
			t.Fatal(err)
		}
		if _, stderr, status := runCLI(t, app, "check", "--project", root); status != cli.ExitOperational || !strings.Contains(stderr, "Extra discovered skills") || !strings.Contains(stderr, filename) {
			t.Fatalf("duplicate in %s: exit %d, %s", tree, status, stderr)
		}
		if err := os.Remove(filepath.Join(root, filename)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGrokReadsNameBesideUnquotedDescription(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"grok"}, false)
	const file = ".grok/skills/notes/SKILL.md"
	for _, name := range []string{"unrelated", "guide"} {
		writeFixture(t, filepath.Join(root, file), []byte("---\nname: "+name+"\ndescription: .NET checks: review changes\nargument-hint: [filename] [format] # optional\nauthor: &author Alice\nmetadata:\n  author: *author\n  name: guide\n---\n"), 0644)
		_, stderr, code := runCLI(t, app, "realize", "--project", root)
		if name == "unrelated" && code != cli.ExitSuccess || name == "guide" && (code == cli.ExitSuccess || !strings.Contains(stderr, file)) {
			t.Fatalf("discovered name %q: %d %s", name, code, stderr)
		}
	}
}

func TestGrokFindsOtherSkillFileSpellings(t *testing.T) {
	const document = "---\nname: guide\n---\nOld revision.\n"
	for _, test := range []struct{ name, file, content string }{
		{"lowercase filename", "skill.md", document},
		{"space after opening marker", "SKILL.md", strings.Replace(document, "---\n", "--- \n", 1)},
		{"space before header", "SKILL.md", " \n" + document},
		{"space after both markers", "SKILL.md", strings.ReplaceAll(document, "---\n", "---\t\n")},
		{"nonbreaking space after both markers", "SKILL.md", strings.ReplaceAll(document, "---\n", "---\u00a0\n")},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := grokSkillFixture(t, []string{"grok"}, false)
			filename := filepath.Join(root, ".grok/skills/legacy", test.file)
			writeFixture(t, filename, []byte(test.content), 0644)
			if _, err := os.Stat(filepath.Join(filepath.Dir(filename), "SKILL.md")); err != nil {
				t.Skip("this disk distinguishes skill.md from SKILL.md")
			}
			before := hashProjectTree(t, root)
			_, stderr, status := runCLI(t, app, "check", "--project", root)
			if status == cli.ExitSuccess || !strings.Contains(stderr, "Extra discovered skills would remain: .grok/skills/legacy/SKILL.md") || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
				t.Fatalf("duplicate skill was missed: exit %d, %s", status, stderr)
			}
		})
	}
}

func TestGrokRefusesLowercaseNestedDuplicate(t *testing.T) {
	root, loader, service := sharedSkillFixture(t, []string{"grok"}, false, firstSource)
	skill := filepath.Join(loader.packages[firstSource].root, "skills/skill0")
	document := []byte("---\nname: guide\n---\n")
	writeFixture(t, filepath.Join(skill, "SKILL.md"), document, 0644)
	writeFixture(t, filepath.Join(skill, "templates/skill.md"), document, 0644)
	before := hashProjectTree(t, root)
	_, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply)
	if err == nil || !strings.Contains(err.Error(), "templates/skill.md") || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("nested duplicate was accepted: %v", err)
	}
}

func TestGrokNumericNameSurvivesDescriptionQuoting(t *testing.T) {
	root, loader, service := sharedSkillFixture(t, []string{"grok"}, false, firstSource)
	skill := filepath.Join(loader.packages[firstSource].root, "skills/skill0")
	writeFixture(t, filepath.Join(skill, "SKILL.md"), []byte("---\nname: \"123\"\n---\n"), 0644)
	before := hashProjectTree(t, root)
	for _, description := range []string{"Use when: reviewing", `"Use when: reviewing"`} {
		writeFixture(t, filepath.Join(skill, "assets/guide/SKILL.md"), []byte("---\nname: 123\ndescription: "+description+"\n---\n"), 0644)
		_, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply)
		if err == nil || !strings.Contains(err.Error(), `as "123"`) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
			t.Fatalf("expected numeric skill collision for %s: %v", description, err)
		}
	}
}

func TestGrokReportsMalformedDiscoveredDescriptor(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"grok"}, false)
	const filename = ".grok/skills/legacy/SKILL.md"
	writeFixture(t, filepath.Join(root, filename), []byte("---\nname: [guide\n---\nOld revision.\n"), 0644)
	before := hashProjectTree(t, root)
	for _, command := range []string{"check", "realize"} {
		_, stderr, status := runCLI(t, app, command, "--project", root)
		if status != cli.ExitConflict || !strings.Contains(stderr, filename) || !strings.Contains(stderr, "correct the YAML frontmatter") || strings.Count(stderr, "retry") != 1 || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
			t.Fatalf("%s accepted an unverifiable name or changed files: exit %d, %s", command, status, stderr)
		}
	}
}

func TestGrokLinkedSkillDirectory(t *testing.T) {
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	root, app := grokSkillFixture(t, []string{"grok"}, false)
	realizeProject(t, app, root)
	writeFixture(t, filepath.Join(root, "archive/old/SKILL.md"), []byte("---\nname: guide\n---\nOld revision.\n"), 0644)
	tree := filepath.Join(root, ".claude/skills")
	if err := os.MkdirAll(tree, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../archive", filepath.Join(tree, "linked")); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"check", "realize"} {
		_, stderr, status := runCLI(t, app, command, "--project", root)
		if status != cli.ExitOperational || !strings.Contains(stderr, ".claude/skills/linked/old/SKILL.md") {
			t.Fatalf("%s linked duplicate: exit %d: %s", command, status, stderr)
		}
	}
}

func TestGrokCollidingDeclaredSkillNames(t *testing.T) {
	root, loader, service := sharedSkillFixture(t, []string{"grok"}, false, firstSource, secondSource)
	for i, source := range []string{firstSource, secondSource} {
		writeFixture(t, filepath.Join(loader.packages[source].root, "skills", []string{"skill0", "skill1"}[i], "SKILL.md"), []byte("---\nname: deployment-guide\n---\n"), 0644)
	}
	for _, command := range []string{"realize", "check"} {
		_, stderr, status := runCLI(t, &Application{service: service}, command, "--project", root)
		if status == 0 || !strings.Contains(stderr, "deployment-guide") || !strings.Contains(stderr, "first__skill0") || !strings.Contains(stderr, "second__skill1") {
			t.Fatalf("%s declared collision: exit %d: %s", command, status, stderr)
		}
	}
}

func TestRefusalCommandsCarryProject(t *testing.T) {
	for _, tc := range []struct {
		command string
		agents  []string
	}{
		{"verify", nil}, {"check", []string{"grok"}},
	} {
		t.Run(tc.command, func(t *testing.T) {
			root, app := grokSkillFixture(t, []string{"grok"}, false)
			writeFixture(t, filepath.Join(root, ".grok/skills/old/SKILL.md"), []byte("---\nname: guide\n---\n"), 0644)
			args := []string{tc.command, "--project", root}
			for _, agent := range tc.agents {
				args = append(args, "--agent", agent)
			}
			_, stderr, status := runCLI(t, app, args...)
			body := strings.TrimPrefix(stderr, "acr "+tc.command+": ")
			suggestions := regexp.MustCompile(`\bacr [a-z-]+`).FindAllStringIndex(body, -1)
			if status == 0 || len(suggestions) == 0 {
				t.Fatalf("expected refusal and retry: %d %s", status, stderr)
			}
			for i, suggestion := range suggestions {
				end := len(body)
				if i+1 < len(suggestions) {
					end = suggestions[i+1][0]
				}
				command, _, _ := strings.Cut(body[suggestion[0]:end], "\n")
				if !strings.Contains(command, "--project '"+root+"'") || len(tc.agents) > 0 && !strings.Contains(command, "--agent grok") {
					t.Fatalf("retry lost target: %s", command)
				}
			}
		})
	}
}

func TestGrokRetiresEquivalentDeclaredSkill(t *testing.T) {
	root, loader, service := sharedSkillFixture(t, []string{"grok"}, false, firstSource, secondSource)
	for _, tc := range []struct{ source, dir, name string }{
		{firstSource, "skill0", "deploy"}, {secondSource, "skill1", "old-deploy"},
	} {
		dir := filepath.Join(loader.packages[tc.source].root, "skills", tc.dir)
		writeFixture(t, filepath.Join(dir, "SKILL.md"), []byte("---\nname: "+tc.name+"\n---\n"), 0644)
		writeFixture(t, filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\necho deploy\n"), 0755)
		writeFixture(t, filepath.Join(dir, "references/notes.md"), []byte("Deployment notes.\n"), 0644)
	}
	second := loader.packages[secondSource]
	second.manifest.Artifacts.Rules = []manifest.RuleArtifact{{ID: "guide", Path: "rules/guide.md", Activation: manifest.RuleActivation{Mode: "always"}}}
	loader.packages[secondSource] = second
	writeFixture(t, filepath.Join(second.root, "rules/guide.md"), []byte("Read [the guide](skills/skill1/SKILL.md).\n"), 0644)
	app := &Application{service: service}
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	const old = ".grok/skills/acr__example__second__skill1"
	const kept = ".grok/skills/acr__example__first__skill0"
	requireExists(t, root, true, old+"/SKILL.md")
	writeFixture(t, filepath.Join(second.root, "skills/skill1/SKILL.md"), []byte("---\nname: deploy\n---\n"), 0644)
	if _, stderr, code := runCLI(t, app, "check", "--project", root); code != cli.ExitChanges || !strings.Contains(stderr, old) {
		t.Fatalf("check missed retirement: %d %s", code, stderr)
	}
	if _, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	requireExists(t, root, false, old+"/SKILL.md", old+"/run.sh")
	requireExists(t, root, true, kept+"/SKILL.md", kept+"/run.sh")
	if countIn(t, root, []string{"AGENTS.md"}, kept+"/SKILL.md") != 1 {
		t.Fatal("the second package's rule lost its skill reference")
	}
	if _, stderr, code := runCLI(t, app, "check", "--project", root); code != 0 {
		t.Fatalf("check after retirement: %d %s", code, stderr)
	}
}

func TestGrokLinkedEmptySkillDestination(t *testing.T) {
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	const descriptor = "acr__example__all-agents__guide/SKILL.md"
	for _, tc := range []struct {
		name, target, alias string
		exists              bool
	}{
		{"empty directory", "../../.grok/skills", "linked/" + descriptor, true},
		{"planned directory", "../../.grok/skills", "linked/" + descriptor, false},
		{"planned descriptor", "../../.grok/skills/" + descriptor, "SKILL.md", false},
		{"unrelated missing directory", "../../.grok/skills/unused", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, app := grokSkillFixture(t, []string{"grok"}, false)
			if tc.exists {
				if err := os.MkdirAll(filepath.Join(root, ".grok/skills"), 0755); err != nil {
					t.Fatal(err)
				}
			}
			dir := filepath.Join(root, ".claude/skills")
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			link := "linked"
			if tc.alias == "SKILL.md" {
				link = "SKILL.md"
			}
			if err := os.Symlink(tc.target, filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
			before := readFile(t, filepath.Join(root, dependency.LockFilename))
			_, stderr, status := runCLI(t, app, "realize", "--project", root)
			if tc.alias == "" {
				if status != 0 {
					t.Fatalf("unrelated broken link: exit %d: %s", status, stderr)
				}
				if _, stderr, code := runCLI(t, app, "check", "--project", root); code != 0 {
					t.Fatalf("checking the new checkout: exit %d: %s", code, stderr)
				}
				return
			}
			if status != cli.ExitOperational || !strings.Contains(stderr, ".claude/skills/"+tc.alias) {
				t.Fatalf("linked destination: exit %d: %s", status, stderr)
			}
			requireExists(t, root, false, ".grok/skills/"+descriptor)
			if !bytes.Equal(before, readFile(t, filepath.Join(root, dependency.LockFilename))) {
				t.Fatal("wrote the lock before refusing the linked destination")
			}
		})
	}
}

func TestGrokPlannedCaseAliasUsesDestinationVolume(t *testing.T) {
	t.Setenv("GROK_CLAUDE_SKILLS_ENABLED", "1")
	root, app := grokSkillFixture(t, []string{"grok"}, false)
	dir := filepath.Join(root, ".claude/skills")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../.grok/Skills", filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(root, ".CLAUDE"))
	switch {
	case err == nil:
		_, stderr, code := runCLI(t, app, "realize", "--project", root)
		if code != cli.ExitOperational || !strings.Contains(stderr, ".claude/skills/linked/acr__example__all-agents__guide/SKILL.md") {
			t.Fatalf("case alias on this volume: exit %d: %s", code, stderr)
		}
	case os.IsNotExist(err):
		realizeProject(t, app, root)
		if _, stderr, code := runCLI(t, app, "check", "--project", root); code != 0 {
			t.Fatalf("distinct names on this volume: exit %d: %s", code, stderr)
		}
	default:
		t.Fatal(err)
	}
}

func TestGrokPlannedRootWithLinkedParent(t *testing.T) {
	t.Setenv("GROK_CURSOR_SKILLS_ENABLED", "1")
	root, app := grokSkillFixture(t, []string{"grok"}, false)
	if err := os.Mkdir(filepath.Join(root, ".grok"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".grok", filepath.Join(root, ".cursor")); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCLI(t, app, "realize", "--project", root)
	if code != cli.ExitOperational || !strings.Contains(stderr, ".cursor/skills/acr__example__all-agents__guide/SKILL.md") {
		t.Fatalf("linked parent: exit %d: %s", code, stderr)
	}
	requireExists(t, root, false, ".grok/skills")
}

func TestGrokPlannedLinkBudgetIncludesCompletedLookups(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "alias")
	if err := os.Symlink("future", link); err != nil {
		t.Fatal(err)
	}
	created := map[string]bool{filepath.Join(dir, "future"): true}
	remaining := 1
	if _, err := plannedSkillLink(link, created, &remaining); err != nil {
		t.Fatal(err)
	}
	if _, err := plannedSkillLink(link, created, &remaining); err == nil || !strings.Contains(err.Error(), "shorten the link chain") {
		t.Fatalf("exhausted expansion budget: %v", err)
	}
}

func TestGrokWalkBoundsOnlyRepeatedDirectories(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	walk := grokSkillWalk{root: root, visited: map[string]bool{}, revisitsLeft: 1}
	visit := func(_, _ string) error { return nil }
	for _, name := range []string{"first", "second", "third"} {
		if err := root.Mkdir(name, 0755); err != nil {
			t.Fatal(err)
		}
		if err := walk.directory(name, name, map[string]bool{}, visit); err != nil {
			t.Fatal(err)
		}
	}
	if err := walk.directory("alias", "first", map[string]bool{}, visit); err != nil {
		t.Fatal(err)
	}
	if err := walk.directory("other-alias", "first", map[string]bool{}, visit); err == nil || !strings.Contains(err.Error(), "other-alias") {
		t.Fatalf("expected a refusal naming the repeated directory: %v", err)
	}
}

func TestScopedRealizationSuppliesFreshRuleHost(t *testing.T) {
	for _, tc := range []struct {
		selected   string
		configured []string
		host       string
	}{
		{"claude-code", []string{"claude-code", "codex", "cursor"}, "AGENTS.md"},
		{"claude-code", []string{"claude-code", "codex", "cursor"}, "AGENTS.override.md"},
		{"cursor", []string{"claude-code"}, "AGENTS.md"},
	} {
		t.Run(tc.selected+"/"+tc.host, func(t *testing.T) {
			root, _, app := uninstallFixture(t, tc.configured, firstSource)
			if tc.host == "AGENTS.override.md" {
				writeFixture(t, filepath.Join(root, ".claude/CLAUDE.md"), []byte("Notes\n"), 0644)
				writeFixture(t, filepath.Join(root, "AGENTS.md"), []byte("@AGENTS.override.md\n"), 0644)
				writeFixture(t, filepath.Join(root, tc.host), []byte("Override notes\n"), 0644)
			}
			for _, mode := range []realize.Mode{realize.ModeApply, realize.ModeCheck} {
				if _, err := app.service.Run(isolatedSkillContext(t), root, []string{tc.selected}, mode); err != nil {
					t.Fatal(err)
				}
			}
			if got := string(readProjectFile(t, root, tc.host)); !strings.Contains(got, "# Guidance from "+firstSource) {
				t.Fatalf("missing package guidance: %s", got)
			}
			if tc.selected == "cursor" {
				requireExists(t, root, false, "CLAUDE.md")
			} else if got := string(readProjectFile(t, root, "CLAUDE.md")); !strings.Contains(got, "@AGENTS.md") {
				t.Fatalf("missing Claude import: %s", got)
			}
		})
	}
}

func TestGrokSkillOnlyLeavesLinkedInstructionsAlone(t *testing.T) {
	root, _, service := sharedSkillFixture(t, []string{"grok"}, false, firstSource)
	writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("User instructions.\n"), 0644)
	if err := os.Symlink("CLAUDE.md", filepath.Join(root, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []realize.Mode{realize.ModeApply, realize.ModeCheck} {
		if _, err := service.Run(isolatedSkillContext(t), root, nil, mode); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSharedRuleReadersRefuseLinkedRoot(t *testing.T) {
	for _, agents := range [][]string{{"claude-code", "cursor"}, {"cursor"}, {"antigravity"}} {
		t.Run(strings.Join(agents, "-"), func(t *testing.T) {
			root, _, app := uninstallFixture(t, agents, firstSource)
			writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("Personal notes.\n"), 0644)
			if err := os.Symlink("CLAUDE.md", filepath.Join(root, "AGENTS.md")); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, root)
			_, err := app.service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply)
			var refusal *adapter.NonRegularFileError
			if !errors.As(err, &refusal) || refusal.Path != "AGENTS.md" || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
				t.Fatalf("expected unsupported root alias refusal before writing: %v", err)
			}
		})
	}
}

func TestClaudeImportUsesRetainedRuleOwner(t *testing.T) {
	root, loader, app := uninstallFixture(t, []string{"antigravity"}, firstSource)
	realizeProject(t, app, root)
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = append(state.Project.Agents, "claude-code", "codex", "cursor")
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	original := readProjectFile(t, root, "AGENTS.md")
	if _, err := app.service.Run(isolatedSkillContext(t), root, []string{"claude-code"}, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(original, readProjectFile(t, root, "AGENTS.md")) {
		t.Fatal("Claude rewrote the retained Antigravity rules")
	}
	state, err = dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	lock := &state.Lock.Dependencies[0]
	lock.Tag, lock.PackageVersion, lock.ReleaseID = "v2.0.0", "2.0.0", 2
	lock.Commit, lock.ContentHash = strings.Repeat("b", 40), "sha256:"+strings.Repeat("1", 64)
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(loader.packages[firstSource].root, "rules/guidance.md"), []byte("# New guidance\n"), 0644)
	before := hashProjectTree(t, root)
	_, err = app.service.Run(isolatedSkillContext(t), root, []string{"claude-code"}, realize.ModeApply)
	if err == nil || !strings.Contains(err.Error(), "--agent antigravity") || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
		t.Fatalf("expected a refusal naming the retained owner: %v", err)
	}
}

func TestNativeRuleDeliveryAcrossLayouts(t *testing.T) {
	const agents, override = "AGENTS.md", "AGENTS.override.md"
	const claude, nested = "CLAUDE.md", ".claude/CLAUDE.md"
	var pairs [][]string
	for i, first := range sixAgents {
		pairs = append(pairs, []string{first})
		for _, second := range sixAgents[i+1:] {
			pairs = append(pairs, []string{first, second})
		}
	}
	all := append(slices.Clone(pairs), sixAgents)
	claudeCursor := []string{"claude-code", "cursor"}
	type layout struct {
		name         string
		files, links map[string]string
		selections   [][]string
	}
	layouts := []layout{
		{"empty", nil, nil, all},
		{"root Claude imports AGENTS.md", map[string]string{claude: "@AGENTS.md\n", agents: "Notes\n"}, nil, all},
		{"root Claude links to AGENTS.md", map[string]string{agents: "Notes\n"}, map[string]string{claude: agents}, all},
		{"override imports root", map[string]string{override: "@AGENTS.md\n", agents: "Notes\n"}, nil, pairs},
		{"root imports guide", map[string]string{agents: "@guide.md\n", "guide.md": "Notes\n"}, nil, pairs},
		{"Claude roots import same guide", map[string]string{claude: "@guide.md\n", nested: "@../guide.md\n", "guide.md": "Notes\n"}, nil, pairs},
		{"nested Claude imports root", map[string]string{claude: "Notes\n", nested: "@../AGENTS.md\n", agents: "Notes\n"}, nil, all},
		{"Claude imports override", map[string]string{claude: "@AGENTS.override.md\n", override: "Notes\n"}, nil, pairs},
		{"nested notes and root imports override", map[string]string{nested: "Notes\n", agents: "@AGENTS.override.md\n", override: "Override\n"}, nil, append(slices.Clone(pairs), []string{"claude-code", "codex", "cursor"})},
		{"nested notes and lowercase agents", map[string]string{nested: "Notes\n", "agents.md": "Agent notes\n"}, nil, all},
		{"linked Claude directory", map[string]string{"notes/CLAUDE.md": "Notes\n"}, map[string]string{".claude": "notes"}, pairs},
		{"root links to nested notes", map[string]string{nested: "Notes\n"}, map[string]string{claude: nested}, pairs},
		{"nested Claude imports guide", map[string]string{nested: "@../guide.md\n", "guide.md": "Personal notes\n"}, nil, [][]string{claudeCursor}},
		{"commented nested import", map[string]string{agents: "Notes\n", claude: "Notes\n", nested: "<!--\n@../AGENTS.md\n-->\n"}, nil, [][]string{{"claude-code", "codex"}}},
		{"inline override import", map[string]string{agents: "Notes\n", override: "@AGENTS.md\n", claude: "@AGENTS.md\nSee @AGENTS.override.md\n"}, nil, [][]string{{"claude-code", "codex"}}},
		{"Cursor ignores missing Markdown import", map[string]string{agents: "@missing.md\n"}, nil, [][]string{{"cursor"}}},
		{"project source with independent notes", map[string]string{"AGENTS.source.md": committedProjectText, nested: "Notes\n"}, nil, [][]string{sixAgents}},
		{"empty override hides project source", map[string]string{"AGENTS.source.md": committedProjectText, override: ""}, nil, [][]string{sixAgents}},
		{"project source with nested import", map[string]string{"AGENTS.source.md": committedProjectText, nested: "@../AGENTS.md\n"}, nil, [][]string{sixAgents}},
		{"separate direct hosts", map[string]string{claude: "Notes\n", nested: "@../AGENTS.md\n", override: "@AGENTS.md\n", agents: "Notes\n"}, nil, [][]string{{"antigravity", "claude-code", "codex", "cursor"}}},
		{"two mandatory imports", map[string]string{claude: "@AGENTS.override.md\n", nested: "@../AGENTS.md\n", override: "Notes\n", agents: "Notes\n"}, nil, [][]string{{"antigravity", "claude-code", "codex"}}},
	}
	roots := []string{agents, override, claude, nested}
	for i, file := range roots {
		selections := all
		if file == override {
			selections = pairs
		}
		if file == claude {
			selections = append(slices.Clone(all), []string{"claude-code", "cursor", "grok"})
		}
		layouts = append(layouts, layout{file, map[string]string{file: "Notes\n"}, nil, selections})
		for _, other := range roots[i+1:] {
			selections := pairs
			if file == agents && other != override {
				selections = all
			}
			layouts = append(layouts, layout{file + "+" + other, map[string]string{file: "Notes\n", other: "Notes\n"}, nil, selections})
		}
	}
	for _, tc := range layouts {
		for _, selected := range tc.selections {
			t.Run(strings.Join(selected, "+")+"/"+tc.name, func(t *testing.T) {
				root, pkg, state, value := realizationFixture(t)
				policyPackage(t, pkg, &value)
				value.Artifacts.Skills, value.Artifacts.Hooks = nil, nil
				state.Project.Agents, state.Project.Freshness = selected, "none"
				if err := dependency.WriteState(root, state); err != nil {
					t.Fatal(err)
				}
				for file, content := range tc.files {
					writeFixture(t, filepath.Join(root, file), []byte(content), 0644)
				}
				for name, target := range tc.links {
					if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
						t.Fatal(err)
					}
				}
				if _, exists := tc.files["agents.md"]; exists {
					requireApplicationCaseAlias(t, root, "agents.md", agents)
				}
				if tc.files["AGENTS.source.md"] != "" {
					initRepository(t, root)
				}
				var refusal string
				for _, direct := range []string{"grok", "copilot"} {
					if slices.Contains(selected, direct) && (slices.Contains(selected, "codex") && tc.files[override] != "" ||
						slices.Contains(selected, "claude-code") && (tc.name == "Claude roots import same guide" || tc.name == "Claude imports override")) {
						refusal = "remove " + direct + " from agents.yaml"
					}
				}
				switch tc.name {
				case "empty override hides project source":
					refusal = "remove AGENTS.override.md"
				case "two mandatory imports":
					refusal = "Keep a Claude import of only one rule host"
				}
				service := NewService(fixtureLoader{root: pkg, manifest: value})
				for run := 1; run <= 2; run++ {
					var before map[string]string
					if refusal != "" {
						before = hashProjectTree(t, root)
					}
					result, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply)
					if refusal != "" {
						if err == nil || !strings.Contains(err.Error(), refusal) || !reflect.DeepEqual(before, hashProjectTree(t, root)) {
							t.Fatalf("run %d expected refusal %q before writes, got %v", run, refusal, err)
						}
						continue
					}
					if err != nil {
						t.Fatalf("run %d: %v", run, err)
					}
					if run == 2 && result.Plan.HasChanges() {
						t.Errorf("second realization changed the plan: %v", result.Plan.Operations)
					}
					for _, agent := range selected {
						hosts := loadedRuleFiles(t, root, agent)
						for _, marker := range []string{"rule-marker-always", "rule-marker-scoped"} {
							if count := countIn(t, root, hosts, marker); count != 1 {
								t.Errorf("run %d: %s sees %d copies of %s in %v", run, agent, count, marker, hosts)
							}
						}
					}
					if _, lowercase := tc.files["agents.md"]; lowercase {
						entries, err := os.ReadDir(root)
						if err != nil {
							t.Fatal(err)
						}
						if !slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == "agents.md" }) {
							t.Fatal("realization changed the spelling of agents.md")
						}
					}
					for name, target := range tc.links {
						if got, err := os.Readlink(filepath.Join(root, name)); err != nil || got != target {
							t.Fatalf("%s link = %q, %v", name, got, err)
						}
					}
					if tc.files["AGENTS.source.md"] != "" || tc.name == claude+"+"+nested && slices.Equal(selected, []string{"claude-code"}) {
						if string(readProjectFile(t, root, nested)) != tc.files[nested] {
							t.Error("nested Claude notes changed")
						}
					}
					if slices.Equal(selected, []string{"codex"}) && tc.files[override] != "" && countIn(t, root, []string{agents}, "rule-marker-") != 0 {
						t.Error("Codex wrote to shadowed AGENTS.md")
					}
					if slices.Equal(selected, []string{"cursor"}) || slices.Equal(selected, []string{"codex", "cursor"}) && tc.files[override] != "" || tc.name == "nested Claude imports guide" {
						rule := readProjectFile(t, root, ".cursor/rules/acr__example__all-agents__scoped.mdc")
						if !bytes.HasPrefix(rule, []byte("---\nglobs: [\"skills/**\"]\nalwaysApply: false\n---\n")) {
							t.Errorf("scoped Cursor rule = %q", rule)
						}
					}
				}
			})
		}
	}
}

var ruleFixtureComment = regexp.MustCompile(`(?s)<!--.*?-->`)

// Native readers open their conventional files, coalescing aliases. Only Claude
// follows the Markdown imports in these fixtures, relative to the resolved file.
func loadedRuleFiles(t *testing.T, root, agent string) []string {
	t.Helper()
	paths := []string{"AGENTS.md"}
	switch agent {
	case "claude-code":
		paths = []string{"CLAUDE.md", ".claude/CLAUDE.md"}
	case "codex":
		if info, err := os.Stat(filepath.Join(root, "AGENTS.override.md")); err == nil && info.Mode().IsRegular() {
			paths = []string{"AGENTS.override.md"}
		} else if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	case "copilot":
		paths = append(paths, "CLAUDE.md", ".claude/CLAUDE.md", ".github/copilot-instructions.md")
	case "cursor", "grok":
		paths = append(paths, "CLAUDE.md", ".claude/CLAUDE.md", ".cursor/rules")
	}
	var loaded []string
	var visited []os.FileInfo
	for i := 0; i < len(paths); i++ {
		resolved, err := filepath.EvalSymlinks(filepath.Join(root, paths[i]))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		info, err := os.Stat(resolved)
		if err != nil {
			t.Fatal(err)
		}
		if slices.ContainsFunc(visited, func(other os.FileInfo) bool { return os.SameFile(info, other) }) {
			continue
		}
		visited = append(visited, info)
		name, err := filepath.Rel(root, resolved)
		if err != nil {
			t.Fatal(err)
		}
		loaded = append(loaded, name)
		if agent == "claude-code" {
			body := ruleFixtureComment.ReplaceAllString(string(readProjectFile(t, root, name)), "")
			for token := range strings.FieldsSeq(body) {
				if target, ok := strings.CutPrefix(token, "@"); ok {
					paths = append(paths, filepath.Join(filepath.Dir(name), target))
				}
			}
		}
	}
	return loaded
}

func TestSharingOffReportsEachTrackedSharedFile(t *testing.T) {
	for _, tc := range []struct {
		agents []string
		edit   bool
	}{
		{[]string{"claude-code", "codex"}, false},
		{[]string{"codex", "cursor"}, true},
	} {
		t.Run(strings.Join(tc.agents, "+"), func(t *testing.T) {
			fixture, loader, service := sharedSkillFixture(t, tc.agents, true, firstSource)
			root := filepath.Join(t.TempDir(), "owner's project")
			if err := os.Rename(fixture, root); err != nil {
				t.Fatal(err)
			}
			initRepository(t, root)
			const notes = "references/owner's [notes].md"
			writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0", notes), []byte("notes\n"), 0644)
			app := &Application{service: service}
			realizeProject(t, app, root)
			const shared = ".agents/skills/acr__example__first__skill0/"
			files := []string{shared + "SKILL.md", shared + notes}
			gitFixtureCommand(t, root, "--literal-pathspecs", "add", "-f", "--", files[0])
			gitFixtureCommand(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Track skill")
			gitFixtureCommand(t, root, "--literal-pathspecs", "add", "-f", "--", files[1])
			state := loadStateForRecovery(t, root)
			state.Project.SharedSkills = false
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			if tc.edit {
				edited := filepath.Join(root, files[0])
				writeFixture(t, edited, []byte("local notes\n"), 0o644)
				_, stderr, status := runCLI(t, app, "realize", "--project", root)
				if status != cli.ExitConflict || !strings.Contains(stderr, "refusing to remove modified") ||
					strings.Contains(stderr, "git -C") || string(readProjectFile(t, root, files[0])) != "local notes\n" {
					t.Fatalf("edited shared copy: exit %d, %s", status, stderr)
				}
				gitFixtureCommand(t, root, "restore", "--", files[0])
			}
			_, stderr, status := runCLI(t, app, "realize", "--project", root)
			if status != 0 {
				t.Fatal(stderr)
			}
			for i, file := range files {
				requireExists(t, root, true, file, strings.Replace(file, ".agents/", ".codex/", 1))
				original := readProjectFile(t, root, file)
				if tc.edit {
					writeFixture(t, filepath.Join(root, file), []byte("owner edit\n"), 0644)
				}
				before := readProjectFile(t, root, file)
				_, notice, found := strings.Cut(stderr, "tracked_shared_skill_retained: "+file+": ")
				_, commands, _ := strings.Cut(notice, "\n")
				command, advice, _ := strings.Cut(commands, "\n")
				if !found || !strings.HasPrefix(command, "git -C ") || !strings.Contains(advice, "If Git refuses") ||
					!strings.Contains(advice, "outside the skill folders, then run:\n"+cli.ProjectCommand(root, "acr", "realize")) {
					t.Fatalf("missing tracked file remedy for %q in %s", file, stderr)
				}
				runPrinted := func(command string) ([]byte, error) {
					cmd := exec.Command("sh", "-c", command)
					cmd.Dir = t.TempDir()
					return cmd.CombinedOutput()
				}
				out, err := runPrinted(command)
				if i == 1 && tc.edit {
					if err == nil || gitFixtureCommand(t, root, "show", ":"+file) != string(original) {
						t.Fatalf("expected Git to protect staged content: %v, %s, %s", err, out, stderr)
					}
					backup := t.TempDir()
					writeFixture(t, filepath.Join(backup, "staged"), []byte(gitFixtureCommand(t, root, "show", ":"+file)), 0644)
					writeFixture(t, filepath.Join(backup, "working"), before, 0644)
					_, after, found := strings.Cut(advice, "drops the staged version:\n")
					retry, _, _ := strings.Cut(after, "\n")
					if !found || !strings.Contains(retry, "rm --cached -f --") {
						t.Fatalf("missing forced removal after saving both versions: %s", advice)
					}
					if output, err := runPrinted(retry); err != nil {
						t.Fatalf("retry: %v, %s", err, output)
					}
				} else if err != nil {
					t.Fatalf("%s: %v, %s", command, err, out)
				}
				if got := readProjectFile(t, root, file); !bytes.Equal(got, before) || gitFixtureCommand(t, root, "--literal-pathspecs", "ls-files", "--", file) != "" {
					t.Fatalf("expected untracked working copy %q, got %q", before, got)
				}
				if err := os.Rename(filepath.Join(root, file), filepath.Join(t.TempDir(), filepath.Base(file))); err != nil {
					t.Fatal(err)
				}
			}
			result, err := service.Run(isolatedSkillContext(t), root, nil, realize.ModeApply)
			if err != nil || result.Plan.HasChanges() {
				t.Fatalf("realize after removal: %v, changes %t", err, result.Plan.HasChanges())
			}
			for _, notice := range result.Notices {
				if notice.Code != adapter.CodeSkillLayout {
					t.Errorf("unexpected notice after cleanup: %v", notice)
				}
			}
		})
	}
}
