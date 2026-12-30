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
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/lockpolicy"
)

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
	if code != cli.ExitConflict || !strings.Contains(diag, "Nothing was written") || !strings.Contains(diag, "\nacr install --project '"+project+"'") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
		t.Fatalf("pending cleanup: %d %s", code, diag)
	}
}

func TestMissingLockServicePreviewRetry(t *testing.T) {
	project, _, app := uninstallFixture(t, nil, firstSource)
	if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	_, err := app.service.Uninstall(t.Context(), project, firstSource, true)
	if err == nil || !strings.Contains(err.Error(), "reselect the original agents") || !strings.Contains(err.Error(), "acr uninstall --dry-run --project '"+project+"' -- "+firstSource) {
		t.Fatalf("service retry: %v", err)
	}
}

func recoveryPackage(t *testing.T) string {
	t.Helper()
	pkg := t.TempDir()
	writeFixture(t, filepath.Join(pkg, "agent-plugin.yaml"), []byte(`schemaVersion: 1
name: example/first
version: 1.0.0
source:
  repository: https://github.com/example/first
artifacts:
  rules:
    - id: guidance
      path: rule.md
      activation: {mode: always}
  skills:
    - id: guide
      path: skills/guide
  hooks:
    - id: session
      event: session-start
      path: session.sh
`), 0644)
	writeFixture(t, filepath.Join(pkg, "rule.md"), []byte("# Package guidance\n"), 0644)
	writeFixture(t, filepath.Join(pkg, "skills/guide/SKILL.md"), []byte("---\nname: guide\ndescription: Guide this project.\n---\n# Guide\n"), 0644)
	writeFixture(t, filepath.Join(pkg, "skills/guide/check.sh"), []byte("#!/bin/sh\nexit 0\n"), 0755)
	writeFixture(t, filepath.Join(pkg, "session.sh"), []byte("#!/bin/sh\nexit 0\n"), 0755)
	return pkg
}

var recoveryAgents = []struct{ agent, config, insertAfter, personal string }{
	{"claude-code", ".claude/settings.json", `"hooks":{`, `"Stop":[{"hooks":[{"type":"command","command":"echo user-hook"}]}],`},
	{"codex", ".codex/config.toml", "", "[[hooks.Stop]]\n[[hooks.Stop.hooks]]\ntype = \"command\"\ncommand = \"echo user-hook\"\n"},
	{"cursor", ".cursor/hooks.json", `"hooks":{`, `"stop":[{"command":"echo user-hook"}],`},
	{"antigravity", ".agent/hooks.json", "{", `"user-hook":{"Stop":[{"type":"command","command":"echo user-hook"}]},`},
	{"grok", ".grok/hooks/acr.json", `"hooks":{`, `"Stop":[{"hooks":[{"type":"command","command":"echo user-hook"}]}],`},
	{"copilot", ".github/hooks/acr.json", `"sessionStart":[`, `{"type":"command","bash":"echo user-hook"},`},
}

