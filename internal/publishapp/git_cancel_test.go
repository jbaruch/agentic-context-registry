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
	"time"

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
			unrelated := startPublishAppBystander(t)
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
			stopped := time.Now()
			cancel()
			var err error
			select {
			case err = <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("command did not return after cancellation")
			}
			if time.Since(stopped) >= time.Second {
				t.Fatalf("%s cancellation took %s", test.command, time.Since(stopped))
			}
			var failure *cli.Error
			if !errors.As(err, &failure) || failure.Code != test.code || failure.Cause != context.Canceled || errors.Is(err, exec.ErrWaitDelay) {
				t.Fatalf("%s error = %#v, want %s caused by context.Canceled", test.command, err, test.code)
			}
			if !publishAppHelperClosed(life) {
				t.Fatalf("owned helper %d survived %s cancellation", pid, test.command)
			}
			if syscall.Kill(unrelated, 0) != nil {
				t.Fatalf("unrelated process %d was signaled", unrelated)
			}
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
	script := fmt.Sprintf("#!/bin/bash\nset -euo pipefail\n(\ntrap '' HUP\nprintf 'READY %%s\\n' \"$(/bin/sh -c 'echo \"$PPID\"')\" > %s\nexec 0<%s\nexec /bin/cat\n) &\nwait\n",
		strconv.Quote(lifePath), strconv.Quote(holdPath))
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func startPublishAppBystander(t *testing.T) int {
	t.Helper()
	command := exec.Command("/bin/sleep", "30")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			t.Error(err)
		}
		command.Wait()
	})
	return command.Process.Pid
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
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not become ready")
	}
	return 0
}

func publishAppHelperClosed(life *os.File) bool {
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		_, _ = io.Copy(io.Discard, life)
	}()
	select {
	case <-closed:
		return true
	case <-time.After(200 * time.Millisecond):
		return false
	}
}
