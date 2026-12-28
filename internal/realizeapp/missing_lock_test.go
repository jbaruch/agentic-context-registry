package realizeapp

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestMissingLockUninstall(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex", "cursor", "antigravity", "grok", "copilot"} {
		for _, scenario := range []string{"remove", "edited"} {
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
						if _, err := os.Stat(filepath.Join(project, target.Path)); !os.IsNotExist(err) {
							t.Errorf("%s remains (%v)", target.Path, err)
						}
					}
					if !strings.Contains(stdout, agent) || !strings.Contains(strings.ToLower(stdout), "no package hooks") {
						t.Errorf("uninstall summary: %s", stdout)
					}
					if _, stderr, code := runCLI(t, app, "check", "--project", project); code != cli.ExitSuccess {
						t.Fatalf("check: %s", stderr)
					}
				case "edited":
					writeFixture(t, filepath.Join(project, skill), []byte("keep my edits\n"), 0644)
					before := hashProjectTree(t, project)
					_, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
					if code != cli.ExitConflict || !strings.Contains(stderr, skill) || strings.Contains(stderr, "acr install") || !strings.Contains(stderr, "Back up") {
						t.Errorf("uninstall: %d %s", code, stderr)
					}
					if !reflect.DeepEqual(before, hashProjectTree(t, project)) {
						t.Fatal("refusal wrote project files")
					}
				}
			})
		}
	}
}

func TestUninstallRefusesUnresolvableLock(t *testing.T) {
	for agent := range nativeSurfaces {
		t.Run(agent, func(t *testing.T) {
			project, _, _ := uninstallFixture(t, []string{agent}, firstSource)
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			app := NewApplication(noRemote{})
			for _, args := range [][]string{{"uninstall", firstSource}, {"uninstall", firstSource, "--lock-only"}, {"uninstall", firstSource, "--dry-run"}} {
				_, diag, code := runCLI(t, app, append(args, "--project", project)...)
				if code != cli.ExitOperational || !strings.Contains(diag, "Nothing was written") || !strings.Contains(diag, "acr "+strings.Join(args, " ")+" --project") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
					t.Fatalf("%v: %d %s", args, code, diag)
				}
			}
		})
	}
}