func TestUninstallRebuildsLostOwnership(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	pkg := recoveryPackage(t)
	for _, tc := range recoveryAgents {
		t.Run(tc.agent, func(t *testing.T) {
			project := t.TempDir()
			initRepository(t, project)
			agents := tc.agent
			if tc.agent == "antigravity" {
				agents += ", codex" // Codex supplies the root AGENTS.md Antigravity reads.
			}
			writeFixture(t, filepath.Join(project, dependency.ProjectFilename), []byte(fmt.Sprintf("schemaVersion: 13\nagents: [%s]\nfreshness: none\n", agents)), 0644)
			note := filepath.Join(strings.Split(tc.config, "/")[0], "hooks", "acr__example__first__notes")
			writeFixture(t, filepath.Join(project, note), []byte("personal"), 0644)
			app := NewApplication(noRemote{})
			run := func(want int, args ...string) string {
				t.Helper()
				out, diag, exit := runCLI(t, app, args...)
				if exit != want {
					t.Fatalf("%v: exit %d, want %d\n%s%s", args, exit, want, out, diag)
				}
				return out + diag
			}
			run(0, "install", pkg, "--project", project)
			agentDir := strings.Split(tc.config, "/")[0]
			rule, skillRoot := "AGENTS.md", agentDir
			switch tc.agent {
			case "claude-code":
				rule = "CLAUDE.md"
			case "antigravity":
				skillRoot = ".agents"
			}
			hook := agentDir + "/hooks/acr__example__first__session/session.sh"
			skill := skillRoot + "/skills/acr__example__first__guide/SKILL.md"
			support := filepath.Join(filepath.Dir(skill), "check.sh")
			requireExists(t, project, true, hook, skill, support)
			if !bytes.Contains(readProjectFile(t, project, rule), []byte("# Package guidance")) ||
				!bytes.Contains(readProjectFile(t, project, tc.config), []byte("acr__example__first__session")) {
				t.Fatal("package rule or hook registration missing after install")
			}
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			// Add personal content to hosts ACR created.
			host := string(readProjectFile(t, project, tc.config))
			withPersonal := strings.Replace(host, tc.insertAfter, tc.insertAfter+tc.personal, 1)
			writeFixture(t, filepath.Join(project, tc.config), []byte(withPersonal), 0644)
			prose := append(readProjectFile(t, project, rule), []byte("Personal note\n")...)
			writeFixture(t, filepath.Join(project, rule), prose, 0644)
			before := hashProjectTree(t, project)
			diag := run(cli.ExitConflict, "uninstall", "--non-interactive", firstSource, "--project", project)
			if !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatal("refusal changed project files")
			}
			if !strings.Contains(diag, "which files and hooks it owns") || !strings.Contains(diag, "registrations in shared files") || strings.Contains(diag, note) {
				t.Fatal(diag)
			}
			for _, command := range []string{"install", "uninstall"} {
				var line string
				for _, l := range strings.Split(diag, "\n") {
					if strings.HasPrefix(l, "acr "+command+" ") {
						line = l
						break
					}
				}
				if line == "" {
					t.Fatalf("missing %s command: %s", command, diag)
				}
				args, err := exec.Command("sh", "-c", `acr() { printf '%s\0' "$@"; }`+"\n"+line).Output()
				if err != nil {
					t.Fatal(err)
				}
				argv := strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00")
				if command == "install" {
					run(0, append(argv, "--lock-only")...)
					uncovered := run(cli.ExitConflict, "uninstall", "--project", project, firstSource)
					if !strings.Contains(uncovered, "acr install --project '"+project+"'") {
						t.Errorf("uncovered file recovery: %s", uncovered)
					}
					originals := make(map[string][]byte)
					for _, missing := range []bool{false, true} {
						if missing {
							// Rebuild with the personal additions so the next receipt records shared hosts.
							for path, original := range originals {
								if err := os.WriteFile(filepath.Join(project, path), original, 0); err != nil {
									t.Fatal(err)
								}
							}
							run(0, argv...)
							if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
								t.Fatal(err)
							}
						}
						for _, path := range []string{hook, skill, rule, tc.config} {
							name := filepath.Join(project, path)
							original := readProjectFile(t, project, path)
							originals[path] = original
							edited := append(bytes.Clone(original), []byte("owner edit\n")...)
							if path == tc.config {
								edited = bytes.ReplaceAll(original, []byte("acr__example__first__session"), []byte("edited-session"))
							} else if path == rule {
								edited = bytes.Replace(original, []byte("# Package guidance"), []byte("# Owner guidance"), 1)
							}
							if err := os.WriteFile(name, edited, 0); err != nil {
								t.Fatal(err)
							}
						}
						editedTree := hashProjectTree(t, project)
						refusal := run(cli.ExitConflict, argv...)
						for path := range originals {
							if !strings.Contains(refusal, path) {
								t.Errorf("missing %s in %s", path, refusal)
							}
						}
						if !reflect.DeepEqual(editedTree, hashProjectTree(t, project)) {
							t.Fatal("refusal changed edited outputs or state")
						}
						if !strings.Contains(refusal, "from Git") || !strings.Contains(refusal, "delete the listed files") {
							t.Fatal(refusal)
						}
					}
					for path := range originals {
						if err := os.Remove(filepath.Join(project, path)); err != nil {
							t.Fatal(err)
						}
					}
					// Restore the shared config with a personal edit outside the registration.
					personal := bytes.ReplaceAll(originals[tc.config], []byte("echo user-hook"), []byte("echo user-hook changed"))
					writeFixture(t, filepath.Join(project, tc.config), personal, 0644)
					writeFixture(t, filepath.Join(project, rule), originals[rule], 0644)
				}
				run(0, argv...)
			}
			requireExists(t, project, false, hook, skill, support)
			if prose := string(readProjectFile(t, project, rule)); strings.TrimSpace(prose) != "Personal note" {
				t.Fatalf("unexpected rule host: %s", prose)
			}
			config := string(readProjectFile(t, project, tc.config))
			if strings.Contains(config, "acr__example__first__session") || strings.Count(config, "echo user-hook changed") != 1 || string(readProjectFile(t, project, note)) != "personal" {
				t.Fatalf("wrong hook or personal file after recovery: %s", config)
			}
			if len(loadStateForRecovery(t, project).Project.Dependencies) != 0 {
				t.Fatal("declaration survived recovery")
			}
		})
	}
}

