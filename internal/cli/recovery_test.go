//go:build darwin || linux

package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRecoveryAfterInvokingDirectoryIsRemoved(t *testing.T) {
	// Give the CLI its own working directory so removing it cannot affect other tests.
	if i := slices.Index(os.Args, "--recovery-fixture"); i < 0 {
		caller := t.TempDir()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "--", "--recovery-fixture", caller)
		cmd.Dir = caller
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("recovery fixture: %v\n%s", err, out)
		}
		return
	}
	caller := os.Args[len(os.Args)-1]
	project := t.TempDir()
	paste := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "marker"), []byte("selected project"), 0o600); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(caller, project)
	if err != nil {
		t.Fatal(err)
	}
	var command string
	app := ApplicationFunc(func(ctx context.Context, invocation Invocation) (Result, error) {
		if err := os.Remove(caller); err != nil {
			t.Fatal(err)
		}
		command = RecoveryCommand(ctx, invocation.Command, nil)
		return Result{}, nil
	})
	var stderr bytes.Buffer
	if exit := New(io.Discard, &stderr, app, Build{}).Run(t.Context(), []string{"realize", "--project", relative}); exit != ExitSuccess {
		t.Fatalf("exit %d: %s", exit, &stderr)
	}
	// Give the paste directory a different parent so ../project cannot work by accident.
	cmd := exec.Command("sh", "-c", "acr() { cd \"$3\" && cat marker; }\n"+command)
	cmd.Dir = filepath.Join(paste, "elsewhere")
	if err := os.Mkdir(cmd.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if output, err := cmd.CombinedOutput(); err != nil || string(output) != "selected project" {
		t.Fatalf("pasting %q returned %q, %v", command, output, err)
	}
}

func TestSetupRecoveryUsesSelectedProject(t *testing.T) {
	project := t.TempDir()
	t.Chdir(t.TempDir())
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	child := filepath.Join(project, "child")
	if err := os.Mkdir(child, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(child, "alias"); err != nil {
		t.Fatal(err)
	}
	app := ApplicationFunc(func(ctx context.Context, in Invocation) (Result, error) {
		if in.ProjectDirectory != "alias/.." {
			t.Errorf("dispatched to %q, want alias/..", in.ProjectDirectory)
		}
		want := "acr " + string(in.Command) + " --project '" + cwd + "/alias/..'"
		if got := RecoveryCommand(ctx, in.Command, nil); got != want {
			t.Errorf("got %q, want %q", got, want)
		}
		return Result{}, nil
	})
	for _, command := range []string{"check", "init", "install"} {
		var stderr bytes.Buffer
		if exit := New(io.Discard, &stderr, app, Build{}).Run(t.Context(), []string{command, "--project", "alias/.."}); exit != ExitSuccess {
			t.Fatalf("%s exit %d: %s", command, exit, &stderr)
		}
	}
	var stderr bytes.Buffer
	New(io.Discard, &stderr, app, Build{}).Run(t.Context(), []string{"migrate", "tessl", "--agent", "codex", "--project", "alias/../future"})
	if !strings.Contains(stderr.String(), "acr init --agent NAME --project '"+cwd+"/alias/../future'") {
		t.Fatalf("missing project advice: %s", &stderr)
	}
}
