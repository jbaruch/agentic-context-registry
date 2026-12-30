package realizeapp

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// Restore the actual installed ledger, then exercise the arguments from the
// diagnostic. A fresh install could resolve a different version or selection.
func retryUninstallWithRestoredLock(t *testing.T, project string, app *Application, flags ...string) string {
	t.Helper()
	lock := readProjectFile(t, project, dependency.LockFilename)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	before := hashProjectTree(t, project)
	args := append([]string{"uninstall", firstSource, "--project", project}, flags...)
	_, diag, code := runCLI(t, app, args...)
	lines := strings.Split(strings.TrimSpace(diag), "\n")
	if code != cli.ExitConflict || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
		t.Fatalf("%v: exit %d, expected refusal without changes: %s", args, code, diag)
	}
	if len(lines) != 2 || !strings.Contains(lines[0], "Nothing was written") || !strings.Contains(lines[0], "Restore the reviewed "+dependency.LockFilename) {
		t.Fatalf("missing restoration instructions: %q", diag)
	}
	// Capture the pasted command's actual argv, including its quoted project.
	cmd := exec.Command("sh", "-c", `acr() { printf '%s\0' "$@"; }`+"\n"+lines[1])
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("parse the printed command %q: %v", lines[1], err)
	}
	retry := strings.Split(strings.TrimSuffix(string(output), "\x00"), "\x00")
	if !reflect.DeepEqual(retry, []string{"uninstall", "--project", project, "--", firstSource}) {
		t.Fatalf("recovery command arguments: %q", retry)
	}
	writeFixture(t, filepath.Join(project, dependency.LockFilename), lock, 0644)
	stdout, diag, code := runCLI(t, app, retry...)
	if code != cli.ExitSuccess {
		t.Fatalf("retry after restoring the installed lock: %d %s", code, diag)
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
	retryUninstallWithRestoredLock(t, project, app)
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
	retryUninstallWithRestoredLock(t, project, app, "--lock-only")
	if got := string(readProjectFile(t, project, "CLAUDE.md")); got != userText {
		t.Fatalf("Claude instructions after retry: %q", got)
	}
	requireExists(t, project, false, rule)
}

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
			stdout := retryUninstallWithRestoredLock(t, project, app, "--dry-run")
			for _, target := range ledger.Targets {
				requireExists(t, project, false, target.Path)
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
			retryUninstallWithRestoredLock(t, project, app)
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
	_, diag, code := runCLI(t, app, "uninstall", "--project", project, "--", firstSource)
	if code != cli.ExitSuccess || loader.calls != calls || len(loadStateForRecovery(t, project).Project.Dependencies) != 0 {
		t.Fatalf("exit %d, diagnostic %q, materializations %d", code, diag, loader.calls-calls)
	}
}