func TestLockOnlyWithoutRecordedOutputs(t *testing.T) {
	project, _, app := uninstallFixture(t, nil, firstSource)
	out, diag, exit := runCLI(t, app, "uninstall", firstSource, "--project", project, "--lock-only")
	if exit != 0 || strings.Contains(out, "acr realize") || len(loadStateForRecovery(t, project).Project.Dependencies) != 0 {
		t.Fatalf("unexpected follow-up or state: %d %s%s", exit, out, diag)
	}
}

func TestUninstallUnusableLock(t *testing.T) {
	project, _, app := uninstallFixture(t, nil, firstSource)
	for _, lock := range []string{"broken: [", "schemaVersion: 9876\n", "schemaVersion: 2\nrealization: {targets: broken}\n", "", "null\n"} {
		writeFixture(t, filepath.Join(project, dependency.LockFilename), []byte(lock), 0644)
		before := hashProjectTree(t, project)
		_, diag, code := runCLI(t, app, "uninstall", "--dry-run", "--lock-only", "--project", project, firstSource)
		if code != cli.ExitConflict || !strings.Contains(diag, "reselect the original agents") || !strings.Contains(diag, "which files and hooks it owns") || !strings.Contains(diag, "acr install --project '"+project+"'\nacr uninstall --dry-run --lock-only --project '"+project+"' -- "+firstSource) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
			t.Errorf("lock %q: exit %d: %s", lock, code, diag)
		}
	}
}

func TestMalformedLockRecoveryThroughLockPolicy(t *testing.T) {
	project, _, app := uninstallFixture(t, nil, firstSource)
	writeFixture(t, filepath.Join(project, dependency.LockFilename), []byte("broken: ["), 0644)
	_, diag, code := runCLI(t, lockpolicy.NewApplication(app), "uninstall", "--project", project, firstSource)
	commands := "\nacr install --project '" + project + "'\nacr uninstall --project '" + project + "' -- " + firstSource + "\n"
	if code != cli.ExitConflict || !strings.Contains(diag, commands) || strings.Contains(diag, "acr init") {
		t.Fatalf("exit %d: %s", code, diag)
	}
}

