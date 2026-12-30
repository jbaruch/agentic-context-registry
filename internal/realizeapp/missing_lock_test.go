package realizeapp

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// Restore the actual installed ledger, then exercise the arguments from the
// diagnostic. A fresh install could resolve a different version or selection.
func retryUninstallWithRestoredLock(t *testing.T, project string, app *Application, wantExit int, flags ...string) string {
	t.Helper()
	lock := readProjectFile(t, project, dependency.LockFilename)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	before := hashProjectTree(t, project)
	args := append([]string{"uninstall", firstSource, "--project", project}, flags...)
	_, diag, code := runCLI(t, app, args...)
	if code != cli.ExitConflict || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
		t.Fatalf("%v: exit %d, expected refusal without changes: %s", args, code, diag)
	}
	install := "acr install --project '" + project + "'"
	if !strings.Contains(diag, install+"\nacr uninstall ") || !strings.Contains(diag, "Restore the reviewed") || !strings.Contains(diag, "offline") {
		t.Fatalf("missing recovery guidance: %s", diag)
	}
	if slices.Contains(flags, "--lock-only") {
		_, data, exit := runCLI(t, app, "uninstall", "--json", "--project", project, firstSource)
		var response struct{ Result struct{ Remaining []string } }
		if exit != cli.ExitConflict || json.Unmarshal([]byte(data), &response) != nil || !slices.Contains(response.Result.Remaining, "CLAUDE.md") || !strings.Contains(diag, "CLAUDE.md") {
			t.Fatalf("missing deselected instruction block: %s, %s", diag, data)
		}
	}
	line := strings.Split(strings.Split(diag, install+"\n")[1], "\n")[0]
	cmd := exec.Command("sh", "-c", `acr() { printf '%s\0' "$@"; }`+"\n"+line)
	output, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	retry := strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
	expected := append([]string{"uninstall"}, flags...)
	expected = append(expected, "--project", project, "--", firstSource)
	if !reflect.DeepEqual(retry, expected) {
		t.Fatalf("retry = %q, want %q", retry, expected)
	}
	writeFixture(t, filepath.Join(project, dependency.LockFilename), lock, 0644)
	before = hashProjectTree(t, project)
	stdout, diag, code := runCLI(t, app, retry...)
	if code != wantExit {
		t.Fatalf("retry: %d %s%s", code, stdout, diag)
	}
	if slices.Contains(flags, "--dry-run") {
		if !reflect.DeepEqual(before, hashProjectTree(t, project)) {
			t.Fatal("preview changed project")
		}
		stdout, diag, code = runCLI(t, app, "uninstall", "--project", project, firstSource)
	} else if slices.Contains(flags, "--lock-only") {
		if !strings.Contains(stdout, "acr realize --project '"+project+"'") {
			t.Fatalf("follow-up: %s", stdout)
		}
		_, diag, code = runCLI(t, app, "realize", "--project", project)
	}
	if code != wantExit {
		t.Fatal(diag)
	}
	return stdout
}

func TestMissingLockWithDroppedRuleAndNoReceipt(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"cursor"}, firstSource)
	initRepository(t, project)
	pkg := loader.packages[firstSource]
	extra := pkg.manifest.Artifacts.Rules[0]
	extra.ID, extra.Path = "retired", "rules/retired.md"
	pkg.manifest.Artifacts.Rules = append(pkg.manifest.Artifacts.Rules, extra)
	writeFixture(t, filepath.Join(pkg.root, extra.Path), []byte("Old rule.\n"), 0644)
	loader.packages[firstSource] = pkg
	realizeProject(t, app, project)
	const retired = ".cursor/rules/acr__example__first__retired.mdc"
	requireExists(t, project, true, retired)
	pkg.manifest.Artifacts.Rules = pkg.manifest.Artifacts.Rules[:1]
	loader.packages[firstSource] = pkg
	if err := os.Remove(filepath.Join(project, appliedPath)); err != nil {
		t.Fatal(err)
	}
	retryUninstallWithRestoredLock(t, project, app, cli.ExitSuccess, "--dry-run")
	if len(loadStateForRecovery(t, project).Project.Dependencies) != 0 {
		t.Fatal("retry retained the declaration")
	}
	requireExists(t, project, false, retired, ".cursor/rules/acr__example__first__guidance.mdc")
}

