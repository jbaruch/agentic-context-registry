package realizeapp

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// shellGuardFixture realizes one pre-tool-use guard into project-authored
// config files and returns applications for the guard without and with the
// shell restriction, as in a package release that adds tool: shell.
func shellGuardFixture(t *testing.T, agents []string) (string, dependency.State, *Application, *Application) {
	t.Helper()
	project, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "hooks", "guard.sh"), []byte("#!/bin/sh\n"), 0o755)
	value.Artifacts.Rules = nil
	value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "guard", Event: manifest.HookPreToolUse, Path: "hooks/guard.sh"}}
	state.Project.Agents = agents
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	for name, content := range projectConfig {
		writeFixture(t, filepath.Join(project, name), []byte(content), 0o644)
	}
	every := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "guard", Event: manifest.HookPreToolUse, Path: "hooks/guard.sh", Tool: manifest.HookToolShell}}
	shell := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	return project, state, every, shell
}

// shellGuardGroups returns each realized guard group's native matcher.
func shellGuardGroups(t *testing.T, project, name string) []string {
	t.Helper()
	content := readFile(t, filepath.Join(project, name))
	if name == ".codex/config.toml" {
		var matchers []string
		for _, group := range strings.Split(string(content), "[[hooks.PreToolUse]]\n")[1:] {
			matcher, _, _ := strings.Cut(group, "\n")
			matchers = append(matchers, strings.TrimPrefix(matcher, "[[hooks.PreToolUse.hooks]]"))
		}
		return matchers
	}
	// Antigravity names the root field after the hook. Other JSON adapters use "hooks".
	var document map[string]json.RawMessage
	if err := json.Unmarshal(content, &document); err != nil {
		t.Fatal(err)
	}
	field := "hooks"
	if name == ".agent/hooks.json" {
		field = "acr__example__all-agents__guard"
	}
	var events map[string][]struct{ Matcher string }
	if err := json.Unmarshal(document[field], &events); err != nil {
		t.Fatalf("decode %s in %s: %v", field, name, err)
	}
	var matchers []string
	for _, event := range []string{"PreToolUse", "preToolUse"} {
		for _, group := range events[event] {
			matchers = append(matchers, group.Matcher)
		}
	}
	return matchers
}

var shellGuardMatchers = map[string]string{
	".claude/settings.json": `Bash`,
	".codex/config.toml":    `matcher = "Bash"`,
	".cursor/hooks.json":    `Shell`,
}

func TestShellToolGuardReplacesUnrestrictedHook(t *testing.T) {
	t.Parallel()
	for _, ledger := range []string{"owned", "lost"} {
		t.Run(ledger, func(t *testing.T) {
			t.Parallel()
			project, state, every, shell := shellGuardFixture(t, []string{"claude-code", "codex", "cursor"})
			requireRealizedAndCurrent(t, every, project)
			if ledger == "lost" {
				// A fresh clone has the committed config files but no ledger.
				committed := map[string][]byte{}
				for name := range projectConfig {
					committed[name] = readFile(t, filepath.Join(project, name))
				}
				project, state, _, shell = shellGuardFixture(t, []string{"claude-code", "codex", "cursor"})
				for name, content := range committed {
					writeFixture(t, filepath.Join(project, name), content, 0o644)
				}
			}
			if _, stderr, code := runCLI(t, shell, "check", "--project", project); code != cli.ExitChanges {
				t.Fatalf("check before upgrade exit = %d, stderr = %q; want unapplied changes", code, stderr)
			}
			requireRealizedAndCurrent(t, shell, project)
			for name, want := range shellGuardMatchers {
				if got := shellGuardGroups(t, project, name); len(got) != 1 || got[0] != want {
					t.Fatalf("%s guard groups = %q, want one with matcher %q:\n%s", name, got, want, readFile(t, filepath.Join(project, name)))
				}
			}

			// Dropping the restriction is the same handler again.
			requireRealizedAndCurrent(t, every, project)
			for name := range shellGuardMatchers {
				if got := shellGuardGroups(t, project, name); len(got) != 1 || got[0] != "" {
					t.Fatalf("%s guard groups = %q, want one unrestricted group", name, got)
				}
			}
			requireRealizedAndCurrent(t, shell, project)

			stdout, stderr, code := runCLI(t, shell, "uninstall", state.Project.Dependencies[0].Source, "--project", project)
			if code != cli.ExitSuccess {
				t.Fatalf("uninstall exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
			}
			for name, user := range projectConfig {
				got := string(readFile(t, filepath.Join(project, name)))
				if strings.Contains(got, "guard.sh") || strings.Contains(got, "matcher") {
					t.Errorf("uninstall left a guard in %s: %q", name, got)
				}
				if name != ".codex/config.toml" && !json.Valid([]byte(got)) {
					t.Errorf("uninstall left invalid JSON in %s: %q", name, got)
				}
				if name == ".codex/config.toml" && !strings.Contains(got, user) {
					t.Errorf("uninstall changed project settings in %s: %q", name, got)
				}
			}
		})
	}
}

// Without a ledger, an ACR entry a person edited is not an older release of it.
func TestShellToolGuardRefusesEditedEntryWithoutLedger(t *testing.T) {
	t.Parallel()
	for name, matcher := range shellGuardMatchers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			project, _, _, shell := shellGuardFixture(t, []string{"claude-code", "codex", "cursor"})
			requireRealizedAndCurrent(t, shell, project)
			committed := map[string][]byte{}
			for file := range projectConfig {
				committed[file] = readFile(t, filepath.Join(project, file))
			}
			edited := bytes.Replace(committed[name], []byte(matcher), []byte(strings.NewReplacer("Bash", "Read", "Shell", "Read").Replace(matcher)), 1)
			if bytes.Equal(edited, committed[name]) {
				t.Fatalf("missing matcher %q in %s", matcher, committed[name])
			}
			committed[name] = edited
			project, _, _, _ = shellGuardFixture(t, []string{"claude-code", "codex", "cursor"})
			for file, content := range committed {
				writeFixture(t, filepath.Join(project, file), content, 0o644)
			}
			for _, action := range []string{"check", "realize"} {
				if _, stderr, code := runCLI(t, shell, action, "--project", project); code != cli.ExitConflict || !strings.Contains(stderr, "invalid_native_event") {
					t.Fatalf("%s = %d, %s; want an invalid_native_event conflict", action, code, stderr)
				}
				for file, content := range committed {
					if !bytes.Equal(content, readFile(t, filepath.Join(project, file))) {
						t.Fatalf("%s changed %s", action, file)
					}
				}
			}
		})
	}
}

