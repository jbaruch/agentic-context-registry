package realizeapp

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// TestRealizeRecoversCheckoutThatLostItsLedger covers a realized checkout whose
// tracked .agents/registry.lock a pull removed. `acr install` then writes a
// lock with no ledger while the generated files are still on disk.
func TestRealizeRecoversCheckoutThatLostItsLedger(t *testing.T) {
	t.Parallel()
	const hook = ".claude/hooks/acr__example__all-agents__start/start.sh"
	realized := func(t *testing.T) (string, dependency.State, *Application, []byte) {
		t.Helper()
		project, state, application := hookCheckout(t)
		if stdout, stderr, code := runCLI(t, application, "realize", "--project", project); code != cli.ExitSuccess {
			t.Fatalf("first realize exit = %d, stdout = %q, stderr = %q", code, stdout, stderr)
		}
		return project, state, application, readFile(t, filepath.Join(project, ".agents", "registry.lock"))
	}

	t.Run("tracked shared config deleted by the pull", func(t *testing.T) {
		t.Parallel()
		project, state, application, lock := realized(t)
		for name := range projectConfig {
			if err := os.Remove(filepath.Join(project, filepath.FromSlash(name))); err != nil {
				t.Fatal(err)
			}
		}
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		requireRealizedAndCurrent(t, application, project)
		if got := readFile(t, filepath.Join(project, ".agents", "registry.lock")); !bytes.Equal(got, lock) {
			t.Fatalf("recovered lock = %s, want the lock before the ledger was lost: %s", got, lock)
		}
	})

	t.Run("every generated file left on disk", func(t *testing.T) {
		t.Parallel()
		project, state, application, _ := realized(t)
		// Cursor leaves a version field it finds without a ledger to the
		// project, so .cursor/hooks.json comes back shared and is not listed.
		generated := []string{hook, ".claude/settings.json", ".codex/config.toml", "AGENTS.md"}
		before := make(map[string][]byte, len(generated))
		for _, name := range generated {
			before[name] = readFile(t, filepath.Join(project, filepath.FromSlash(name)))
		}
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		requireRealizedAndCurrent(t, application, project)
		for _, name := range generated {
			if got := readFile(t, filepath.Join(project, filepath.FromSlash(name))); !bytes.Equal(got, before[name]) {
				t.Fatalf("recovery rewrote %s: %q", name, got)
			}
			requireLedgerOwnership(t, project, name, realize.OwnershipGenerated)
		}
	})

	t.Run("leftover config gained a project setting", func(t *testing.T) {
		t.Parallel()
		const config = ".codex/config.toml"
		project, state, application, _ := realized(t)
		edited := append([]byte("notify = []\n"), readFile(t, filepath.Join(project, filepath.FromSlash(config)))...)
		writeFixture(t, filepath.Join(project, filepath.FromSlash(config)), edited, 0o644)
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		// An empty array yields no preservation fragment, so the file can be
		// neither adopted as generated-only nor merged as shared.
		stdout, stderr, code := runCLI(t, application, "realize", "--project", project)
		if code != cli.ExitConflict || !strings.Contains(stderr, config) {
			t.Fatalf("realize exit = %d, stdout = %q, stderr = %q; want a refusal naming %s", code, stdout, stderr, config)
		}
		if got := readFile(t, filepath.Join(project, filepath.FromSlash(config))); !bytes.Equal(got, edited) {
			t.Fatalf("refused realize changed %s: %q", config, got)
		}
	})

	t.Run("leftover file differs from the output", func(t *testing.T) {
		t.Parallel()
		project, state, application, _ := realized(t)
		edited := []byte("#!/bin/sh\necho edited\n")
		writeFixture(t, filepath.Join(project, filepath.FromSlash(hook)), edited, 0o755)
		if err := dependency.WriteState(project, state); err != nil {
			t.Fatal(err)
		}
		stdout, stderr, code := runCLI(t, application, "realize", "--project", project)
		if code != cli.ExitConflict || !strings.Contains(stderr, hook) {
			t.Fatalf("realize exit = %d, stdout = %q, stderr = %q; want a refusal naming %s", code, stdout, stderr, hook)
		}
		if got := readFile(t, filepath.Join(project, filepath.FromSlash(hook))); !bytes.Equal(got, edited) {
			t.Fatalf("refused realize changed %s: %q", hook, got)
		}
	})
}
