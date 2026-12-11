//go:build !windows

// The native Windows binary composes no setup application: it detects no
// installed agent and refuses init, so these composition tests have nothing
// to run against there. The fixture CLIs are POSIX shell scripts as well.

package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// withInstalledAgents puts executables with exactly the named commands ahead
// of the isolated PATH TestMain set, so the shipped composition finds them
// through the same exec.LookPath it uses on an operator's machine.
func withInstalledAgents(t *testing.T, commands ...string) {
	t.Helper()
	bin := t.TempDir()
	for _, command := range commands {
		if err := os.WriteFile(filepath.Join(bin, command), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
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
