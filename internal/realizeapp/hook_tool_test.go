package realizeapp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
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
	var document struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(content, &document); err != nil {
		t.Fatalf("decode %s: %v", name, err)
	}
	var matchers []string
	for _, event := range []string{"PreToolUse", "preToolUse"} {
		for _, group := range document.Hooks[event] {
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

func TestShellToolGuardRefusedWithoutNativeMatcher(t *testing.T) {
	t.Parallel()
	for _, agent := range []string{"antigravity", "copilot", "grok"} {
		t.Run(agent, func(t *testing.T) {
			t.Parallel()
			project, _, _, shell := shellGuardFixture(t, []string{agent})
			initRepository(t, project)
			before := map[string][]byte{}
			for name := range projectConfig {
				before[name] = readFile(t, filepath.Join(project, name))
			}
			stdout, stderr, code := runCLI(t, shell, "realize", "--project", project)
			if code == cli.ExitSuccess || !strings.Contains(stderr, adapter.CodeUnsupportedAdapterCapability) ||
				!strings.Contains(stderr, `cannot restrict hook "guard"`) || !strings.Contains(stderr, "deselect "+agent) {
				t.Fatalf("realize exit = %d, stdout = %q, stderr = %q; want a shell-restriction refusal", code, stdout, stderr)
			}
			for name, content := range before {
				if got := readFile(t, filepath.Join(project, name)); string(got) != string(content) {
					t.Fatalf("refused realize changed %s: %q", name, got)
				}
			}
			for _, native := range []string{".agent/hooks.json", ".github/hooks/acr.json", ".grok/hooks/acr.json"} {
				if _, err := os.Stat(filepath.Join(project, native)); !os.IsNotExist(err) {
					t.Fatalf("refused realize wrote %s: %v", native, err)
				}
			}
		})
	}
}
