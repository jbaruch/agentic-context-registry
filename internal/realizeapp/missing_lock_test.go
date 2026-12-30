package realizeapp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestMissingLockUninstall(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex", "cursor", "antigravity", "grok", "copilot"} {
		t.Run(agent, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource)
			initRepository(t, project)
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			pkg := loader.packages[firstSource]
			if agent == "antigravity" {
				pkg.manifest.Artifacts.Rules = nil
				state.Project.SharedSkills = true
			}
			pkg.manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "demo", Path: "skills/demo"}}
			writeFixture(t, filepath.Join(pkg.root, "skills/demo/SKILL.md"), []byte("---\nname: demo\ndescription: Demonstrate cleanup\n---\n# Demo\n"), 0644)
			loader.packages[firstSource] = pkg
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			realizeProject(t, app, project)
			ledger := projectLedger(t, project)
			var skill string
			for _, target := range ledger.Targets {
				if strings.HasSuffix(target.Path, "/SKILL.md") {
					skill = target.Path
				}
			}
			if skill == "" {
				t.Fatal("missing realized skill")
			}
			if err := os.Remove(filepath.Join(project, appliedPath)); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			stdout, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
			if code != cli.ExitSuccess {
				t.Fatalf("uninstall: %d %s", code, stderr)
			}
			for _, target := range ledger.Targets {
				// These hosts preserve a pre-existing schema version when
				// ownership of the field is unavailable.
				if target.Path == ".cursor/hooks.json" || target.Path == ".github/hooks/acr.json" {
					if bytes.Contains(readProjectFile(t, project, target.Path), []byte("acr__example__first")) {
						t.Errorf("package hook remains in %s", target.Path)
					}
					continue
				}
				if _, err := os.Stat(filepath.Join(project, target.Path)); !os.IsNotExist(err) {
					t.Errorf("%s remains (%v)", target.Path, err)
				}
			}
			if !strings.Contains(stdout, agent) {
				t.Errorf("uninstall summary: %s", stdout)
			}
			if _, stderr, code := runCLI(t, app, "check", "--project", project); code != cli.ExitSuccess {
				t.Fatalf("check: %s", stderr)
			}
		})
	}
}

func TestUninstallRefusesUnresolvableLock(t *testing.T) {
	project, _, _ := uninstallFixture(t, []string{"cursor"}, firstSource)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	before := hashProjectTree(t, project)
	app := NewApplication(noRemote{})
	for _, args := range [][]string{{"uninstall", firstSource}, {"uninstall", firstSource, "--lock-only"}, {"uninstall", firstSource, "--dry-run"}} {
		_, diag, code := runCLI(t, app, append(args, "--project", project)...)
		if code != cli.ExitOperational || !strings.Contains(diag, "Nothing was written") || strings.Count(diag, "\nacr uninstall ") != 1 || !strings.Contains(diag, "-- "+firstSource) || !strings.Contains(diag, strings.Join(args[2:], " ")) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
			t.Fatalf("%v: %d %s", args, code, diag)
		}
	}
}

func TestMissingLockKeepsSurvivingPackage(t *testing.T) {
	userHooks := map[string]string{
		"claude-code": `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo user-hook"}]}]}}`,
		"codex":       "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"echo user-hook\"\n",
		"cursor":      `{"version":1,"hooks":{"stop":[{"command":"echo user-hook"}]}}`,
	}
	for _, tc := range nativeShellGuards {
		userHooks[tc.agent] = tc.userConfig
	}
	for agent, config := range map[string]string{"claude-code": ".claude/settings.json", "codex": ".codex/config.toml", "cursor": ".cursor/hooks.json", "antigravity": ".agent/hooks.json", "grok": ".grok/hooks/acr.json", "copilot": ".github/hooks/acr.json"} {
		t.Run(agent, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource, secondSource)
			initRepository(t, project)
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			for source, pkg := range loader.packages {
				pkg.manifest.Artifacts.Rules = nil
				loader.packages[source] = pkg
			}
			writeFixture(t, filepath.Join(project, config), []byte(userHooks[agent]), 0644)
			realizeProject(t, app, project)
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			_, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
			if code != cli.ExitSuccess {
				t.Fatalf("uninstall %d: %s", code, stderr)
			}
			after := readProjectFile(t, project, config)
			if bytes.Contains(after, []byte("acr__example__first")) || !bytes.Contains(after, []byte("acr__example__second")) || !bytes.Contains(after, []byte("echo user-hook")) {
				t.Fatalf("wrong hooks survived: %s", after)
			}
			if got := loadStateForRecovery(t, project); len(got.Project.Dependencies) != 1 || got.Project.Dependencies[0].Source != secondSource || len(got.Lock.Dependencies) != 1 || got.Lock.Dependencies[0].Source != secondSource {
				t.Fatalf("unexpected survivor state: %#v", got)
			}
		})
	}
}