func TestRecoveryRefusesUncoveredCursorHook(t *testing.T) {
	for _, scenario := range []string{"changed agents", "dropped hook", "lock-only rebuild"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			pkg := recoveryPackage(t)
			project := t.TempDir()
			initRepository(t, project)
			const declaration = "schemaVersion: 13\nagents: [cursor]\nfreshness: none\n"
			writeFixture(t, filepath.Join(project, dependency.ProjectFilename), []byte(declaration), 0644)
			app := NewApplication(noRemote{})
			if _, diag, exit := runCLI(t, app, "install", pkg, "--project", project); exit != 0 {
				t.Fatal(diag)
			}
			const hook = ".cursor/hooks/acr__example__first__session/session.sh"
			// Check every recorded output even when selection or resolution drops it.
			writeFixture(t, filepath.Join(project, hook), []byte("owner edit\n"), 0755)
			if scenario == "changed agents" {
				declaration := filepath.Join(project, dependency.ProjectFilename)
				data := bytes.Replace(readProjectFile(t, project, dependency.ProjectFilename), []byte("cursor"), []byte("codex"), 1)
				writeFixture(t, declaration, data, 0644)
			} else if scenario == "dropped hook" {
				manifest := readProjectFile(t, pkg, "agent-plugin.yaml")
				manifest, _, _ = bytes.Cut(manifest, []byte("  hooks:"))
				writeFixture(t, filepath.Join(pkg, "agent-plugin.yaml"), bytes.Replace(manifest, []byte("1.0.0"), []byte("2.0.0"), 1), 0644)
			}
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			args := []string{"install", "--project", project}
			if scenario == "lock-only rebuild" {
				args = append(args, "--lock-only")
			}
			for _, command := range [][]string{args, {"install", pkg, "--project", project}, {"update", "--project", project}, {"realize", "--project", project}} {
				_, diag, exit := runCLI(t, app, command...)
				if exit != cli.ExitConflict || !strings.Contains(diag, hook) {
					t.Fatalf("%v: %d %s", command, exit, diag)
				}
				if !reflect.DeepEqual(before, hashProjectTree(t, project)) {
					t.Fatalf("%v changed project or native outputs", command)
				}
			}
			if scenario == "dropped hook" {
				// Move the retired registration and translator aside too.
				for _, path := range []string{hook, ".cursor/hooks.json", ".cursor/hooks/acr-hook.py"} {
					if err := os.Rename(filepath.Join(project, path), filepath.Join(t.TempDir(), filepath.Base(path))); err != nil {
						t.Fatal(err)
					}
				}
				if _, diag, exit := runCLI(t, app, args...); exit != 0 {
					t.Fatal(diag)
				}
			}
		})
	}
}

func TestRealizeMissingLocalLock(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	pkg := recoveryPackage(t)
	for _, tc := range []struct{ agent, skillDir, rule, config string }{
		{"claude-code", ".claude", "CLAUDE.md", ".claude/settings.json"},
		{"codex", ".codex", "AGENTS.md", ".codex/config.toml"},
		{"cursor", ".cursor", "AGENTS.md", ".cursor/hooks.json"},
		{"antigravity", ".agents", "AGENTS.md", ".agent/hooks.json"},
		{"grok", ".grok", "AGENTS.md", ".grok/hooks/acr.json"},
		{"copilot", ".github", "AGENTS.md", ".github/hooks/acr.json"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			project := t.TempDir()
			initRepository(t, project)
			agents := tc.agent
			if tc.agent == "antigravity" {
				agents += ", codex"
			}
			writeFixture(t, filepath.Join(project, dependency.ProjectFilename), []byte(fmt.Sprintf("schemaVersion: 13\nagents: [%s]\nfreshness: none\n", agents)), 0644)
			app := NewApplication(noRemote{})
			if _, diag, code := runCLI(t, app, "install", pkg, "--project", project); code != 0 {
				t.Fatal(diag)
			}
			lock := filepath.Join(project, dependency.LockFilename)
			original := readFile(t, lock)
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			if _, diag, code := runCLI(t, app, "verify", "--project", project); code != cli.ExitChanges || !strings.Contains(diag, "acr realize --project") {
				t.Fatal(diag)
			}
			if _, diag, code := runCLI(t, app, "realize", "--dry-run", "--project", project); code != 0 || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatal(diag)
			}
			if _, diag, code := runCLI(t, app, "realize", "--project", project); code != 0 {
				t.Fatal(diag)
			}
			after := hashProjectTree(t, project)
			delete(after, dependency.LockFilename)
			if !reflect.DeepEqual(before, after) || !bytes.Equal(original, readFile(t, lock)) {
				t.Fatal("recovery changed native files or reconstructed a different lock")
			}
			for _, edit := range []struct{ path, old string }{
				{tc.skillDir + "/skills/acr__example__first__guide/SKILL.md", "# Guide"},
				{tc.rule, "# Package guidance"},
				{strings.Split(tc.config, "/")[0] + "/hooks/acr__example__first__session/session.sh", "exit 0"},
				{tc.config, "acr__example__first__session"},
			} {
				if err := os.Remove(lock); err != nil {
					t.Fatal(err)
				}
				name := filepath.Join(project, edit.path)
				live := readFile(t, name)
				edited := bytes.ReplaceAll(live, []byte(edit.old), []byte("owner-edit"))
				if bytes.Equal(live, edited) {
					t.Fatalf("missing marker in %s", name)
				}
				if err := os.WriteFile(name, edited, 0); err != nil {
					t.Fatal(err)
				}
				before := hashProjectTree(t, project)
				for _, command := range []string{"verify", "realize"} {
					_, diag, code := runCLI(t, app, command, "--project", project)
					if code == 0 || !strings.Contains(diag, dependency.LockFilename+" is missing") || !strings.Contains(diag, cli.ProjectCommand(project, "acr", "install")) || !strings.Contains(diag, edit.path) || strings.Contains(diag, "retry") || strings.Contains(diag, "/issues") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
						t.Errorf("%s %s: exit %d: %s", command, edit.path, code, diag)
					}
				}
				backup := filepath.Join(t.TempDir(), filepath.Base(name))
				if err := os.Rename(name, backup); err != nil {
					t.Fatal(err)
				}
				if _, diag, code := runCLI(t, app, "install", "--project", project); code != 0 || !bytes.Equal(readFile(t, backup), edited) || !bytes.Equal(readFile(t, name), live) {
					t.Fatalf("explicit repair %s: %d %s", edit.path, code, diag)
				}
			}
		})
	}
}

