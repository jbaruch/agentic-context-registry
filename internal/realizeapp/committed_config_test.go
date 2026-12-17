package realizeapp

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// projectConfig is the project-authored content each shared config file holds
// before ACR merges its hook entries into it.
var projectConfig = map[string]string{
	".claude/settings.json": "{\n  \"permissions\": {\"allow\": []}\n}\n",
	".codex/config.toml":    "# project settings\nmodel = \"gpt\"\n",
	".cursor/hooks.json":    "{\n  \"hooks\": {\"stop\": []}\n}\n",
}

// hookCheckout is a checkout of a project whose one package ships a
// session-start hook for Claude Code, Codex and Cursor. It has no realization
// ledger, as in a fresh clone or a linked worktree of a project that keeps
// .agents/registry.lock uncommitted.
func hookCheckout(t *testing.T) (string, dependency.State, *Application) {
	t.Helper()
	project, packageRoot, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(packageRoot, "hooks", "start.sh"), []byte("#!/bin/sh\n"), 0o755)
	value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "start", Event: manifest.HookSessionStart, Path: "hooks/start.sh"}}
	state.Project.Agents = []string{"claude-code", "codex", "cursor"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	return project, state, &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
}

// committedSharedConfig realizes into the project-authored config files and
// returns the bytes that checkout would commit, with the ledger left behind.
func committedSharedConfig(t *testing.T) map[string][]byte {
	t.Helper()
	project, _, application := hookCheckout(t)
	for name, content := range projectConfig {
		writeFixture(t, filepath.Join(project, name), []byte(content), 0o644)
	}
	if stdout, stderr, code := runCLI(t, application, "realize", "--project", project); code != cli.ExitSuccess {
		t.Fatalf("first checkout realize exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
	}
	committed := make(map[string][]byte, len(projectConfig))
	for name := range projectConfig {
		committed[name] = readFile(t, filepath.Join(project, name))
	}
	return committed
}

func requireRealizedAndCurrent(t *testing.T, application *Application, project string) {
	t.Helper()
	for _, command := range []string{"realize", "check"} {
		if stdout, stderr, code := runCLI(t, application, command, "--project", project); code != cli.ExitSuccess {
			t.Fatalf("%s exit = %d, stdout = %q, stderr = %q", command, code, stdout, stderr)
		}
	}
}

func requireLedgerOwnership(t *testing.T, project, name string, want realize.Ownership) {
	t.Helper()
	loaded, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(loaded.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range ledger.Targets {
		if target.Path == name {
			if target.Ownership != want {
				t.Fatalf("%s ownership = %s, want %s", name, target.Ownership, want)
			}
			return
		}
	}
	t.Fatalf("ownership ledger has no target %s", name)
}

func TestFreshCheckoutRealizesCommittedSharedConfig(t *testing.T) {
	t.Parallel()
	committed := committedSharedConfig(t)

	for name, content := range committed {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if !bytes.Contains(content, []byte("acr__example__all-agents__start/start.sh")) {
				t.Fatalf("committed %s holds no ACR hook entry: %s", name, content)
			}
			project, _, application := hookCheckout(t)
			writeFixture(t, filepath.Join(project, name), content, 0o644)
			requireRealizedAndCurrent(t, application, project)
			if got := readFile(t, filepath.Join(project, name)); !bytes.Equal(got, content) {
				t.Fatalf("%s = %q, want the committed bytes %q", name, got, content)
			}
			requireLedgerOwnership(t, project, name, realize.OwnershipShared)
		})
	}

	t.Run("JSON another tool re-indented", func(t *testing.T) {
		t.Parallel()
		const name = ".claude/settings.json"
		var indented bytes.Buffer
		if err := json.Indent(&indented, committed[name], "", "    "); err != nil {
			t.Fatal(err)
		}
		project, _, application := hookCheckout(t)
		writeFixture(t, filepath.Join(project, name), indented.Bytes(), 0o644)
		requireRealizedAndCurrent(t, application, project)
		if got := readFile(t, filepath.Join(project, name)); !bytes.Equal(got, indented.Bytes()) {
			t.Fatalf("%s = %q, want the committed layout %q", name, got, indented.Bytes())
		}
		requireLedgerOwnership(t, project, name, realize.OwnershipShared)
	})

	refusals := []struct {
		name, file, old, new, want string
	}{
		{
			name: "field holding another value", file: ".cursor/hooks.json",
			old: `"version":1`, new: `"version":2`, want: "requires root version 1",
		},
		{
			name: "same shell command with args", file: ".claude/settings.json",
			old: `/start.sh'"`, new: `/start.sh'","args":["--edited"]`, want: "invalid Claude command handler shape",
		},
	}
	for _, refusal := range refusals {
		t.Run(refusal.name, func(t *testing.T) {
			t.Parallel()
			content := bytes.Replace(committed[refusal.file], []byte(refusal.old), []byte(refusal.new), 1)
			if bytes.Equal(content, committed[refusal.file]) {
				t.Fatalf("committed %s has no %s: %s", refusal.file, refusal.old, committed[refusal.file])
			}
			project, _, application := hookCheckout(t)
			writeFixture(t, filepath.Join(project, refusal.file), content, 0o644)
			stdout, stderr, code := runCLI(t, application, "realize", "--project", project)
			if code != cli.ExitConflict || !strings.Contains(unwrapDiagnostic(stderr), refusal.want) {
				t.Fatalf("realize exit = %d, stdout = %q, stderr = %q; want %s", code, stdout, stderr, refusal.want)
			}
			if got := readFile(t, filepath.Join(project, refusal.file)); !bytes.Equal(got, content) {
				t.Fatalf("refused realize changed %s: %q", refusal.file, got)
			}
		})
	}
}