func TestMissingLockCursorSharedHooks(t *testing.T) {
	for _, scenario := range []string{"edited shared settings", "indexed shared settings", "no shared ownership hash", "registration alone"} {
		t.Run(scenario, func(t *testing.T) {
			project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource)
			initRepository(t, project)
			config := filepath.Join(project, ".cursor/hooks.json")
			userHook := map[string]any{"command": "echo user"}
			writeHooks := func(register map[string]any) {
				data, err := json.Marshal(register)
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, config, data, 0644)
			}
			if scenario == "indexed shared settings" || scenario == "no shared ownership hash" {
				writeHooks(map[string]any{"version": 1, "hooks": map[string]any{"stop": []any{userHook}}})
			}
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			realizeProject(t, app, project)
			if scenario == "indexed shared settings" {
				gitFixtureCommand(t, project, "add", "-f", "--", dependency.LockFilename)
			}
			if scenario == "edited shared settings" {
				var doc map[string]any
				if err := json.Unmarshal(readProjectFile(t, project, ".cursor/hooks.json"), &doc); err != nil {
					t.Fatal(err)
				}
				doc["hooks"].(map[string]any)["stop"] = []any{userHook}
				writeHooks(doc)
			}
			if scenario == "registration alone" {
				configData := readProjectFile(t, project, ".cursor/hooks.json")
				_, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
				if code != cli.ExitSuccess {
					t.Fatal(stderr)
				}
				writeFixture(t, config, configData, 0644)
				_, stderr, code = runCLI(t, app, "check", "--project", project)
				if code != cli.ExitChanges || !strings.Contains(stderr, ".cursor/hooks.json") {
					t.Fatalf("check %d: %s", code, stderr)
				}
				return
			}
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			_, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project, "--dry-run")
			if !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatal("preview wrote files")
			}
			if scenario == "no shared ownership hash" {
				_, stderr, code = runCLI(t, app, "uninstall", firstSource, "--project", project)
				if code != cli.ExitConflict || !strings.Contains(stderr, ".cursor/hooks.json") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
					t.Fatalf("refusal %d: %s", code, stderr)
				}
				return
			}
			if code != cli.ExitSuccess {
				t.Fatalf("preview %d: %s", code, stderr)
			}
			stdout, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
			for _, want := range []string{"Recreated .agents/registry.lock", "updated agents.yaml", "kept other hooks in .cursor/hooks.json"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("missing %q in %s", want, stdout)
				}
			}
			if code != cli.ExitSuccess {
				t.Fatalf("uninstall %d: %s", code, stderr)
			}
			got := readProjectFile(t, project, ".cursor/hooks.json")
			if !bytes.Contains(got, []byte("echo user")) || bytes.Contains(got, []byte("acr__example__first")) {
				t.Fatalf("surviving hooks: %s", got)
			}
		})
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
	for agent, surface := range nativeSurfaces {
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
			writeFixture(t, filepath.Join(project, surface.config), []byte(userHooks[agent]), 0644)
			realizeProject(t, app, project)
			gitFixtureCommand(t, project, "add", "-f", "--", dependency.LockFilename)
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			out, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
			if code != cli.ExitSuccess {
				t.Fatalf("uninstall %d: %s", code, stderr)
			}
			for _, want := range []string{"Recreated " + dependency.LockFilename, "updated agents.yaml", "kept other hooks in " + surface.config} {
				if !strings.Contains(out, want) {
					t.Errorf("missing %q in %s", want, out)
				}
			}
			after := readProjectFile(t, project, surface.config)
			if bytes.Contains(after, []byte("acr__example__first")) || !bytes.Contains(after, []byte("acr__example__second")) || !bytes.Contains(after, []byte("echo user-hook")) {
				t.Fatalf("wrong hooks survived: %s", after)
			}
			if got := loadStateForRecovery(t, project); len(got.Project.Dependencies) != 1 || got.Project.Dependencies[0].Source != secondSource || len(got.Lock.Dependencies) != 1 || got.Lock.Dependencies[0].Source != secondSource {
				t.Fatalf("unexpected survivor state: %#v", got)
			}
		})
	}
}

func TestCheckDistinguishesCursorRulesFromOtherFiles(t *testing.T) {
	project, _, app := uninstallFixture(t, []string{"cursor"})
	realizeProject(t, app, project)
	for _, name := range []string{"acr__notes.mdc", "acr__example__first__rule.txt"} {
		writeFixture(t, filepath.Join(project, ".cursor/rules", name), []byte("project notes\n"), 0644)
	}
	if _, err := app.service.Run(t.Context(), project, nil, realize.ModeCheck); err != nil {
		t.Fatal(err)
	}
	const rule = ".cursor/rules/acr__example__first__rule.mdc"
	writeFixture(t, filepath.Join(project, rule), []byte("leftover rule\n"), 0644)
	result, err := app.service.Run(t.Context(), project, nil, realize.ModeCheck)
	var drift *realize.ChangesError
	if !errors.As(err, &drift) || !result.Plan.HasChanges() || !slices.ContainsFunc(result.Plan.Operations, func(op realize.Operation) bool { return op.Path == rule }) {
		t.Fatalf("check plan: %+v (%v)", result.Plan, err)
	}
}

func TestMissingLockRecoversNewerRealizationThanIndex(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"cursor"}, firstSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	gitFixtureCommand(t, project, "add", "-f", "--", dependency.LockFilename)

	writeFixture(t, filepath.Join(loader.packages[firstSource].root, "rules/guidance.md"), []byte("# Updated guidance\n"), 0644)
	realizeProject(t, app, project)
	const rule = ".cursor/rules/acr__example__first__guidance.mdc"
	if !bytes.Contains(readProjectFile(t, project, rule), []byte("Updated guidance")) {
		t.Fatal("new rule was not realized")
	}
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitSuccess {
		t.Fatalf("uninstall: %d %s", code, stderr)
	}
	_, err := os.Stat(filepath.Join(project, rule))
	if !os.IsNotExist(err) {
		t.Fatalf("newer rule remains: %v", err)
	}
}