func TestMissingLockWithDeselectedSharedHost(t *testing.T) {
	project, _, app := uninstallFixture(t, []string{"cursor", "claude-code"}, firstSource)
	initRepository(t, project)
	state := loadStateForRecovery(t, project)
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	const userText = "My instructions.\n"
	writeFixture(t, filepath.Join(project, "CLAUDE.md"), []byte(userText), 0644)
	realizeProject(t, app, project)
	if !bytes.Contains(readProjectFile(t, project, "CLAUDE.md"), []byte(firstSource)) {
		t.Fatal("missing installed Claude block")
	}
	paths := ledgerPaths(readApplied(t, project))
	const rule = ".cursor/rules/acr__example__first__guidance.mdc"
	_, cursorRecorded := paths[rule]
	if _, claudeRecorded := paths["CLAUDE.md"]; !cursorRecorded || claudeRecorded {
		t.Fatalf("receipt should cover the Cursor rule only: %v", paths)
	}
	state = loadStateForRecovery(t, project)
	state.Project.Agents = []string{"cursor"}
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	retryUninstallWithRestoredLock(t, project, app, cli.ExitSuccess, "--lock-only")
	if got := string(readProjectFile(t, project, "CLAUDE.md")); got != userText {
		t.Fatalf("Claude instructions after retry: %q", got)
	}
	requireExists(t, project, false, rule)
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
			dir := strings.Split(config, "/")[0] + "/hooks/acr__example__first__session"
			writeFixture(t, filepath.Join(project, dir, "my-note.txt"), []byte("keep"), 0644)
			out := retryUninstallWithRestoredLock(t, project, app, cli.ExitChanges)
			if !strings.Contains(out, dir) || string(readProjectFile(t, project, dir+"/my-note.txt")) != "keep" {
				t.Fatalf("operator file in retired directory: %s", out)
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
	out, diag, code := runCLI(t, app, "uninstall", "--project", project, "--", firstSource)
	if code != cli.ExitSuccess || loader.calls != 0 || string(readProjectFile(t, project, config)) != settings {
		t.Fatalf("%d: %s%s; materializations=%d", code, out, diag, loader.calls)
	}
}

func TestMissingLockPreservesPendingCleanup(t *testing.T) {
	project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	committed := sha256.Sum256(readProjectFile(t, project, dependency.LockFilename))
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(project, ".agents/.acr-transactions/vendor-cleanup-tx-cleanup/manifest.json"), []byte(fmt.Sprintf(`{"schemaVersion":4,"id":"tx-cleanup","entries":[{"path":".agents/registry.lock","afterExists":true,"afterHash":"sha256:%x","afterMode":420},{"path":".agents/vendor/example/pkg","operation":"vendor-cleanup","beforeExists":true,"beforeHash":"sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}]}`, committed)), 0600)
	before := hashProjectTree(t, project)
	_, diag, code := runCLI(t, app, "uninstall", "--project", project, "--", firstSource)
	if code == cli.ExitSuccess || !strings.Contains(diag, "Nothing was written") || !strings.Contains(diag, "\nacr realize --project '"+project+"'") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
		t.Fatalf("pending cleanup: %d %s", code, diag)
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
	out, diag, code := runCLI(t, app, "uninstall", "--project", project, "--", firstSource)
	if code != cli.ExitChanges || !strings.Contains(out, ".cursor/rules/acr__example__first__guidance.mdc") || loader.calls != calls || len(loadStateForRecovery(t, project).Project.Dependencies) != 0 {
		t.Fatalf("exit %d, diagnostic %q, materializations %d", code, diag, loader.calls-calls)
	}
}

