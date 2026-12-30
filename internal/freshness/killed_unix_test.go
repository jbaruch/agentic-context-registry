//go:build unix

package freshness

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestKilledHookKeepsSavedNotice(t *testing.T) {
	root := t.TempDir()
	hook := installTestHook(t, root, ".claude", PolicyInstall, "replay")
	child := filepath.Join(root, "acr")
	// Exceed the pipe buffer so that the hook blocks while it prints.
	if err := os.WriteFile(child, []byte("#!/bin/bash\nset -euo pipefail\nprintf 'restart_required: %0200000d' 7\n"), 0755); err != nil {
		t.Fatal(err)
	}
	start := func() (*exec.Cmd, *os.File) {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/bash", hook, "--policy", "install")
		cmd.Env = append(os.Environ(), "ACR_STATE_HOME="+filepath.Dir(hook), "ACR_BIN="+child)
		cmd.Stdout = writer
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		writer.Close()
		return cmd, reader
	}
	first, reader := start()
	reader.Close()
	if err := first.Wait(); err != nil {
		t.Fatal(err)
	}
	second, reader := start()
	defer reader.Close()
	if _, err := io.ReadFull(reader, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(-second.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := second.Wait(); err == nil {
		t.Fatal("the hook finished before it was killed")
	}
	if out := session(t, hook, "true", PolicyInstall); !strings.Contains(out, "restart_required: ") {
		t.Fatalf("the killed hook lost its notice: %.200s", out)
	}
}