func TestMissingLockPreservesUndeclaredRegistryPluginRule(t *testing.T) {
	project, _, app := uninstallFixture(t, []string{"cursor"}, freshness.Source, secondSource)
	realizeProject(t, app, project)
	const rule = ".cursor/rules/acr__jbaruch__agentic-context-registry__guidance.mdc"
	before := readProjectFile(t, project, rule)
	_, stderr, code := runCLI(t, app, "uninstall", freshness.Source, "--project", project, "--lock-only")
	if code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	_, stderr, code = runCLI(t, app, "uninstall", secondSource, "--project", project)
	if code != cli.ExitSuccess || !bytes.Equal(before, readProjectFile(t, project, rule)) {
		t.Fatalf("unrelated uninstall: %d %s", code, stderr)
	}
}

func TestMissingLockRegistryPluginKeepsSurvivingHookRuntime(t *testing.T) {
	project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, freshness.Source, secondSource)
	realizeProject(t, app, project)
	const translator = ".cursor/hooks/" + adapter.HookTranslatorBasename
	before := readProjectFile(t, project, translator)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCLI(t, app, "uninstall", freshness.Source, "--project", project)
	if code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
	var hooks struct{ Version int }
	config := readProjectFile(t, project, ".cursor/hooks.json")
	if err := json.Unmarshal(config, &hooks); err != nil {
		t.Fatal(err)
	}
	if hooks.Version != 1 || !bytes.Contains(config, []byte("acr__example__second__session")) || !bytes.Equal(before, readProjectFile(t, project, translator)) {
		t.Fatalf("incomplete surviving hook: %s", config)
	}
}

func TestStrandedSkill(t *testing.T) {
	for agent, root := range map[string]string{"claude-code": ".claude", "codex": ".codex", "cursor": ".cursor", "antigravity": ".agents", "grok": ".grok", "copilot": ".github"} {
		t.Run(agent, func(t *testing.T) {
			project, _, app := uninstallFixture(t, []string{agent})
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			state.Project.SharedSkills = agent == "antigravity"
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			skill := root + "/skills/acr__example__first__demo/SKILL.md"
			data := []byte("# Local copy of a retired skill\n")
			writeFixture(t, filepath.Join(project, skill), data, 0644)
			for _, cmd := range []string{"realize", "check"} {
				out, diag, code := runCLI(t, app, cmd, "--project", project)
				if code != cli.ExitSuccess || !strings.Contains(out+diag, skill) || !strings.Contains(strings.ToLower(out+diag), "kept") {
					t.Errorf("%s exit %d: %s %s", cmd, code, out, diag)
				}
				if !bytes.Equal(data, readProjectFile(t, project, skill)) {
					t.Fatal("changed unverified skill")
				}
			}
		})
	}
}

func TestMissingLockEditedSurvivor(t *testing.T) {
	for agent := range nativeSurfaces {
		t.Run(agent, func(t *testing.T) {
			project, loader, app := uninstallFixture(t, []string{agent}, firstSource, secondSource)
			initRepository(t, project)
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			state.Project.SharedSkills = agent == "antigravity"
			for source, pkg := range loader.packages {
				if agent == "antigravity" {
					pkg.manifest.Artifacts.Rules = nil
				}
				pkg.manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "demo", Path: "skills/demo"}}
				writeFixture(t, filepath.Join(pkg.root, "skills/demo/SKILL.md"), []byte("---\nname: demo\ndescription: Demo skill\n---\n# Demo\n"), 0644)
				loader.packages[source] = pkg
			}
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			realizeProject(t, app, project)
			gitFixtureCommand(t, project, "add", "-f", "--", dependency.LockFilename)
			skill := nativeSkillDirs([]string{agent}, state.Project.SharedSkills)[0] + "/acr__example__second__demo/SKILL.md"
			writeFixture(t, filepath.Join(project, skill), []byte("my edited skill\n"), 0644)
			if agent == "cursor" {
				writeFixture(t, filepath.Join(project, ".cursor/rules/acr__example__second__guidance.mdc"), []byte("my edited rule\n"), 0644)
			}
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			_, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
			if code != cli.ExitConflict || !strings.Contains(diag, skill) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatalf("uninstall exit %d: %s", code, diag)
			}
		})
	}
}

