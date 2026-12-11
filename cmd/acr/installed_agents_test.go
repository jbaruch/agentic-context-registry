package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// withInstalledAgents swaps the machine the composed binary inspects for one
// with exactly the named commands on PATH. It mutates a package variable, so
// its callers do not run in parallel.
func withInstalledAgents(t *testing.T, commands ...string) {
	t.Helper()
	original := agentHost
	agentHost = func() setup.Host {
		return setup.Host{LookPath: func(name string) (string, error) {
			for _, command := range commands {
				if command == name {
					return "/fake/bin/" + name, nil
				}
			}
			return "", errors.New("not found")
		}}
	}
	t.Cleanup(func() { agentHost = original })
}

func runInstalledAgents(t *testing.T, args ...string) (string, string, int) {
	t.Helper()
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GH_TOKEN", "")
	t.Setenv("GITHUB_TOKEN", "")
	var stdout, stderr bytes.Buffer
	exit := run(strings.NewReader(""), &stdout, &stderr, args)
	return stdout.String(), stderr.String(), exit
}

// TestComposedBinarySelectsAnInstalledAgentBesideProjectFiles drives the
// shipped composition over the reported case: a project with only Codex files
// on a machine that also has Claude Code. Setup selects both.
func TestComposedBinarySelectsAnInstalledAgentBesideProjectFiles(t *testing.T) {
	withInstalledAgents(t, "claude")
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "AGENTS.md"), []byte("# Agents\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, exit := runInstalledAgents(t, "init", "--project", project, "--freshness", "none", "--non-interactive")

	if exit != 0 || !strings.Contains(stdout, "Selected claude-code, codex") {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exit, stdout, stderr)
	}
}

func TestComposedBinaryAgentAllSelectsDetectedAgents(t *testing.T) {
	withInstalledAgents(t, "claude", "codex")
	project := t.TempDir()

	stdout, stderr, exit := runInstalledAgents(t, "init", "--project", project, "--agent", "all", "--freshness", "none", "--non-interactive")

	if exit != 0 || !strings.Contains(stdout, "Selected claude-code, codex") {
		t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exit, stdout, stderr)
	}

	_, stderr, exit = runInstalledAgents(t, "init", "--project", project, "--agent", "all", "--agent", "codex")
	if exit != 2 || !strings.Contains(stderr, "cannot be combined") {
		t.Fatalf("mixed --agent all exit = %d, stderr = %q", exit, stderr)
	}
}
