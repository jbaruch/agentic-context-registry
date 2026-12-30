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

// Cleaning ".." after a symlink would select the link's own parent instead of
// the directory the caller named.
func TestRecoveryKeepsDotDotAfterSymlink(t *testing.T) {
	caller, other := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "target"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "marker"), []byte("selected project"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(other, "target"), filepath.Join(caller, "link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(caller)
	var command string
	app := ApplicationFunc(func(ctx context.Context, invocation Invocation) (Result, error) {
		command = RecoveryCommand(ctx, invocation.Command, nil)
		return Result{}, nil
	})
	var stderr bytes.Buffer
	if exit := New(io.Discard, &stderr, app, Build{}).Run(t.Context(), []string{"realize", "--project", "link/.."}); exit != ExitSuccess {
		t.Fatalf("exit %d: %s", exit, &stderr)
	}
	// Read through the path as ACR opens it; the shell's cd would clean "..".
	cmd := exec.Command("sh", "-c", "acr() { cat \"$3/marker\"; }\n"+command)
	cmd.Dir = t.TempDir()
	if output, err := cmd.CombinedOutput(); err != nil || string(output) != "selected project" {
		t.Fatalf("pasting %q returned %q, %v", command, output, err)
	}
}
