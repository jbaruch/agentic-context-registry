package realizeapp

import (
	"bytes"
	"context"
	"encoding/json"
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
		for _, scenario := range []string{"remove", "edited"} {
			if scenario == "edited" && agent != "cursor" {
				continue
			}
			t.Run(agent+"/"+scenario, func(t *testing.T) {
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
				switch scenario {
				case "remove":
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
				case "edited":
					writeFixture(t, filepath.Join(project, skill), []byte("keep my edits\n"), 0644)
					out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
					if code != cli.ExitSuccess || strings.Count(out+diag, skill) != 1 || string(readProjectFile(t, project, skill)) != "keep my edits\n" {
						t.Fatalf("uninstall: %d %s%s", code, out, diag)
					}
				}
			})
		}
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

func TestMissingLockKeepsEditedSurvivor(t *testing.T) {
	project, _, app := uninstallFixture(t, []string{"cursor"}, firstSource, secondSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	const rule = ".cursor/rules/acr__example__second__guidance.mdc"
	const edited = "my edited rule\n"
	writeFixture(t, filepath.Join(project, rule), []byte(edited), 0644)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if got := string(readProjectFile(t, project, rule)); got != edited || code != cli.ExitSuccess || strings.Count(out+diag, rule) != 1 {
		t.Fatalf("uninstall %d: %s%s; surviving rule = %q", code, out, diag, got)
	}
}

func TestMissingLockPrunesOnlyVerifiedCursorHooks(t *testing.T) {
	for _, change := range []string{"customized", "new release"} {
		t.Run(change, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource, secondSource)
			initRepository(t, project)
			realizeProject(t, app, project)
			const config = ".cursor/hooks.json"
			before := readProjectFile(t, project, config)
			const survivor = "acr__example__second__session"
			if change == "customized" {
				edited := bytes.ReplaceAll(before, []byte(survivor), []byte("my-custom-hook"))
				if bytes.Equal(edited, before) {
					t.Fatal("missing survivor")
				}
				writeFixture(t, filepath.Join(project, config), edited, 0644)
			} else {
				loader.packages[secondSource].manifest.Artifacts.Hooks[0].Event = manifest.HookStop
			}
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
			got := readProjectFile(t, project, config)
			if code != cli.ExitSuccess || !strings.Contains(out+diag, "uninstall_unverified_hook") || !strings.Contains(out+diag, secondSource) || bytes.Contains(got, []byte("acr__example__first__session")) {
				t.Fatalf("uninstall %d: %s%s; surviving hooks = %s", code, out, diag, got)
			}
			if change == "customized" && (bytes.Contains(got, []byte(survivor)) || !bytes.Contains(got, []byte("my-custom-hook"))) {
				t.Fatalf("custom hook changed: %s", got)
			}
			if change == "new release" && (!bytes.Contains(got, []byte(survivor)) || bytes.Contains(got, []byte(`"stop":`))) {
				t.Fatalf("survivor registration moved: %s", got)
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

func TestMissingLockTrackedHookUpdatesSurvivor(t *testing.T) {
	project, loader, app := uninstallFixtureWithHooks(t, []string{"claude-code"}, firstSource, secondSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	const config = ".claude/settings.json"
	gitFixtureCommand(t, project, "add", "-f", "--", config)
	loader.packages[secondSource].manifest.Artifacts.Hooks[0].Args = []string{"--updated"}
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	got := readProjectFile(t, project, config)
	if code != cli.ExitSuccess || !bytes.Contains(got, []byte("--updated")) || bytes.Contains(got, []byte("acr__example__first")) {
		t.Fatalf("%d: %s%s; config = %s", code, out, diag, got)
	}
}

func TestUninstallWithRebuiltPinsKeepsEditAndRemovesHooks(t *testing.T) {
	project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource)
	initRepository(t, project)
	lockedOnly := loadStateForRecovery(t, project)
	realizeProject(t, app, project)
	if err := dependency.WriteState(project, lockedOnly); err != nil {
		t.Fatal(err)
	}
	const script = ".cursor/hooks/acr__example__first__session/session.sh"
	writeFixture(t, filepath.Join(project, script), []byte("owner edit\n"), 0755)
	app.service.rebuildLock = nil
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitSuccess || !strings.Contains(out+diag, script) || string(readProjectFile(t, project, script)) != "owner edit\n" || bytes.Contains(readProjectFile(t, project, ".cursor/hooks.json"), []byte("acr__example__first")) {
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

func TestMissingLockKeepsAntigravityHookArguments(t *testing.T) {
	project, loader, app := uninstallFixtureWithHooks(t, []string{"antigravity"}, firstSource, secondSource)
	initRepository(t, project)
	for source, pkg := range loader.packages {
		pkg.manifest.Artifacts.Rules = nil
		loader.packages[source] = pkg
	}
	state := loadStateForRecovery(t, project)
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	const config = ".agent/hooks.json"
	writeFixture(t, filepath.Join(project, config), []byte(`{"owner-hook":{"Stop":[{"command":"echo owner-hook"}]}}`), 0644)
	realizeProject(t, app, project)
	loader.packages[secondSource].manifest.Artifacts.Hooks[0].Args = []string{"--new-setting"}
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	got := readProjectFile(t, project, config)
	if code != cli.ExitSuccess || !strings.Contains(out+diag, "uninstall_unverified_hook") || bytes.Contains(got, []byte("--new-setting")) || bytes.Contains(got, []byte("acr__example__first")) || !bytes.Contains(got, []byte("acr__example__second")) || !bytes.Contains(got, []byte("owner-hook")) {
		t.Fatalf("%d: %s%s; hooks = %s", code, out, diag, got)
	}
}
