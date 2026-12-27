//go:build !windows

// The native Windows binary composes no setup application: it detects no
// installed agent and refuses init, so these composition tests have nothing
// to run against there. The fixture CLIs are POSIX shell scripts as well.

package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/dependencytest"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
	"github.com/jbaruch/agentic-context-registry/internal/setupapp"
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
	for _, test := range []struct {
		name        string
		installed   []string
		projectFile string
		args        []string
	}{
		{name: "implicit selection combines project and installed agents", installed: []string{"claude"}, projectFile: "AGENTS.md"},
		{name: "explicit all selects installed agents in an empty project", installed: []string{"claude", "codex"}, args: []string{"--agent", "all"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			withInstalledAgents(t, test.installed...)
			project := t.TempDir()
			if test.projectFile != "" {
				if err := os.WriteFile(filepath.Join(project, test.projectFile), []byte("# Agents\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			args := append([]string{"init", "--project", project, "--freshness", "none", "--non-interactive"}, test.args...)
			stdout, stderr, exit := runInstalledAgents(t, args...)
			if exit != 0 || !strings.Contains(stdout, "Selected agents in agents.yaml with freshness none:\nclaude-code, codex\n") {
				t.Fatalf("init exit = %d, stdout = %q, stderr = %q", exit, stdout, stderr)
			}
		})
	}
}

// Accept the actual prompt defaults and install the package in a Git checkout
// so Grok has a native hook to write. A saved but unrealizable selection fails
// the install itself, even if the setup question looked correct.
func TestGrokFirstInstallDefaults(t *testing.T) {
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	const name = "example/defaults"
	for _, skills := range []bool{false, true} {
		metadata := "schemaVersion: 1\nname: " + name + "\nversion: 1.0.0\nsource:\n  repository: https://github.com/" + name + "\nartifacts:\n  hooks:\n    - id: start\n      event: session-start\n      path: hooks/start.sh\n"
		files := []journeyFile{{path: "hooks/start.sh", body: "#!/bin/sh\nexit 0\n", executable: true}}
		if skills {
			metadata += "  skills:\n    - id: guide\n      path: skills/guide\n"
			files = append(files, journeyFile{path: "skills/guide/SKILL.md", body: "---\nname: guide\ndescription: Project guide\n---\n"})
		}
		pkg := newJourneyPackageFrom(t, name, "1.0.0", append(files, journeyFile{path: "agent-plugin.yaml", body: metadata}))
		remote := dependencytest.NewRemote()
		remote.Latest[pkg.source] = dependency.Release{ID: 1, Tag: pkg.tag}
		remote.Commits[pkg.source+"@refs/tags/"+pkg.tag] = pkg.commit
		remote.Archives[pkg.source+"@"+pkg.commit] = pkg.archive
		for mask := 1; mask < 8; mask++ {
			var commands, installed []string
			for i, agent := range []string{"claude-code", "cursor", "grok"} {
				if mask&(1<<i) != 0 {
					installed = append(installed, agent)
					commands = append(commands, []string{"claude", "cursor-agent", "grok"}[i])
				}
			}
			sources := []string{pkg.source}
			if mask == 7 {
				sources = append(sources, "./package")
			}
			for _, source := range sources {
				t.Run(fmt.Sprintf("%s/skills=%t/%s", strings.Join(installed, "+"), skills, source), func(t *testing.T) {
					root := t.TempDir()
					if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
						t.Fatalf("git init: %s: %v", out, err)
					}
					if source == "./package" {
						dir := filepath.Join(root, "package")
						if err := os.Mkdir(dir, 0755); err != nil {
							t.Fatal(err)
						}
						if err := dependency.ExtractPackageArchive(pkg.archive, dir); err != nil {
							t.Fatal(err)
						}
					}
					withInstalledAgents(t, commands...)
					run := func(answer string) (int, string) {
						var stderr bytes.Buffer
						prompt := setupapp.NewTerminalPrompter(strings.NewReader(answer), &stderr, true)
						app := setupapp.NewApplication(realizeapp.NewApplication(remote), prompt, setup.LocalHost())
						runner := cli.New(io.Discard, &stderr, app, cli.Build{Version: "test"})
						code := runner.Run(t.Context(), []string{"install", source, "--project", root, "--freshness", "none"})
						return code, stderr.String()
					}
					if skills && mask == 7 {
						if code, stderr := run(""); code != cli.ExitUsage || !strings.Contains(stderr, "setup cancelled") {
							t.Fatalf("cancelled setup exit %d: %s", code, stderr)
						}
						for _, path := range []string{dependency.ProjectFilename, dependency.LockFilename} {
							if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
								t.Fatalf("%s after cancellation: %v", path, err)
							}
						}
					}
					code, stderr := run("\n")
					if code != 0 {
						t.Fatalf("install exit %d: %s", code, stderr)
					}
					project, err := dependency.LoadProject(root)
					if err != nil {
						t.Fatal(err)
					}
					want := installed
					if skills && mask == 7 {
						want = []string{"claude-code", "cursor"}
						if !strings.Contains(stderr, "Grok would load the same package skill") || strings.Contains(stderr, "--agent claude-code --agent cursor --agent grok") {
							t.Fatalf("expected the skill conflict and a compatible suggestion: %s", stderr)
						}
					}
					if !slices.Equal(project.Agents, want) {
						t.Fatalf("saved agents %v, want %v", project.Agents, want)
					}
					if slices.Contains(want, "grok") && (runtime.GOOS == "darwin" || runtime.GOOS == "linux") {
						if _, err := os.Stat(filepath.Join(root, ".grok/hooks/acr.json")); err != nil {
							t.Fatalf("Grok hook: %v", err)
						}
					}
				})
			}
		}
	}
}