func TestMissingLockWithTwoLostGrants(t *testing.T) {
	grants := t.TempDir()
	t.Setenv("ACR_STATE_HOME", grants)
	pkgs := []string{recoveryPackage(t), recoveryPackage(t)}
	manifest := filepath.Join(pkgs[1], "agent-plugin.yaml")
	writeFixture(t, manifest, bytes.ReplaceAll(readFile(t, manifest), []byte("example/first"), []byte("example/second")), 0644)
	for _, agent := range []string{"claude-code", "codex", "cursor", "antigravity", "grok", "copilot"} {
		t.Run(agent, func(t *testing.T) {
			project := t.TempDir()
			initRepository(t, project)
			agents := agent
			if agent == "antigravity" {
				agents += ", codex"
			}
			writeFixture(t, filepath.Join(project, dependency.ProjectFilename), []byte(fmt.Sprintf("schemaVersion: 13\nagents: [%s]\nfreshness: none\n", agents)), 0644)
			app := NewApplication(noRemote{})
			for _, pkg := range pkgs {
				if _, diag, code := runCLI(t, app, "install", pkg, "--project", project); code != 0 {
					t.Fatal(diag)
				}
			}
			lock := filepath.Join(project, dependency.LockFilename)
			want := readFile(t, lock)
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			emptyStore := t.TempDir()
			t.Setenv("ACR_STATE_HOME", emptyStore)
			before := hashProjectTree(t, project)
			for _, command := range []string{"realize", "verify"} {
				_, diag, code := runCLI(t, app, command, "--project", project)
				if code == 0 || !strings.Contains(diag, dependency.LockFilename+" is missing") || !strings.Contains(diag, pkgs[0]) || !strings.Contains(diag, pkgs[1]) || !strings.Contains(diag, "acr realize --project") ||
					strings.Contains(diag, "acr install") || strings.Contains(diag, "retry") || strings.Contains(diag, "/issues") || !reflect.DeepEqual(before, hashProjectTree(t, project)) || len(hashProjectTree(t, emptyStore)) != 0 {
					t.Fatalf("%s exit %d: %s", command, code, diag)
				}
			}
			t.Setenv("ACR_STATE_HOME", grants)
			if _, diag, code := runCLI(t, app, "realize", "--project", project); code != 0 || !bytes.Equal(want, readFile(t, lock)) {
				t.Fatalf("restore: %d %s", code, diag)
			}
		})
	}
}

