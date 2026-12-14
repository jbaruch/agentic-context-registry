package main

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

const (
	testerReverifyClosedStdin = "ACR_TESTER_REVERIFY_CLOSED_STDIN"
	testerReverifySource      = "github:tester/nonterminal"
)

func TestTesterReverifyBuiltBinaryRejectsClosedAndDevNullStdin(t *testing.T) {
	if os.Getenv(testerReverifyClosedStdin) == "1" {
		separator := -1
		for index, argument := range os.Args {
			if argument == "--" {
				separator = index
				break
			}
		}
		if separator < 0 || separator+1 >= len(os.Args) {
			t.Fatal("closed-stdin helper has no target command")
		}
		if err := syscall.Close(0); err != nil {
			t.Fatalf("close stdin: %v", err)
		}
		if err := syscall.Exec(os.Args[separator+1], os.Args[separator+1:], os.Environ()); err != nil {
			t.Fatalf("exec target with closed stdin: %v", err)
		}
	}

	binary := journeyBuiltBinary(t)
	tests := []struct {
		name  string
		flags []string
		run   func(*testing.T, string, string, []string) (string, string, int)
	}{
		{name: "fd 0 closed", run: testerReverifyRunClosedStdin},
		{name: "fd 0 opened as dev null", run: testerReverifyRunDevNullStdin},
		{name: "piped answer", run: func(t *testing.T, binary, state string, args []string) (string, string, int) {
			return hostileRunBinary(t, binary, state, strings.NewReader("hold\n"), args...)
		}},
		{name: "JSON suppresses prompt", flags: []string{"--json"}, run: func(t *testing.T, binary, state string, args []string) (string, string, int) {
			return hostileRunBinary(t, binary, state, strings.NewReader("hold\n"), args...)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := testerReverifyLatestProject(t)
			projectBefore := snapshotProjectTree(t, root)
			args := append([]string{"install", testerReverifySource + "@v0.5.0", "--project", root}, test.flags...)
			stdout, stderr, exitCode := test.run(t, binary, t.TempDir(), args)

			if exitCode != cli.ExitUsage || stdout != "" {
				t.Fatalf("exit = %d, stdout = %q, stderr = %q", exitCode, stdout, stderr)
			}
			if containsTesterReverifyQuestion(stdout) || containsTesterReverifyQuestion(stderr) {
				t.Fatalf("non-terminal stdin printed a question: stdout=%q stderr=%q", stdout, stderr)
			}
			message := stderr
			if len(test.flags) != 0 {
				failure := journeyError(t, stderr)
				if failure["code"] != "downgrade_choice_required" {
					t.Fatalf("JSON downgrade refusal = %q", stderr)
				}
				message, _ = failure["message"].(string)
			}
			if !strings.Contains(message, `rollback from the locked "v1.0.0"`) ||
				!strings.Contains(message, "--hold") || !strings.Contains(message, "--pin") {
				t.Fatalf("typed downgrade refusal = %q", stderr)
			}
			assertTreeUnchanged(t, projectBefore, root, "non-interactive downgrade refusal")
		})
	}
}

func testerReverifyRunClosedStdin(t *testing.T, binary, stateHome string, args []string) (string, string, int) {
	t.Helper()
	commandArgs := append([]string{"-test.run=^TestTesterReverifyBuiltBinaryRejectsClosedAndDevNullStdin$", "--", binary}, args...)
	command := exec.Command(os.Args[0], commandArgs...)
	command.Env = append(environmentWith("ACR_STATE_HOME", stateHome), testerReverifyClosedStdin+"=1")
	return hostileRunCommand(t, command)
}

func testerReverifyRunDevNullStdin(t *testing.T, binary, stateHome string, args []string) (string, string, int) {
	t.Helper()
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	command := exec.Command(binary, args...)
	command.Stdin = devNull
	command.Env = environmentWith("ACR_STATE_HOME", stateHome)
	return hostileRunCommand(t, command)
}

func testerReverifyLatestProject(t *testing.T) string {
	t.Helper()
	return testerReverifyProject(t, "latest")
}

func testerReverifyProject(t *testing.T, requested string) string {
	t.Helper()
	root := t.TempDir()
	state := dependency.State{
		Project: dependency.Project{
			SchemaVersion: dependency.CurrentSchemaVersion,
			Agents:        []string{"codex"},
			Freshness:     "outdated",
			Dependencies:  []dependency.Declaration{{Source: testerReverifySource, Requested: requested}},
		},
		Lock: dependency.Lockfile{
			SchemaVersion: dependency.CurrentSchemaVersion,
			Dependencies: []dependency.LockedDependency{{
				Source: testerReverifySource, Requested: requested, Kind: dependency.ResolutionRelease,
				ReleaseID: 1, Tag: "v1.0.0", Commit: strings.Repeat("a", 40), PackageVersion: "1.0.0",
				ContentHash: "sha256:" + strings.Repeat("b", 64),
			}},
		},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	return root
}

func containsTesterReverifyQuestion(output string) bool {
	for _, text := range []string{
		"Which agents should this project realize context for?",
		"What should ACR do at session start?",
		"Record it as:",
		"Answer with a number or a name:",
	} {
		if strings.Contains(output, text) {
			return true
		}
	}
	return false
}
