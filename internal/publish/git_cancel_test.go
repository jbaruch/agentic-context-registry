package publish

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestPublishGitPipeHelper is the held-pipe helper started by the Git shim.
// A normal test run leaves it idle. The shim sets the environment and re-executes
// this test binary so the helper can leave the Git process group on demand.
func TestPublishGitPipeHelper(t *testing.T) {
	mode := os.Getenv("ACR_PUBLISH_HELPER_MODE")
	if mode == "" {
		return
	}
	if err := holdPublishGitPipes(mode); err != nil {
		os.Exit(2)
	}
}

func holdPublishGitPipes(mode string) error {
	life, err := os.OpenFile(os.Getenv("ACR_PUBLISH_HELPER_LIFE"), os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer life.Close()
	report := func(err error) error {
		fmt.Fprintf(life, "ERR %v\n", err)
		return err
	}
	if mode == "escape" {
		if _, err := syscall.Setsid(); err != nil {
			return report(err)
		}
	}
	// SIGHUP from an exiting shell must not count as owned-group cleanup.
	signal.Ignore(syscall.SIGHUP)
	hold, err := os.Open(os.Getenv("ACR_PUBLISH_HELPER_HOLD"))
	if err != nil {
		return report(err)
	}
	defer hold.Close()
	if parent := os.Getenv("ACR_PUBLISH_HELPER_PARENT"); parent != "" {
		// READY means the Git leader has been reaped. A zombie still accepts
		// signal 0, so this waits through os/exec's Wait, not only exit.
		pid, err := strconv.Atoi(parent)
		if err != nil || pid <= 1 {
			return report(fmt.Errorf("invalid parent %q", parent))
		}
		deadline := time.Now().Add(5 * time.Second)
		for {
			err := syscall.Kill(pid, 0)
			if errors.Is(err, syscall.ESRCH) {
				break
			}
			if time.Now().After(deadline) {
				return report(fmt.Errorf("parent %d did not exit", pid))
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	if _, err := fmt.Fprintf(life, "READY %d\n", os.Getpid()); err != nil {
		return err
	}
	// EOF releases the helper. PING answers while the pipes stay open, so a
	// test can observe that cancellation has not finished.
	reader := bufio.NewReader(hold)
	for {
		line, err := reader.ReadString('\n')
		if strings.TrimSpace(line) == "PING" {
			if _, writeErr := fmt.Fprintf(life, "STILL %d\n", os.Getpid()); writeErr != nil {
				return writeErr
			}
		}
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return err
		}
	}
}

func TestGitGroupAnchorLeader(t *testing.T) {
	ps, err := exec.LookPath("ps")
	if err != nil {
		t.Fatal(err)
	}
	t.Run("cat on PATH", func(t *testing.T) {
		// A stand-in ahead of the system cat proves the leader is resolved
		// from PATH rather than a fixed location.
		bin := t.TempDir()
		cat := filepath.Join(bin, "cat")
		script := "#!/bin/sh\nwhile IFS= read -r _; do :; done\n"
		if err := os.WriteFile(cat, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		anchor := startAnchorForTest(t)
		if anchor.command.Path != cat || anchor.command.Env != nil {
			t.Fatalf("anchor path = %q env = %#v, want %q and the parent environment", anchor.command.Path, anchor.command.Env, cat)
		}
		assertAnchorLeader(t, ps, anchor, cat)
	})
	t.Run("current executable", func(t *testing.T) {
		t.Setenv("PATH", t.TempDir())
		executable, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		anchor := startAnchorForTest(t)
		if anchor.command.Path != executable || len(anchor.command.Args) != 2 || anchor.command.Args[1] != gitGroupAnchorArg {
			t.Fatalf("anchor = path %q args %#v", anchor.command.Path, anchor.command.Args)
		}
		if len(anchor.command.Env) != 1 || anchor.command.Env[0] != gitGroupAnchorEnv+"=1" {
			t.Fatalf("anchor env = %#v", anchor.command.Env)
		}
		assertAnchorLeader(t, ps, anchor, gitGroupAnchorArg)
	})
}

func startAnchorForTest(t *testing.T) *gitGroupAnchor {
	t.Helper()
	anchor, err := startGitGroupAnchor()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if anchor.command.ProcessState != nil || anchor.command.Process == nil {
			return
		}
		_ = anchor.command.Process.Kill()
		_, _ = anchor.command.Process.Wait()
	})
	return anchor
}

func assertAnchorLeader(t *testing.T, ps string, anchor *gitGroupAnchor, commandText string) {
	t.Helper()
	pid := anchor.command.Process.Pid
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		t.Fatal(err)
	}
	if pgid != pid || pid <= 1 {
		t.Fatalf("anchor pid %d pgid %d, want a group leader other than pid 1", pid, pgid)
	}
	commandLine, err := exec.Command(ps, "-ww", "-p", strconv.Itoa(pid), "-o", "args=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	if !strings.Contains(string(commandLine), commandText) {
		t.Fatalf("anchor command = %q, want it to contain %q", commandLine, commandText)
	}
	anchor.release()
	if anchor.command.ProcessState == nil || !anchor.command.ProcessState.Success() {
		t.Fatalf("anchor status = %v", anchor.command.ProcessState)
	}
	if processAlive(pid) {
		t.Fatalf("anchor %d was not reaped", pid)
	}
}

func TestGitCancellationBoundsHeldPipes(t *testing.T) {
	for _, test := range []struct {
		name     string
		mode     string
		deadline bool
	}{
		{name: "owned helper", mode: "owned"},
		{name: "escaped helper", mode: "escape"},
		{name: "deadline", mode: "owned", deadline: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			lifePath, holdPath, life, guard, _ := heldPipeFixtures(t)
			writePublishGitShim(t, test.mode, lifePath, holdPath)
			unrelated := startUnrelatedProcess(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			readyLimit := 5 * time.Second
			if test.deadline {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(context.Background(), 3*time.Second)
				defer stop()
				readyLimit = 2 * time.Second
			}
			done := make(chan error, 1)
			go func() {
				_, err := runGit(ctx, root, "status", "--porcelain=v1")
				done <- err
			}()
			pid := readHelperReady(t, life, done, readyLimit)
			t.Cleanup(func() {
				if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					t.Error(err)
				}
			})
			if err := guard.Close(); err != nil {
				t.Fatal(err)
			}
			if !test.deadline {
				cancel()
			}
			wait := 3 * gitPipeDrainBound
			if test.deadline {
				wait = 4 * time.Second
			}
			var err error
			select {
			case err = <-done:
			case <-time.After(wait):
				t.Fatal("Git command did not return after cancellation")
			}
			want := context.Canceled
			if test.deadline {
				want = context.DeadlineExceeded
			}
			if err != want || errors.Is(err, exec.ErrWaitDelay) {
				t.Fatalf("git error = %v, want %v", err, want)
			}
			if test.mode == "escape" {
				if !processAlive(pid) {
					t.Fatalf("escaped helper %d was signaled", pid)
				}
			} else {
				requireHelperReleased(t, life)
			}
			if !processAlive(unrelated) {
				t.Fatalf("unrelated process %d was signaled", unrelated)
			}
		})
	}
}