func TestMissingLockFormerSelection(t *testing.T) {
	for agent, surface := range nativeSurfaces {
		t.Run(agent, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource)
			initRepository(t, project)
			pkg := loader.packages[firstSource]
			pkg.manifest.Artifacts.Rules = nil
			loader.packages[firstSource] = pkg
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			realizeProject(t, app, project)
			state = loadStateForRecovery(t, project)
			state.Project.Agents = []string{"codex"}
			if agent == "codex" {
				state.Project.Agents = nil
			}
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{dependency.LockFilename, appliedPath} {
				if err := os.Remove(filepath.Join(project, name)); err != nil {
					t.Fatal(err)
				}
			}
			before := hashProjectTree(t, project)
			for _, args := range [][]string{{"check"}, {"uninstall", firstSource}} {
				_, diag, code := runCLI(t, app, append(args, "--project", project)...)
				want := cli.ExitChanges
				if args[0] == "uninstall" {
					want = cli.ExitConflict
				}
				if code != want || !strings.Contains(diag, surface.config) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
					t.Errorf("%v exit %d: %s", args, code, diag)
				}
			}
		})
	}
}

func TestMissingLockDeferredTrackedHooks(t *testing.T) {
	for agent, surface := range nativeSurfaces {
		t.Run(agent, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource)
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			pkg := loader.packages[firstSource]
			pkg.manifest.Artifacts.Rules = nil
			loader.packages[firstSource] = pkg
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			initRepository(t, project)
			realizeProject(t, app, project)
			gitFixtureCommand(t, project, "add", "-f", "--", surface.root, dependency.LockFilename)
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			_, diag, code := runCLI(t, app, "uninstall", firstSource, "--lock-only", "--project", project)
			if code != cli.ExitConflict || !strings.Contains(diag, "acr uninstall "+firstSource) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatalf("unsafe deferred uninstall %d: %s", code, diag)
			}
			if _, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project); code != cli.ExitSuccess {
				t.Fatal(diag)
			}
			if bytes.Contains(readProjectFile(t, project, surface.config), []byte("acr__example__first__session")) {
				t.Fatal("tracked package hook still registered")
			}
			requireExists(t, project, false, surface.root+"/hooks/acr__example__first__session/session.sh")
		})
	}
}

