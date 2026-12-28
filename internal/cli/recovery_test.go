//go:build darwin || linux

package cli

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestRecoveryAfterInvokingDirectoryIsRemoved(t *testing.T) {
	caller := t.TempDir()
	project := t.TempDir()
	paste := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "marker"), []byte("selected project"), 0o600); err != nil {
		t.Fatal(err)
	}
	relative, err := filepath.Rel(caller, project)
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(caller)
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