func TestGitSuccessPreservesOutputWhenEscapedHelperHoldsPipes(t *testing.T) {
	root := t.TempDir()
	lifePath, holdPath, life, guard, _ := heldPipeFixtures(t)
	writePublishGitShim(t, "success", lifePath, holdPath)
	unrelated := startUnrelatedProcess(t)
	finished := make(chan error, 1)
	var inside bool
	go func() {
		var err error
		inside, err = commandGitSource{}.Worktree(context.Background(), root)
		finished <- err
	}()
	var err error
	select {
	case err = <-finished:
	case <-time.After(2 * gitPipeDrainBound):
		t.Fatal("Git command did not return within the pipe drain bound")
	}
	// The shim exits before the helper finishes starting, so readiness can
	// follow the bounded return. The held pipe is what keeps the wait open.
	pid := readHelperReady(t, life, nil, 5*time.Second)
	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Error(err)
		}
	})
	if err := guard.Close(); err != nil {
		t.Fatal(err)
	}
	if err != nil || !inside || errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("Worktree() = (%t, %v), want a successful worktree", inside, err)
	}
	if !processAlive(pid) {
		t.Fatalf("escaped helper %d is not still holding its pipe", pid)
	}
	if !processAlive(unrelated) {
		t.Fatalf("unrelated process %d was signaled", unrelated)
	}
}

