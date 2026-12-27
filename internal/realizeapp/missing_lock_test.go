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
	project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource, secondSource)
	realizeProject(t, app, project)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitSuccess {
		t.Fatalf("uninstall %d: %s", code, stderr)
	}
	after := readProjectFile(t, project, ".cursor/hooks.json")
	if bytes.Contains(after, []byte("acr__example__first")) || !bytes.Contains(after, []byte("acr__example__second")) {
		t.Fatalf("wrong hooks survived: %s", after)
	}
	if got := loadStateForRecovery(t, project); len(got.Project.Dependencies) != 1 || got.Project.Dependencies[0].Source != secondSource || len(got.Lock.Dependencies) != 0 {
		t.Fatalf("unexpected survivor state: %#v", got)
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
	project, _, app := uninstallFixture(t, []string{"cursor"}, firstSource, secondSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	gitFixtureCommand(t, project, "add", "-f", "--", dependency.LockFilename)
	const rule = ".cursor/rules/acr__example__second__guidance.mdc"
	writeFixture(t, filepath.Join(project, rule), []byte("my edited rule\n"), 0644)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	before := hashProjectTree(t, project)
	_, diag, code := runCLI(t, app, "uninstall", firstSource, "--project", project)
	if code != cli.ExitConflict || !strings.Contains(diag, rule) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
		t.Fatalf("uninstall exit %d: %s", code, diag)
	}
}

func TestMissingLockFormerCursorSelection(t *testing.T) {
	for _, agents := range [][]string{nil, {"codex"}} {
		t.Run("selected-"+strings.Join(agents, "-"), func(t *testing.T) {
			project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource)
			realizeProject(t, app, project)
			state := loadStateForRecovery(t, project)
			state.Project.Agents = agents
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
				if code != want || !strings.Contains(diag, ".cursor/hooks.json") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
					t.Errorf("%v exit %d: %s", args, code, diag)
				}
			}
		})
	}
}

func TestMissingLockDeferredTrackedHooks(t *testing.T) {
	project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource)
	state := loadStateForRecovery(t, project)
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	initRepository(t, project)
	realizeProject(t, app, project)
	gitFixtureCommand(t, project, "add", "-f", "--", ".cursor", dependency.LockFilename)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	out, diag, code := runCLI(t, app, "uninstall", firstSource, "--lock-only", "--project", project)
	if code != cli.ExitSuccess || !strings.Contains(out, "acr realize") {
		t.Fatalf("uninstall %d: %s %s", code, out, diag)
	}
	if !bytes.Contains(readProjectFile(t, project, ".cursor/hooks.json"), []byte("acr__example__first__session")) {
		t.Fatal("lock-only changed registration")
	}
	realizeProject(t, app, project)
	if bytes.Contains(readProjectFile(t, project, ".cursor/hooks.json"), []byte("acr__example__first__session")) {
		t.Fatal("tracked package hook still registered")
	}
}