func TestHookLifecycleAfterLockLoss(t *testing.T) {
	for agent, surface := range nativeSurfaces {
		for _, scenario := range []string{"move", "drop", "reinstall", "stranded registration"} {
			t.Run(agent+"/"+scenario, func(t *testing.T) {
				project, pkg := t.TempDir(), t.TempDir()
				t.Setenv("ACR_STATE_HOME", t.TempDir())
				initRepository(t, project)
				app := NewApplication(noRemote{})
				run := func(args ...string) string {
					t.Helper()
					out, diag, code := runCLI(t, app, append(args, "--project", project)...)
					if code != cli.ExitSuccess {
						t.Fatalf("%v: %d %s", args, code, diag)
					}
					return out
				}
				writePlugin := func(event, leaf string) {
					t.Helper()
					manifest := "schemaVersion: 1\nname: example/first\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/first\nartifacts:\n  skills:\n    - id: demo\n      path: skills/demo\n"
					if event != "" {
						manifest += "  hooks:\n    - id: session\n      event: " + event + "\n      path: hooks/" + leaf + "\n"
						writeFixture(t, filepath.Join(pkg, "hooks", leaf), []byte("#!/bin/sh\nexit 0\n"), 0755)
					}
					writeFixture(t, filepath.Join(pkg, "agent-plugin.yaml"), []byte(manifest), 0644)
				}
				loseLock := func() {
					t.Helper()
					if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
						t.Fatal(err)
					}
				}
				writeFixture(t, filepath.Join(pkg, "skills/demo/SKILL.md"), []byte("---\nname: demo\ndescription: Demo skill\n---\n# Demo\n"), 0644)
				writeFixture(t, filepath.Join(pkg, "skills/demo/helper.py"), []byte("value = 1\n"), 0644)
				writePlugin("session-start", "session.sh")
				state := loadStateForRecovery(t, project)
				state.Project.SchemaVersion = dependency.CurrentSchemaVersion
				state.Project.Agents = []string{agent}
				state.Project.SharedSkills = agent == "antigravity"
				state.Project.Freshness = "none"
				if err := dependency.WriteState(project, state); err != nil {
					t.Fatal(err)
				}
				run("install", "file:"+pkg)
				execDir := surface.root + "/hooks/acr__example__first__session/"
				readProjectFile(t, project, execDir+"session.sh")
				loseLock()
				switch scenario {
				case "move", "stranded registration":
					oldConfig := readProjectFile(t, project, surface.config)
					writePlugin("stop", "finish.sh")
					run("install", "--lock-only")
					run("realize")
					requireExists(t, project, false, execDir+"session.sh")
					requireExists(t, project, true, execDir+"finish.sh")
					config := readProjectFile(t, project, surface.config)
					if bytes.Contains(config, []byte("/session.sh")) || !bytes.Contains(config, []byte("/finish.sh")) {
						t.Fatalf("stale hook command in %s", surface.config)
					}
					run("check")
					if scenario == "stranded registration" {
						restoreOldHandler(t, project, agent, surface.config, oldConfig, config)
						// Let the compiler record the new shared file before checking it.
						run("realize")
						_, diag, code := runCLI(t, app, "check", "--project", project)
						if code != cli.ExitChanges || !strings.Contains(diag, surface.config) {
							t.Fatalf("check with obsolete and current handlers: %d %s", code, diag)
						}
						return
					}
					loseLock()
					run("install", "--lock-only")
					run("uninstall", firstSource)
					requireExists(t, project, false, surface.config, execDir+"finish.sh")
				case "drop":
					writePlugin("", "")
					run("install", "--lock-only")
					run("realize")
					requireExists(t, project, false, surface.config, execDir+"session.sh", surface.root+"/hooks/"+adapter.HookTranslatorBasename)
					run("check")
				case "reinstall":
					skill := nativeSkillDirs([]string{agent}, state.Project.SharedSkills)[0] + "/acr__example__first__demo"
					cache := skill + "/helper.pyc"
					writeFixture(t, filepath.Join(project, cache), []byte("unrecorded bytecode"), 0644)
					run("uninstall", firstSource)
					requireExists(t, project, false, skill+"/helper.py", surface.config, execDir+"session.sh")
					run("install", "file:"+pkg)
					run("check")
					if got := string(readProjectFile(t, project, cache)); got != "unrecorded bytecode" {
						t.Fatalf("reinstall changed cache: %q", got)
					}
				}
			})
		}
	}
}

// Restore the old native entry alongside the current entry for the same hook ID.
func restoreOldHandler(t *testing.T, project, agent, config string, old, current []byte) {
	t.Helper()
	if agent == "codex" {
		writeFixture(t, filepath.Join(project, config), bytes.Join([][]byte{current, old}, []byte("\n")), 0644)
		return
	}
	var prior, next map[string]json.RawMessage
	if err := json.Unmarshal(old, &prior); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(current, &next); err != nil {
		t.Fatal(err)
	}
	if agent == "antigravity" {
		next["restored-hook"] = prior["acr__example__first__session"]
	} else {
		var events map[string]json.RawMessage
		if err := json.Unmarshal(next["hooks"], &events); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(prior["hooks"], &events); err != nil {
			t.Fatal(err)
		}
		merged, err := json.Marshal(events)
		if err != nil {
			t.Fatal(err)
		}
		next["hooks"] = merged
	}
	content, err := json.Marshal(next)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(project, config), content, 0644)
}