func TestGitCancellationAfterLeaderExit(t *testing.T) {
	for _, test := range []struct {
		name  string
		mode  string
		owned bool
	}{
		{name: "owned helper", mode: "owned-exit", owned: true},
		{name: "escaped helper", mode: "escape-exit"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			lifePath, holdPath, life, guard, hold := heldPipeFixtures(t)
			writePublishGitShim(t, test.mode, lifePath, holdPath)
			unrelated := startUnrelatedProcess(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := commandGitSource{}.Worktree(ctx, root)
				done <- err
			}()
			pid := readHelperReady(t, life, done, 5*time.Second)
			t.Cleanup(func() {
				if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
					t.Error(err)
				}
			})
			if err := guard.Close(); err != nil {
				t.Fatal(err)
			}
			cancel()
			if !test.owned {
				// The helper answers while it still holds the pipes. A return
				// before that answer means cancellation did not wait for them.
				if _, err := fmt.Fprintf(hold, "PING\n"); err != nil {
					t.Fatal(err)
				}
				still := readHelperLine(t, life, done, gitPipeDrainBound)
				if strings.TrimSpace(still) != fmt.Sprintf("STILL %d", pid) {
					t.Fatalf("helper signal = %q", still)
				}
				select {
				case err := <-done:
					t.Fatalf("escaped helper cancellation returned %v while the helper still held the pipes", err)
				default:
				}
				if !processAlive(pid) {
					t.Fatalf("escaped helper %d was signaled", pid)
				}
				if err := hold.Close(); err != nil {
					t.Fatal(err)
				}
			}
			var err error
			select {
			case err = <-done:
			case <-time.After(gitPipeDrainBound):
				t.Fatal("Git command did not return after post-exit cancellation")
			}
			if err != context.Canceled || errors.Is(err, exec.ErrWaitDelay) {
				t.Fatalf("Worktree() error = %v, want context.Canceled", err)
			}
			if test.owned {
				requireHelperReleased(t, life)
			}
			if !processAlive(unrelated) {
				t.Fatalf("unrelated process %d was signaled", unrelated)
			}
		})
	}
}

func TestFinishGitCommandClassifiesProcessResults(t *testing.T) {
	success := exec.Command("/bin/sh", "-c", "exit 0")
	if err := success.Run(); err != nil {
		t.Fatal(err)
	}
	failed := exec.Command("/bin/sh", "-c", "exit 3")
	if err := failed.Run(); err == nil {
		t.Fatal("failing fixture exited 0")
	}
	genuine := exec.Command("/bin/sh", "-c", "exit 2")
	genuineErr := genuine.Run()
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	args := []string{"rev-parse", "--is-inside-work-tree"}
	output := []byte("true\n")

	got, err := finishGitCommand(context.Background(), success, output, "", nil, args)
	if err != nil || string(got) != string(output) {
		t.Fatalf("clean exit = %q, %v", got, err)
	}
	got, err = finishGitCommand(context.Background(), success, output, "", exec.ErrWaitDelay, args)
	if err != nil || string(got) != string(output) || errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("successful drain = %q, %v, want the complete stdout", got, err)
	}
	for _, test := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{name: "canceled", ctx: canceled, want: context.Canceled},
		{name: "deadline", ctx: expired, want: context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := finishGitCommand(test.ctx, success, output, "", exec.ErrWaitDelay, args)
			var failure *gitError
			if err != test.want || errors.As(err, &failure) || errors.Is(err, exec.ErrWaitDelay) {
				t.Fatalf("finishGitCommand() = %v, want %v", err, test.want)
			}
			got, err := finishGitCommand(test.ctx, success, output, "", nil, args)
			if got != nil || err != test.want || errors.As(err, &failure) {
				t.Fatalf("closed pipes = %q, %v, want %v", got, err, test.want)
			}
		})
	}
	_, err = finishGitCommand(context.Background(), genuine, nil, "fatal: synthetic git failure", genuineErr, []string{"status"})
	var failure *gitError
	if err == context.Canceled || !errors.As(err, &failure) || failure.exitCode != 2 || failure.diagnostic != "fatal: synthetic git failure" || errors.Is(err, exec.ErrWaitDelay) {
		t.Fatalf("genuine exit = %v, want exit 2", err)
	}
	_, err = finishGitCommand(context.Background(), failed, []byte("partial"), "", exec.ErrWaitDelay, []string{"cat-file", "blob", "abc"})
	if !errors.As(err, &failure) || failure.exitCode != -1 || failure.diagnostic != exec.ErrWaitDelay.Error() || strings.Contains(failure.diagnostic, "incomplete") || strings.Contains(failure.diagnostic, "fsmonitor") {
		t.Fatalf("nonzero exit = %v, want the ordinary WaitDelay error", err)
	}
	access := gitAccessError(context.Background(), "read Git blob", err)
	var refusal *Error
	if !errors.As(access, &refusal) || refusal.Code != CodeGitAccess || !strings.Contains(access.Error(), "fsck") || !strings.Contains(access.Error(), "integrity") || strings.Contains(access.Error(), "incomplete") || strings.Contains(access.Error(), "fsmonitor") {
		t.Fatalf("gitAccessError() = %v, want ordinary integrity advice", access)
	}
	identity := gitCommandFailure(context.Background(), "resolve Git HEAD", "publish from a committed package repository", err)
	if !errors.As(identity, &refusal) || refusal.Code != CodeGitAccess || !strings.Contains(identity.Error(), "committed package repository") || strings.Contains(identity.Error(), "incomplete") || strings.Contains(identity.Error(), "fsmonitor") {
		t.Fatalf("identity failure = %v, want ordinary Git failure advice", identity)
	}
	_, err = finishGitCommand(context.Background(), nil, []byte("x"), "", exec.ErrWaitDelay, args)
	if !errors.As(err, &failure) || failure.diagnostic != exec.ErrWaitDelay.Error() || strings.Contains(err.Error(), "incomplete") || strings.Contains(err.Error(), "fsmonitor") {
		t.Fatalf("missing process = %v, want the ordinary WaitDelay error", err)
	}
}