func TestUninstallReportsUnrecordedHooks(t *testing.T) {
	for agent, config := range map[string]string{"claude-code": ".claude/settings.json", "codex": ".codex/config.toml", "cursor": ".cursor/hooks.json", "antigravity": ".agent/hooks.json", "grok": ".grok/hooks/acr.json", "copilot": ".github/hooks/acr.json"} {
		t.Run(agent, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource)
			initRepository(t, project)
			pkg := loader.packages[firstSource]
			pkg.manifest.Artifacts.Rules = nil
			pkg.manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "demo", Path: "skills/demo"}}
			writeFixture(t, filepath.Join(pkg.root, "skills/demo/SKILL.md"), []byte("---\nname: demo\ndescription: Demonstrate cleanup\n---\n# Demo\n"), 0644)
			loader.packages[firstSource] = pkg
			pins := loadStateForRecovery(t, project)
			pins.Project.Freshness = "none"
			pins.Project.SharedSkills = agent == "antigravity"
			if err := dependency.WriteState(project, pins); err != nil {
				t.Fatal(err)
			}
			realizeProject(t, app, project)
			skill := ""
			for _, target := range projectLedger(t, project).Targets {
				if strings.HasSuffix(target.Path, "/SKILL.md") {
					skill = strings.TrimSuffix(target.Path, "/SKILL.md")
				}
			}
			if skill == "" {
				t.Fatal("missing realized skill")
			}
			original := readProjectFile(t, project, config)
			hook := strings.Split(config, "/")[0] + "/hooks/acr__example__first__session"
			neighbor := strings.Replace(hook, "first__", "first__other__", 1)
			writeFixture(t, filepath.Join(project, neighbor, "session.sh"), []byte("keep"), 0755)
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			_, diag, code := runCLI(t, app, "uninstall", "--project", project, firstSource)
			if code != cli.ExitConflict || !strings.Contains(diag, config) || !strings.Contains(diag, hook) || !strings.Contains(diag, "still run") || strings.Contains(diag, neighbor) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatalf("missing lock: %d %s", code, diag)
			}
			// Rebuilt pins have no original ledger or record of this agent.
			pins.Project.Agents = nil
			if err := dependency.WriteState(project, pins); err != nil {
				t.Fatal(err)
			}
			out, diag, code := runCLI(t, app, "uninstall", "--json", "--project", project, firstSource)
			var envelope struct{ Result struct{ Remaining []string } }
			want := []string{config, hook, skill}
			slices.Sort(want)
			if code != cli.ExitChanges || json.Unmarshal([]byte(out), &envelope) != nil || !slices.Equal(envelope.Result.Remaining, want) || !bytes.Equal(readProjectFile(t, project, config), original) {
				t.Fatalf("rebuilt lock: %d %s%s", code, out, diag)
			}
			requireExists(t, project, true, hook+"/session.sh", neighbor+"/session.sh", skill+"/SKILL.md")
		})
	}
}

func TestUninstallRegistryKeepsCursorRuntimeForSurvivor(t *testing.T) {
	const registry = "github:jbaruch/agentic-context-registry"
	project, loader, app := uninstallFixtureWithHooks(t, []string{"cursor"}, registry, secondSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	setOtherUnixOS(loader, secondSource)
	out, diag, code := runCLI(t, app, "uninstall", "--project", project, registry)
	if code != 0 {
		t.Fatalf("%d %s%s", code, out, diag)
	}
	requireExists(t, project, true, ".cursor/hooks/acr-hook.py")
	var config struct{ Version int }
	if err := json.Unmarshal(readProjectFile(t, project, ".cursor/hooks.json"), &config); err != nil || config.Version != 1 {
		t.Fatalf("retained hook schema: %+v %v", config, err)
	}
}

func TestMissingLockKeepsJournalDiagnosis(t *testing.T) {
	project, _, app := uninstallFixture(t, nil, firstSource)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"transaction-one", "transaction-two"} {
		if err := os.MkdirAll(filepath.Join(project, ".agents/.acr-transactions", id), 0700); err != nil {
			t.Fatal(err)
		}
	}
	before := hashProjectTree(t, project)
	_, diag, exit := runCLI(t, app, "uninstall", "--project", project, firstSource)
	if exit != cli.ExitOperational || !strings.Contains(diag, "multiple pending journals") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
		t.Fatalf("journal diagnosis: %d %s", exit, diag)
	}
}

func TestMissingLockServicePreviewRetry(t *testing.T) {
	project, _, app := uninstallFixture(t, nil, firstSource)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	_, err := app.service.Uninstall(t.Context(), project, firstSource, true)
	if err == nil || !strings.Contains(err.Error(), "acr uninstall --dry-run --project '"+project+"' -- "+firstSource) {
		t.Fatalf("service retry: %v", err)
	}
}