var nativeShellGuards = []struct {
	agent, file, matcher, unrestricted, userConfig string
}{
	{"antigravity", ".agent/hooks.json", "run_command", "*", `{"user-hook":{"Stop":[{"command":"echo user-hook"}]}}`},
	{"grok", ".grok/hooks/acr.json", "Bash", "", `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"echo user-hook"}]}]}}`},
	{"copilot", ".github/hooks/acr.json", "bash", "", `{"version":1,"hooks":{"sessionStart":[{"type":"command","bash":"echo user-hook"}]}}`},
}

// Only the native config is committed. Both ownership records are local to the old checkout.
func checkoutShellGuard(t *testing.T, state dependency.State, file string, content []byte) string {
	t.Helper()
	project := t.TempDir()
	initRepository(t, project)
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(project, file), content, 0o644)
	return project
}

func TestNativeShellGuardLifecycle(t *testing.T) {
	for _, tc := range nativeShellGuards {
		for _, ledger := range []string{"owned", "lost"} {
			t.Run(tc.agent+"/"+ledger, func(t *testing.T) {
				t.Parallel()
				project, state, every, shell := shellGuardFixture(t, []string{tc.agent})
				initRepository(t, project)
				writeFixture(t, filepath.Join(project, tc.file), []byte(tc.userConfig), 0o644)
				requireRealizedAndCurrent(t, every, project)
				for _, step := range []struct {
					app  *Application
					want string
				}{{shell, tc.matcher}, {every, tc.unrestricted}, {shell, tc.matcher}} {
					if ledger == "lost" {
						project = checkoutShellGuard(t, state, tc.file, readFile(t, filepath.Join(project, tc.file)))
					}
					if _, stderr, code := runCLI(t, step.app, "check", "--project", project); code != cli.ExitChanges {
						t.Fatalf("check before changing matcher to %q = %d: %s", step.want, code, stderr)
					}
					requireRealizedAndCurrent(t, step.app, project)
					if got := shellGuardGroups(t, project, tc.file); !slices.Equal(got, []string{step.want}) {
						t.Fatalf("%s matchers = %q, want one %q", tc.file, got, step.want)
					}
				}
				if _, stderr, code := runCLI(t, shell, "uninstall", state.Project.Dependencies[0].Source, "--project", project); code != cli.ExitSuccess {
					t.Fatalf("uninstall = %d: %s", code, stderr)
				}
				remaining := readFile(t, filepath.Join(project, tc.file))
				if !json.Valid(remaining) || !bytes.Contains(remaining, []byte("user-hook")) || bytes.Contains(remaining, []byte("guard.sh")) {
					t.Fatalf("uninstall left unexpected config in %s: %s", tc.file, remaining)
				}
				dir := filepath.Dir(tc.file)
				if tc.agent == "antigravity" {
					dir = filepath.Join(dir, "hooks")
				}
				for _, path := range []string{"acr-hook.py", "acr__example__all-agents__guard/guard.sh"} {
					if _, err := os.Stat(filepath.Join(project, dir, path)); !os.IsNotExist(err) {
						t.Errorf("uninstall left %s: %v", path, err)
					}
				}
			})
		}
	}
}

func TestNativeShellGuardPreservesForeignMatcher(t *testing.T) {
	for _, tc := range nativeShellGuards {
		t.Run(tc.agent, func(t *testing.T) {
			t.Parallel()
			project, state, every, shell := shellGuardFixture(t, []string{tc.agent})
			initRepository(t, project)
			requireRealizedAndCurrent(t, shell, project)
			path := filepath.Join(project, tc.file)
			original := readFile(t, path)
			edited := bytes.Replace(original, []byte(`"matcher":"`+tc.matcher+`"`), []byte(`"matcher":"Read"`), 1)
			if bytes.Equal(original, edited) {
				t.Fatal("missing shell matcher in generated entry")
			}
			project = checkoutShellGuard(t, state, tc.file, edited)
			path = filepath.Join(project, tc.file)
			want := "invalid_native_event"
			if tc.agent == "antigravity" {
				want = "config_conflict" // Its named config field is already occupied.
			}
			for _, action := range []string{"check", "realize"} {
				if _, stderr, code := runCLI(t, every, action, "--project", project); code != cli.ExitConflict || !strings.Contains(stderr, want) {
					t.Fatalf("%s = %d, %s; want a %s conflict", action, code, stderr, want)
				}
				if !bytes.Equal(edited, readFile(t, path)) {
					t.Fatalf("%s overwrote the foreign matcher", action)
				}
			}
		})
	}
}