func TestGitFailureStaysStructuredWithoutCancellation(t *testing.T) {
	root := t.TempDir()
	writePublishGitShim(t, "fail", "", "")
	_, err := runGit(context.Background(), root, "status")
	var failure *gitError
	if err == context.Canceled || err == context.DeadlineExceeded || !errors.As(err, &failure) || failure.exitCode != 2 || !strings.Contains(failure.diagnostic, "synthetic git failure") || strings.Contains(failure.diagnostic, "incomplete") || strings.Contains(failure.diagnostic, "fsmonitor") {
		t.Fatalf("git error = %v, want exit 2 synthetic failure", err)
	}
	_, listingErr := packageListing(context.Background(), root, commandGitSource{})
	var refusal *Error
	if !errors.As(listingErr, &refusal) || refusal.Code != CodeGitAccess || errors.Is(listingErr, context.Canceled) {
		t.Fatalf("packageListing() = %v, want git_access_failed", listingErr)
	}
}

func TestResolveIdentityPreservesCancellation(t *testing.T) {
	t.Parallel()
	commit := strings.Repeat("b", 40)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer stop()
	for _, test := range []struct {
		name string
		ctx  context.Context
		git  fakeGitSource
	}{
		{name: "clean", ctx: canceled, git: fakeGitSource{cleanErr: context.Canceled}},
		{name: "head", ctx: canceled, git: fakeGitSource{clean: true, headErr: context.Canceled}},
		{name: "tags", ctx: canceled, git: fakeGitSource{clean: true, head: commit, tagsErr: context.Canceled}},
		{name: "deadline", ctx: expired, git: fakeGitSource{cleanErr: context.DeadlineExceeded}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			_, err := resolveIdentity(test.ctx, ".", "1.2.3", &test.git)
			var refusal *Error
			if err != test.ctx.Err() || errors.As(err, &refusal) {
				t.Fatalf("resolveIdentity() = %v, want %v", err, test.ctx.Err())
			}
		})
	}
}

func TestSignalOwnedGitGroupRefusesUnownedPids(t *testing.T) {
	for _, process := range []*os.Process{nil, {Pid: -1}, {Pid: 0}, {Pid: 1}} {
		if err := signalOwnedGitGroup(process); !errors.Is(err, os.ErrInvalid) {
			t.Fatalf("signalOwnedGitGroup(%v) = %v, want invalid pid", process, err)
		}
	}
}