func TestMissingLockChangedRelease(t *testing.T) {
	for _, change := range []string{"updated", "dropped"} {
		t.Run(change, func(t *testing.T) {
			project, loader, app := uninstallFixture(t, []string{"cursor"}, firstSource)
			initRepository(t, project)
			realizeProject(t, app, project)
			const rule = ".cursor/rules/acr__example__first__guidance.mdc"
			pkg := loader.packages[firstSource]
			if change == "updated" {
				writeFixture(t, filepath.Join(pkg.root, "rules/guidance.md"), []byte("new release\n"), 0644)
			} else {
				pkg.manifest.Artifacts.Rules = nil
				loader.packages[firstSource] = pkg
			}
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
			if change == "updated" {
				if code != cli.ExitSuccess {
					t.Fatalf("%d: %s%s", code, out, diag)
				}
				requireExists(t, project, false, rule)
			} else if code != cli.ExitConflict || !strings.Contains(diag, rule) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatalf("%d: %s%s", code, out, diag)
			}
		})
	}
}

func TestMissingLockEditedDepartingHook(t *testing.T) {
	project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource, secondSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	const config = ".cursor/hooks.json"
	before := readProjectFile(t, project, config)
	var doc struct {
		Version int                         `json:"version"`
		Hooks   map[string][]map[string]any `json:"hooks"`
	}
	if err := json.Unmarshal(before, &doc); err != nil {
		t.Fatal(err)
	}
	for _, entry := range doc.Hooks["sessionStart"] {
		if strings.Contains(entry["command"].(string), "acr__example__first__session/session.sh") {
			entry["command"] = ".cursor/hooks/acr__example__first__session/session.sh --custom"
		}
	}
	edited, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(edited, []byte("session.sh --custom")) {
		t.Fatal("missing departing hook")
	}
	writeFixture(t, filepath.Join(project, config), edited, 0644)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	tree := hashProjectTree(t, project)
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitConflict || !strings.Contains(diag, config) || !reflect.DeepEqual(tree, hashProjectTree(t, project)) {
		t.Fatalf("%d: %s%s", code, out, diag)
	}
}

func TestMissingLockChangedMarkdownBlock(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"claude-code"}, firstSource, secondSource)
	initRepository(t, project)
	writeFixture(t, filepath.Join(project, "CLAUDE.md"), []byte("my instructions\n"), 0644)
	realizeProject(t, app, project)
	writeFixture(t, filepath.Join(loader.packages[firstSource].root, "rules/guidance.md"), []byte("new release\n"), 0644)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	tree := hashProjectTree(t, project)
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitConflict || !strings.Contains(diag, "Restore the reviewed") || !reflect.DeepEqual(tree, hashProjectTree(t, project)) {
		t.Fatalf("%d: %s%s", code, out, diag)
	}
}

func TestMissingLockSharedSkillConflict(t *testing.T) {
	project, loader, service := sharedSkillFixture(t, []string{"codex"}, true, firstSource)
	state := loadStateForRecovery(t, project)
	service.rebuildLock = func(_ context.Context, _ string, s dependency.State) (dependency.State, error) {
		s.Lock = state.Lock
		return s, nil
	}
	app := &Application{service: service, fallback: cli.UnavailableApplication{}}
	initRepository(t, project)
	realizeProject(t, app, project)
	writeFixture(t, filepath.Join(loader.packages[firstSource].root, "skills/skill0/references/notes.md"), []byte("updated notes\n"), 0644)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	tree := hashProjectTree(t, project)
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitConflict || !strings.Contains(diag, ".agents/skills/") || !strings.Contains(diag, "Restore the reviewed") || !reflect.DeepEqual(tree, hashProjectTree(t, project)) {
		t.Fatalf("%d: %s%s", code, out, diag)
	}
}

func TestMissingLockTrackedHookConfig(t *testing.T) {
	project, _, app := uninstallFixtureWithHooks(t, []string{"claude-code"}, firstSource)
	initRepository(t, project)
	state := loadStateForRecovery(t, project)
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	realizeProject(t, app, project)
	const config = ".claude/settings.json"
	gitFixtureCommand(t, project, "add", "-f", "--", config)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitSuccess || bytes.Contains(readProjectFile(t, project, config), []byte("acr__example__first")) {
		t.Fatalf("%d: %s%s", code, out, diag)
	}
}