func TestMissingLockExplicitRepair(t *testing.T) {
	for _, scenario := range []string{"changed local source", "lost grant", "copied receipt", "legacy receipt", "tracked shared skill"} {
		t.Run(scenario, func(t *testing.T) {
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			project, pkg := t.TempDir(), recoveryPackage(t)
			initRepository(t, project)
			writeFixture(t, filepath.Join(project, dependency.ProjectFilename), []byte("schemaVersion: 13\nagents: [antigravity, codex]\nfreshness: none\n"), 0644)
			app := NewApplication(noRemote{})
			if _, diag, code := runCLI(t, app, "install", pkg, "--project", project); code != 0 {
				t.Fatal(diag)
			}
			args := []string{"acr", "install"}
			receipt := filepath.Join(project, appliedPath)
			switch scenario {
			case "changed local source":
				writeFixture(t, filepath.Join(pkg, "rule.md"), []byte("Updated source rule.\n"), 0644)
			case "lost grant":
				t.Setenv("ACR_STATE_HOME", t.TempDir())
				args = append(args, "file:"+pkg)
			case "copied receipt":
				writeFixture(t, receipt, replaceAppliedField(t, readFile(t, receipt), "inode", "0"), 0644)
			case "legacy receipt":
				var old map[string]any
				if err := json.Unmarshal(readFile(t, receipt), &old); err != nil {
					t.Fatal(err)
				}
				delete(old, "local_lock_hash")
				old["schema_version"] = 2
				if old["directories"] != nil {
					old["schema_version"] = 3
				}
				data, err := json.Marshal(old)
				if err != nil {
					t.Fatal(err)
				}
				writeFixture(t, receipt, data, 0644)
			case "tracked shared skill":
				if _, diag, code := runCLI(t, app, "realize", "--track", "--project", project); code != 0 {
					t.Fatal(diag)
				}
			}
			if err := os.Remove(filepath.Join(project, dependency.LockFilename)); err != nil {
				t.Fatal(err)
			}
			before := hashProjectTree(t, project)
			for _, command := range []string{"verify", "realize"} {
				_, diag, code := runCLI(t, app, command, "--project", project)
				if code == 0 || !strings.Contains(diag, dependency.LockFilename+" is missing") || !strings.Contains(diag, cli.ProjectCommand(project, args...)) || strings.Contains(diag, "retry") || strings.Contains(diag, "/issues") || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
					t.Fatalf("%s exit %d: %s", command, code, diag)
				}
			}
			if _, diag, code := runCLI(t, app, append(args[1:], "--project", project)...); code != 0 {
				t.Fatal(diag)
			}
			if scenario == "tracked shared skill" {
				if _, diag, code := runCLI(t, app, "verify", "--project", project); code != 0 {
					t.Fatal(diag)
				}
			}
		})
	}
}

func TestCopiedSchemaInstallSequence(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	root := t.TempDir()
	initRepository(t, root)
	writeFixture(t, filepath.Join(root, dependency.ProjectFilename), []byte("schemaVersion: 2\nagents: [codex]\nfreshness: none\n"), 0644)
	app := lockpolicy.NewApplication(NewApplication(noRemote{}))
	var commands [][]string
	for _, name := range []string{"first", "second"} {
		path := name + "'s package"
		const manifest = "schemaVersion: 1\nname: example/%s\nversion: 1.0.0\nsource: {repository: https://github.com/example/%s}\nartifacts:\n  rules:\n    - {id: rule, path: rule.md, activation: {mode: always}}\n"
		writeFixture(t, filepath.Join(root, path, "agent-plugin.yaml"), []byte(fmt.Sprintf(manifest, name, name)), 0644)
		writeFixture(t, filepath.Join(root, path, "rule.md"), []byte(name+" rule\n"), 0644)
		args := []string{"install", "file:" + path}
		if name == "first" {
			args = append(args, "--lock-only")
		}
		commands = append(commands, args)
		if _, diag, code := runCLI(t, app, append(args, "--project", root)...); code != 0 {
			t.Fatal(diag)
		}
	}
	declaration := filepath.Join(root, dependency.ProjectFilename)
	writeFixture(t, declaration, bytes.Replace(readFile(t, declaration), []byte("schemaVersion: 5"), []byte("schemaVersion: 2"), 1), 0644)
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	_, diag, code := runCLI(t, app, "list", "--project", root)
	if code == 0 {
		t.Fatalf("copied schema passed list: %s", diag)
	}
	for _, args := range commands {
		command := cli.ProjectCommand(root, append([]string{"acr"}, args...)...)
		if !strings.Contains(diag, "\n"+command+"\n") {
			t.Fatalf("missing repair %q: %s", command, diag)
		}
		if out, stderr, code := runCLI(t, app, append(args, "--project", root)...); code != 0 {
			t.Fatalf("%s: exit %d, %s %s", command, code, out, stderr)
		}
	}
	state := loadStateForRecovery(t, root)
	if state.Project.SchemaVersion != dependency.LocalSchemaVersion || len(state.Lock.Dependencies) != 2 || len(state.Project.UnavailableLocalPaths(root)) != 0 {
		t.Fatalf("repair failed to authorize both declarations: %+v", state.Project)
	}
}

