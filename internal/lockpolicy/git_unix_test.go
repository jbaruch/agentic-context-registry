//go:build unix

package lockpolicy

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestPolicyInspectionDisablesFilesystemMonitor(t *testing.T) {
	root := gitProject(t)
	writeFile(t, root, "tracked", "x")
	runGit(t, root, "add", "tracked")
	writeFile(t, root, "monitor", "#!/bin/sh\nset -eu\ntouch ran\n")
	if err := os.Chmod(filepath.Join(root, "monitor"), 0755); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "config", "core.fsmonitor", "./monitor")
	for _, policy := range []string{"install", "none"} {
		assertNoNotices(t, execute(t, root, cli.CommandInit, policy))
		if _, err := os.Stat(filepath.Join(root, "ran")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s executed the configured monitor: %v", policy, err)
		}
	}
}

func TestPolicyInspectionBoundsBlockedIgnoreRead(t *testing.T) {
	root := gitProject(t)
	if err := syscall.Mkfifo(filepath.Join(root, ".gitignore"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, err := conflicts(ctx, root, "none", false)
	if !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
		t.Fatalf("expected Git inspection deadline before caller deadline, got %v (%v)", err, ctx.Err())
	}
}
