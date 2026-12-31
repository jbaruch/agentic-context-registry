package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// A lock that outlived agents.yaml is an owner-fixable state: every command
// names what is missing, that nothing was written, and how to get it back.
func TestLostAgentsYAMLRefusesWithRestore(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "acr")
	if output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build acr binary: %v\n%s", err, output)
	}
	environment := environmentWith("ACR_STATE_HOME", t.TempDir())
	project := func(t *testing.T, tracked bool) string {
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		state := dependency.State{
			Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"codex"}, Dependencies: []dependency.Declaration{{Source: "github:owner/plugin", Requested: "latest"}}},
			Lock: dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion, Dependencies: []dependency.LockedDependency{{
				Source: "github:owner/plugin", Requested: "latest", Kind: dependency.ResolutionRelease, ReleaseID: 5, Tag: "v1.0.0",
				Commit: strings.Repeat("1", 40), PackageVersion: "1.0.0", ContentHash: "sha256:" + strings.Repeat("3", 64),
			}}},
		}
		if err := dependency.WriteState(root, state); err != nil {
			t.Fatal(err)
		}
		if tracked {
			for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "state"}} {
				if output, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, output)
				}
			}
		}
		if err := os.Remove(filepath.Join(root, dependency.ProjectFilename)); err != nil {
			t.Fatal(err)
		}
		return root
	}
	for _, tracked := range []bool{true, false} {
		root := project(t, tracked)
		lock, err := os.ReadFile(filepath.Join(root, dependency.LockFilename))
		if err != nil {
			t.Fatal(err)
		}
		next := "Restore agents.yaml from backup.\n"
		if tracked {
			next = "To restore it, run\n" + cli.GitCommand(root, "restore", "--source=HEAD", "--", dependency.ProjectFilename) + "\n"
		}
		for _, args := range [][]string{{"install"}, {"check"}, {"list"}, {"init", "--agent", "codex", "--non-interactive"}, {"realize"}, {"update"}, {"outdated"}, {"uninstall", "github:example/complete-plugin"}} {
			_, stderr, code := runACR(t, binary, append(args, "--project", root), environment)
			want := "acr " + args[0] + ": agents.yaml is missing beside .agents/registry.lock. Nothing was written.\n" + next
			if code != cli.ExitOperational || !strings.HasSuffix(stderr, want) {
				t.Errorf("tracked=%v %v exit %d, stderr %q, want suffix %q", tracked, args, code, stderr, want)
			}
		}
		if after, err := os.ReadFile(filepath.Join(root, dependency.LockFilename)); err != nil || !bytes.Equal(after, lock) {
			t.Fatalf("a refusal changed the lock: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, dependency.ProjectFilename)); !os.IsNotExist(err) {
			t.Fatalf("a refusal wrote agents.yaml: %v", err)
		}
	}
}