func TestMissingLockRepair(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	pkg := recoveryPackage(t)
	for _, tc := range recoveryAgents {
		t.Run(tc.agent, func(t *testing.T) {
			project := t.TempDir()
			initRepository(t, project)
			agents, tree := tc.agent, strings.Split(tc.config, "/")[0]
			if tc.agent == "antigravity" {
				agents += ", codex"
				tree = ".agents"
			}
			writeFixture(t, filepath.Join(project, dependency.ProjectFilename), []byte(fmt.Sprintf("schemaVersion: 13\nagents: [%s]\nfreshness: none\n", agents)), 0644)
			app := NewApplication(noRemote{})
			run := func(want int, args ...string) string {
				t.Helper()
				out, diag, code := runCLI(t, app, append(args, "--project", project)...)
				if code != want {
					t.Fatalf("%v: exit %d, want %d: %s%s", args, code, want, out, diag)
				}
				return diag
			}
			remove := func(path string) {
				t.Helper()
				if err := os.Remove(filepath.Join(project, path)); err != nil {
					t.Fatal(err)
				}
			}
			run(0, "install", pkg)
			run(0, "install")
			skill := tree + "/skills/acr__example__first__guide/SKILL.md"
			original := readProjectFile(t, project, skill)
			remove(dependency.LockFilename)
			extra := filepath.Dir(skill) + "/personal.txt"
			writeFixture(t, filepath.Join(project, extra), []byte("owner notes"), 0644)
			before := hashProjectTree(t, project)
			diag := run(cli.ExitChanges, "verify")
			if !strings.Contains(diag, cli.ProjectCommand(project, "acr", "realize")) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Fatalf("expected a read-only repair suggestion: %s", diag)
			}
			if tc.agent != "antigravity" {
				if !strings.Contains(diag, extra) || !strings.Contains(strings.ToLower(diag), "move") {
					t.Errorf("missing prerequisite for realization: %s", diag)
				}
				if err := os.Rename(filepath.Join(project, extra), filepath.Join(t.TempDir(), "personal.txt")); err != nil {
					t.Fatal(err)
				}
			} else if strings.Contains(diag, extra) {
				t.Errorf("shared skill can recover in place: %s", diag)
			}
			run(0, "realize")

			remove(dependency.LockFilename)
			host := string(readProjectFile(t, project, tc.config))
			personal := strings.Replace(host, tc.insertAfter, tc.insertAfter+tc.personal, 1)
			writeFixture(t, filepath.Join(project, tc.config), []byte(personal), 0644)
			for _, command := range []string{"verify", "realize"} {
				_, diag, code := runCLI(t, app, command, "--project", project)
				if code == 0 || !strings.Contains(diag, cli.ProjectCommand(project, "acr", "install")) || strings.Contains(strings.ToLower(diag), "move") {
					t.Errorf("%s should keep personal hooks in place: %d %s", command, code, diag)
				}
			}
			run(0, "install")
			if personal == host || string(readProjectFile(t, project, tc.config)) != personal {
				t.Fatal("repair changed the personal hook")
			}

			remove(dependency.LockFilename)
			remove(appliedPath)
			t.Setenv("ACR_STATE_HOME", t.TempDir())
			edited := append(bytes.Clone(original), []byte("my edit\n")...)
			writeFixture(t, filepath.Join(project, skill), edited, 0644)
			operand := "file:" + pkg
			for _, cmd := range []string{"verify", "realize"} {
				_, diag, code := runCLI(t, app, cmd, "--project", project)
				if code == 0 || !strings.Contains(diag, cli.ProjectCommand(project, "acr", "install", operand)) {
					t.Fatal(diag)
				}
			}
			native := projectFiles(t, project)
			diag = run(cli.ExitConflict, "install", operand)
			if !strings.Contains(diag, skill) || !reflect.DeepEqual(native, projectFiles(t, project)) {
				t.Fatalf("unrecorded edit was not protected: %s", diag)
			}
			if err := os.Rename(filepath.Join(project, skill), filepath.Join(t.TempDir(), "SKILL.md")); err != nil {
				t.Fatal(err)
			}
			run(0, "install", operand)
			if !bytes.Equal(readProjectFile(t, project, skill), original) || string(readProjectFile(t, project, tc.config)) != personal {
				t.Fatal("install failed to restore the skill and retain the personal hook")
			}
		})
	}
}