func TestMissingLockDroppedEntryAtRetainedPath(t *testing.T) {
	project, loader, app := uninstallFixtureWithHooks(t, []string{"claude-code"}, firstSource)
	initRepository(t, project)
	pkg := loader.packages[firstSource]
	hook := pkg.manifest.Artifacts.Hooks[0]
	hook.ID = "other"
	pkg.manifest.Artifacts.Hooks = append(pkg.manifest.Artifacts.Hooks, hook)
	loader.packages[firstSource] = pkg
	realizeProject(t, app, project)
	writeFixture(t, filepath.Join(project, ".claude/hooks/acr__example__first__other/session.sh"), []byte("edited\n"), 0755)
	pkg.manifest.Artifacts.Hooks = pkg.manifest.Artifacts.Hooks[:1]
	loader.packages[firstSource] = pkg
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	tree := hashProjectTree(t, project)
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project, "--json")
	if code != cli.ExitConflict || !strings.Contains(out+diag, ".claude/settings.json") || !strings.Contains(out+diag, "Restore the reviewed") || !reflect.DeepEqual(tree, hashProjectTree(t, project)) {
		t.Fatalf("%d: %s%s", code, out, diag)
	}
}

func TestUninstallFreshTrackedLockOnlyOffline(t *testing.T) {
	project, loader, app := uninstallFixtureWithHooks(t, []string{"claude-code"}, firstSource)
	initRepository(t, project)
	state := loadStateForRecovery(t, project)
	state.Project.EnableTrackedRealization()
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	const config = ".claude/settings.json"
	const settings = `{"env":{"MY_SETTING":"keep"}}`
	writeFixture(t, filepath.Join(project, config), []byte(settings), 0644)
	loader.failures = map[string]error{firstSource: os.ErrNotExist}
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitSuccess || loader.calls != 0 || string(readProjectFile(t, project, config)) != settings {
		t.Fatalf("%d: %s%s; materializations=%d", code, out, diag, loader.calls)
	}
}

func TestLostLockRefusals(t *testing.T) {
	for _, scenario := range []string{"tracked", "incompatible", "offline", "never installed", "lock-only", "pending cleanup"} {
		t.Run(scenario, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource)
			initRepository(t, project)
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			if scenario == "tracked" {
				state.Project.EnableTrackedRealization()
			}
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			if scenario != "never installed" {
				if _, diag, code := runCLI(t, app, "realize", "--project", project); code != 0 {
					t.Fatal(diag)
				}
			}
			committed := sha256.Sum256(readProjectFile(t, project, dependency.LockFilename))
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			args := []string{"uninstall", firstSource, "--project", project}
			command := "acr uninstall"
			switch scenario {
			case "tracked":
				gitFixtureCommand(t, project, "add", "--", ".cursor/hooks.json")
			case "never installed":
				command = "acr install"
			case "incompatible":
				setOtherUnixOS(loader, firstSource)
			case "offline":
				loader.failures = map[string]error{firstSource: os.ErrNotExist}
			case "lock-only":
				args = append(args, "--lock-only")
			case "pending cleanup":
				command = "acr realize"
				writeFixture(t, filepath.Join(project, ".agents/.acr-transactions/vendor-cleanup-tx-cleanup/manifest.json"), []byte(fmt.Sprintf(`{"schemaVersion":4,"id":"tx-cleanup","entries":[{"path":".agents/registry.lock","afterExists":true,"afterHash":"sha256:%x","afterMode":420},{"path":".agents/vendor/example/pkg","operation":"vendor-cleanup","beforeExists":true,"beforeHash":"sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}]}`, committed)), 0600)
			}
			tree := hashProjectTree(t, project)
			_, diag, code := runCLI(t, app, args...)
			lines := strings.Split(strings.TrimSpace(diag), "\n")
			if code == 0 || len(lines) != 2 || !strings.Contains(lines[0], "Nothing was written") || !strings.HasPrefix(lines[1], command+" ") || !strings.Contains(lines[1], project) || strings.Contains(lines[1], "--lock-only") || !reflect.DeepEqual(tree, hashProjectTree(t, project)) {
				t.Fatalf("exit %d, diagnostic %q", code, diag)
			}
		})
	}
}

func TestLostLockDroppedHookWithoutReceipt(t *testing.T) {
	project, loader, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	for _, name := range []string{dependency.LockFilename, appliedPath} {
		if err := os.Remove(filepath.Join(project, name)); err != nil {
			t.Fatal(err)
		}
	}
	pkg := loader.packages[firstSource]
	pkg.manifest.Artifacts.Hooks = nil
	loader.packages[firstSource] = pkg
	before := hashProjectTree(t, project)
	_, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitConflict || !strings.Contains(diag, ".cursor/hooks.json") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
		t.Fatalf("exit %d, diagnostic %q", code, diag)
	}
}

func TestExistingPinsRemoveLastPackageOffline(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"cursor"}, firstSource)
	initRepository(t, project)
	pins := loadStateForRecovery(t, project)
	realizeProject(t, app, project)
	if err := dependency.WriteState(project, pins); err != nil {
		t.Fatal(err)
	}
	loader.failures = map[string]error{firstSource: os.ErrNotExist}
	calls := loader.calls
	_, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitSuccess || loader.calls != calls || len(loadStateForRecovery(t, project).Project.Dependencies) != 0 {
		t.Fatalf("exit %d, diagnostic %q, materializations %d", code, diag, loader.calls-calls)
	}
}