func heldPipeFixtures(t *testing.T) (lifePath, holdPath string, life, guard, hold *os.File) {
	t.Helper()
	dir := t.TempDir()
	lifePath = filepath.Join(dir, "life")
	holdPath = filepath.Join(dir, "hold")
	for _, path := range []string{lifePath, holdPath} {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A writer on the hold keeps the helper blocked without feeding it data.
	hold, err := os.OpenFile(holdPath, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { hold.Close() })
	// The guard writer stays open until the caller has the helper pid, so the
	// first read cannot observe EOF from an early close.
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
	return lifePath, holdPath, life, guard, hold
}

func writePublishGitShim(t *testing.T, mode, lifePath, holdPath string) {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	shimDir := t.TempDir()
	var script string
	switch mode {
	case "fail":
		script = "#!/bin/bash\nset -euo pipefail\nprintf 'fatal: synthetic git failure\\n' >&2\nexit 2\n"
	case "success":
		// The helper inherits stdout, leaves the process group, and writes nothing there.
		script = fmt.Sprintf("#!/bin/bash\nset -euo pipefail\ntrap '' HUP\nprintf 'true\\n'\nexport ACR_PUBLISH_HELPER_MODE=escape\nexport ACR_PUBLISH_HELPER_LIFE=%s\nexport ACR_PUBLISH_HELPER_HOLD=%s\n%s -test.run=^TestPublishGitPipeHelper$ &\nexit 0\n",
			strconv.Quote(lifePath), strconv.Quote(holdPath), strconv.Quote(bin))
	case "owned-exit", "escape-exit":
		helperMode := "owned"
		if mode == "escape-exit" {
			helperMode = "escape"
		}
		// The leader exits while the helper still holds the inherited pipes.
		// The helper reports ready only after that leader has been reaped.
		script = fmt.Sprintf("#!/bin/bash\nset -euo pipefail\ntrap '' HUP\nprintf 'true\\n'\nexport ACR_PUBLISH_HELPER_MODE=%s\nexport ACR_PUBLISH_HELPER_PARENT=$$\nexport ACR_PUBLISH_HELPER_LIFE=%s\nexport ACR_PUBLISH_HELPER_HOLD=%s\n%s -test.run=^TestPublishGitPipeHelper$ &\nexit 0\n",
			strconv.Quote(helperMode), strconv.Quote(lifePath), strconv.Quote(holdPath), strconv.Quote(bin))
	default:
		script = fmt.Sprintf("#!/bin/bash\nset -euo pipefail\nexport ACR_PUBLISH_HELPER_MODE=%s\nexport ACR_PUBLISH_HELPER_LIFE=%s\nexport ACR_PUBLISH_HELPER_HOLD=%s\n%s -test.run=^TestPublishGitPipeHelper$ &\nwait\n",
			strconv.Quote(mode), strconv.Quote(lifePath), strconv.Quote(holdPath), strconv.Quote(bin))
	}
	if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func startUnrelatedProcess(t *testing.T) int {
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

func readHelperReady(t *testing.T, life *os.File, done <-chan error, limit time.Duration) int {
	t.Helper()
	line := readHelperLine(t, life, done, limit)
	fields := strings.Fields(line)
	if len(fields) != 2 || fields[0] != "READY" {
		t.Fatalf("helper readiness = %q", line)
	}
	pid, err := strconv.Atoi(fields[1])
	if err != nil || pid <= 1 {
		t.Fatalf("helper pid = %q", line)
	}
	return pid
}

func readHelperLine(t *testing.T, life *os.File, done <-chan error, limit time.Duration) string {
	t.Helper()
	ready := make(chan string, 1)
	go func() {
		line, err := bufio.NewReader(life).ReadString('\n')
		if err != nil {
			ready <- "ERR " + err.Error()
			return
		}
		ready <- line
	}()
	select {
	case line := <-ready:
		if strings.HasPrefix(line, "ERR ") {
			t.Fatalf("helper: %s", strings.TrimPrefix(line, "ERR "))
		}
		return line
	case err := <-done:
		t.Fatalf("Git returned before the helper was ready: %v", err)
	case <-time.After(limit):
		t.Fatal("helper did not respond")
	}
	return ""
}

// requireHelperReleased waits until the helper closes its lifetime descriptor.
// The hold pipe stays open, so EOF is process death rather than a finished read.
func requireHelperReleased(t *testing.T, life *os.File) {
	t.Helper()
	released := make(chan struct{})
	go func() {
		defer close(released)
		_, _ = io.Copy(io.Discard, life)
	}()
	select {
	case <-released:
	case <-time.After(gitPipeDrainBound):
		t.Fatal("owned helper did not release its pipe")
	}
}

func processAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}
