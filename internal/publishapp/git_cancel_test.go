package publishapp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
)

func TestValidateAndPublishCancelOwnedGitHelper(t *testing.T) {
	for _, test := range []struct {
		command cli.Command
		code    string
	}{
		{command: cli.CommandValidate, code: "operation_failed"},
		{command: cli.CommandPublish, code: "publish_failed"},
	} {
		t.Run(string(test.command), func(t *testing.T) {
			root := t.TempDir()
			lifePath, holdPath, life, guard := publishAppPipeFixtures(t)
			writePublishAppGitShim(t, lifePath, holdPath)
			requireBystanderResponsive := startPublishAppBystander(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			app := newApplication(NewService(publish.NewBuilder("test"), nil), cli.UnavailableApplication{})
			done := make(chan error, 1)
			go func() {
				_, err := app.Execute(ctx, cli.Invocation{
					Command: test.command, ProjectDirectory: root, DryRun: true,
					ValidationPath: root, PublicationPath: root,
				})
				done <- err
			}()
			pid := readPublishAppHelper(t, life, done)
			t.Cleanup(func() {
				if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					t.Error(err)
				}
			})
			if err := guard.Close(); err != nil {
				t.Fatal(err)
			}
			cancel()
			err := <-done
			var failure *cli.Error
			if !errors.As(err, &failure) || failure.Code != test.code || failure.Cause != context.Canceled || errors.Is(err, exec.ErrWaitDelay) {
				t.Fatalf("%s error = %#v, want %s caused by context.Canceled", test.command, err, test.code)
			}
			requirePublishAppHelperReleased(t, life)
			requireBystanderResponsive()
		})
	}
}

func publishAppPipeFixtures(t *testing.T) (lifePath, holdPath string, life, guard *os.File) {
	t.Helper()
	dir := t.TempDir()
	lifePath = filepath.Join(dir, "life")
	holdPath = filepath.Join(dir, "hold")
	for _, path := range []string{lifePath, holdPath} {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	hold, err := os.OpenFile(holdPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hold.Close() })
	guard, err = os.OpenFile(lifePath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	life, err = os.Open(lifePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		life.Close()
		guard.Close()
	})
	return lifePath, holdPath, life, guard
}

func writePublishAppGitShim(t *testing.T, lifePath, holdPath string) {
	t.Helper()
	shimDir := t.TempDir()
	// fd 3 stays open across exec, so the lifetime fifo closes only when this process dies.
	script := fmt.Sprintf("#!/bin/bash\nset -euo pipefail\n(\ntrap '' HUP\nexec 3>%s\nprintf 'READY %%s\\n' \"$(/bin/sh -c 'echo \"$PPID\"')\" >&3\nexec 0<%s\nexec /bin/cat\n) &\nwait\n",
		strconv.Quote(lifePath), strconv.Quote(holdPath))
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// startPublishAppBystander starts an echo process in its own process group and
// returns a check that it still answers. The test holds both pipes, so the
// process lives until cleanup closes its stdin. A killed child keeps its pid
// and accepts signal 0 until Wait, but it cannot echo.
func startPublishAppBystander(t *testing.T) func() {
	t.Helper()
	command := exec.Command("/bin/cat")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stdin.Close()
		command.Wait()
	})
	pid := command.Process.Pid
	replies := bufio.NewReader(stdout)
	return func() {
		t.Helper()
		if _, err := io.WriteString(stdin, "alive\n"); err != nil {
			t.Fatalf("unrelated process %d was signaled: %v", pid, err)
		}
		if reply, err := replies.ReadString('\n'); err != nil || reply != "alive\n" {
			t.Fatalf("unrelated process %d was signaled: reply %q, %v", pid, reply, err)
		}
	}
}

func readPublishAppHelper(t *testing.T, life *os.File, done <-chan error) int {
	t.Helper()
	ready := make(chan string, 1)
	go func() {
		line, err := bufio.NewReader(life).ReadString('\n')
		if err != nil {
			ready <- err.Error()
			return
		}
		ready <- line
	}()
	select {
	case line := <-ready:
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != "READY" {
			t.Fatalf("helper readiness = %q", line)
		}
		pid, err := strconv.Atoi(fields[1])
		if err != nil || pid <= 1 {
			t.Fatalf("helper pid = %q", line)
		}
		return pid
	case err := <-done:
		t.Fatalf("command returned before the helper was ready: %v", err)
	}
	return 0
}

func requirePublishAppHelperReleased(t *testing.T, life *os.File) {
	t.Helper()
	released := make(chan struct{})
	go func() {
		defer close(released)
		_, _ = io.Copy(io.Discard, life)
	}()
	<-released
}