func TestMissingLockDeselectedAgent(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	pkg := recoveryPackage(t)
	for _, tc := range recoveryAgents {
		t.Run(tc.agent, func(t *testing.T) {
			project := t.TempDir()
			initRepository(t, project)
			keep := "codex"
			if tc.agent == keep {
				keep = "claude-code"
			}
			declaration := filepath.Join(project, dependency.ProjectFilename)
			writeFixture(t, declaration, []byte(fmt.Sprintf("schemaVersion: 13\nagents: [%s, %s]\nfreshness: none\n", tc.agent, keep)), 0644)
			app := NewApplication(noRemote{})
			if _, diag, code := runCLI(t, app, "install", pkg, "--project", project); code != 0 {
				t.Fatal(diag)
			}
			saved := readFile(t, declaration)
			state := loadStateForRecovery(t, project)
			state.Project.Agents = []string{keep}
			data, _, err := dependency.MarshalState(state)
			if err != nil {
				t.Fatal(err)
			}
			writeFixture(t, declaration, data, 0644)
			lock := filepath.Join(project, dependency.LockFilename)
			original := readFile(t, lock)
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			staging := ".agents/.acr-transactions/.staging-interrupted/manifest.json"
			manifest := fmt.Sprintf(`{"schemaVersion":1,"id":"interrupted","entries":[{"path":".agents/registry.lock","afterExists":true,"afterHash":"sha256:%x","afterMode":420}]}`, sha256.Sum256(original))
			writeFixture(t, filepath.Join(project, staging), []byte(manifest), 0600)
			before := hashProjectTree(t, project)
			_, diag, code := runCLI(t, app, "verify", "--project", project)
			if code != cli.ExitChanges || !strings.Contains(diag, dependency.LockFilename) || !strings.Contains(diag, "original") || !strings.Contains(diag, " agents") ||
				!strings.Contains(diag, cli.ProjectCommand(project, "acr", "install")) || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Errorf("verify missed deselection: %d %s", code, diag)
			}
			_, diag, code = runCLI(t, app, "realize", "--project", project)
			if code != cli.ExitConflict || !reflect.DeepEqual(before, hashProjectTree(t, project)) {
				t.Errorf("refusal must keep staged recovery: %d %s", code, diag)
			}
			writeFixture(t, declaration, saved, 0644)
			if _, diag, code := runCLI(t, app, "realize", "--project", project); code != 0 || !bytes.Equal(readFile(t, lock), original) {
				t.Fatalf("restored selection: %d %s", code, diag)
			}
			requireExists(t, project, false, staging)
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}
			if _, diag, code := runCLI(t, app, "install", "--project", project); code != 0 {
				t.Fatalf("suggested install after restoring selection: %d %s", code, diag)
			}
		})
	}
}