func TestDeferredHookRemovalPreservesUserConfig(t *testing.T) {
	for _, agent := range []string{"cursor", "copilot"} {
		t.Run(agent, func(t *testing.T) {
			project, _, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource)
			initRepository(t, project)
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			realizeProject(t, app, project)
			config := nativeSurfaces[agent].config
			gitFixtureCommand(t, project, "add", "-f", "--", config)
			// A prior lock-only uninstall left the native files and their ledger.
			state, _, err := dependency.PruneDependency(loadStateForRecovery(t, project), firstSource)
			if err != nil {
				t.Fatal(err)
			}
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			initial := readProjectFile(t, project, config)
			start := bytes.IndexByte(initial, '[')
			end := bytes.LastIndexByte(initial, ']')
			if start < 0 || end < start {
				t.Fatalf("missing hook array: %s", initial)
			}
			user := `{ "command" : "echo user" }`
			if agent == "copilot" {
				user = `{ "type": "command", "bash" : "echo user" }`
			}
			prefix := strings.Replace(string(initial[:start+1]), "{", "{\n  \"setting\" : true, ", 1)
			writeFixture(t, filepath.Join(project, config), []byte(prefix+user+","+string(initial[start+1:])), 0644)
			realizeProject(t, app, project)
			if got, want := string(readProjectFile(t, project, config)), prefix+user+string(initial[end:]); got != want {
				t.Fatalf("user config changed:\ngot  %s\nwant %s", got, want)
			}
		})
	}
}

func TestMissingLockPackageBytecode(t *testing.T) {
	for agent := range nativeSurfaces {
		t.Run(agent, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource, secondSource)
			initRepository(t, project)
			for source, pkg := range loader.packages {
				if agent == "antigravity" {
					pkg.manifest.Artifacts.Rules = nil
				}
				pkg.manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "demo", Path: "skills/demo"}}
				writeFixture(t, filepath.Join(pkg.root, "skills/demo/SKILL.md"), []byte("---\nname: demo\ndescription: Demo skill\n---\n# Demo\n"), 0644)
				writeFixture(t, filepath.Join(pkg.root, "skills/demo/helper.py"), []byte("value = 42\n"), 0644)
				loader.packages[source] = pkg
			}
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			state.Project.SharedSkills = agent == "antigravity"
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			realizeProject(t, app, project)
			var caches []string
			for _, target := range projectLedger(t, project).Targets {
				if !strings.HasSuffix(target.Path, "/helper.py") {
					continue
				}
				for _, leaf := range []string{"__pycache__/helper.cpython-311.pyc", "helper.pyc", "__pycache__/unrelated.pyc"} {
					cache := filepath.Join(project, filepath.Dir(target.Path), leaf)
					writeFixture(t, cache, []byte("runtime bytecode"), 0644)
					caches = append(caches, cache)
				}
			}
			if len(caches) != 6 {
				t.Fatalf("skill caches: %v", caches)
			}
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			if _, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project); code != cli.ExitSuccess {
				t.Fatalf("uninstall %d: %s", code, diag)
			}
			for _, cache := range caches {
				data, err := os.ReadFile(cache)
				if err != nil || string(data) != "runtime bytecode" {
					t.Errorf("unrecorded cache changed: %s (%v)", cache, err)
				}
			}
		})
	}
}

func TestCheckReportsStrandedSkillAndHook(t *testing.T) {
	for agent, surface := range nativeSurfaces {
		t.Run(agent, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource)
			initRepository(t, project)
			if agent == "antigravity" {
				pkg := loader.packages[firstSource]
				pkg.manifest.Artifacts.Rules = nil
				loader.packages[firstSource] = pkg
			}
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			state.Project.SharedSkills = agent == "antigravity"
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			realizeProject(t, app, project)
			hooks := readProjectFile(t, project, surface.config)
			if _, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project); code != 0 {
				t.Fatal(diag)
			}
			writeFixture(t, filepath.Join(project, surface.config), hooks, 0644)
			dir := nativeSkillDirs([]string{agent}, state.Project.SharedSkills)[0]
			skill := dir + "/acr__example__first__demo/SKILL.md"
			writeFixture(t, filepath.Join(project, skill), []byte("# Local copy\n"), 0644)
			for _, args := range [][]string{{"check"}, {"check", "--json"}} {
				_, diag, code := runCLI(t, app, append(args, "--project", project)...)
				if code != cli.ExitChanges || !strings.Contains(diag, surface.config) || !strings.Contains(diag, skill) {
					t.Errorf("%v exit %d: %s", args, code, diag)
				}
			}
		})
	}
}
