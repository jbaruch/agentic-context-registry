//go:build !windows

package publish

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// gitPipeDrainBound is how long a publish or validate Git command may keep
// waiting on pipes after cancellation or after Git itself has exited. A
// core.fsmonitor helper can inherit those pipes and outlive Git; WaitDelay
// closes them instead of blocking in Command.Output until the helper exits.
const gitPipeDrainBound = time.Second

func runGit(ctx context.Context, root string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// os/exec reaps Git before this drain ends and then stops calling Cancel.
	// The anchor stays unreaped, so a cancellation in that window still
	// signals the group Git joined and cannot name a reused pid.
	anchor, err := startGitGroupAnchor()
	if err != nil {
		return nil, err
	}
	defer anchor.release()
	commandArgs := append([]string{"--no-replace-objects", "-C", root}, args...)
	command := exec.CommandContext(ctx, "git", commandArgs...)
	// Git's diagnostics and warnings are matched as text, so pin their language.
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: anchor.command.Process.Pid}
	command.Cancel = func() error { return anchor.signal() }
	command.WaitDelay = gitPipeDrainBound
	stop := context.AfterFunc(ctx, func() { _ = anchor.signal() })
	defer stop()
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	return finishGitCommand(ctx, command, output, stderr.String(), err, args)
}

// gitGroupAnchorEnv and gitGroupAnchorArg identify the re-executed leader used
// only when cat is not on PATH. Both must match: an inherited environment
// variable or a normal CLI argument is not this process.
const (
	gitGroupAnchorEnv = "ACR_PUBLISH_GIT_ANCHOR"
	gitGroupAnchorArg = "--agentic-context-registry-git-group-anchor"
)

func init() {
	if os.Getenv(gitGroupAnchorEnv) != "1" || len(os.Args) != 2 || os.Args[1] != gitGroupAnchorArg {
		return
	}
	// Hold the group open until the parent closes stdin.
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// gitGroupAnchor is the leader of the process group for one Git command.
// Helpers that do not leave the group remain members after Git exits. release
// reaps the leader; signal refuses to run after that reap.
type gitGroupAnchor struct {
	command  *exec.Cmd
	writer   *os.File
	mu       sync.Mutex
	released bool
}

func startGitGroupAnchor() (*gitGroupAnchor, error) {
	// cat on PATH is the leader. A fixed path such as /bin/cat is absent on
	// some hosts that can still run acr. Re-executing this process for every
	// Git command is the leader only when cat cannot be resolved: that start
	// costs more than the pipe-drain bound under the race detector.
	var command *exec.Cmd
	if cat, err := exec.LookPath("cat"); err == nil {
		command = exec.Command(cat)
	} else {
		executable, err := os.Executable()
		if err != nil {
			return nil, err
		}
		command = exec.Command(executable, gitGroupAnchorArg)
		command.Env = []string{gitGroupAnchorEnv + "=1"}
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		reader.Close()
		writer.Close()
		return nil, err
	}
	command.Stdin = reader
	command.Stdout = null
	command.Stderr = null
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		reader.Close()
		writer.Close()
		null.Close()
		return nil, err
	}
	reader.Close()
	null.Close()
	return &gitGroupAnchor{command: command, writer: writer}, nil
}

func (anchor *gitGroupAnchor) signal() error {
	anchor.mu.Lock()
	defer anchor.mu.Unlock()
	if anchor.released {
		return os.ErrProcessDone
	}
	return signalOwnedGitGroup(anchor.command.Process)
}

func (anchor *gitGroupAnchor) release() {
	anchor.mu.Lock()
	anchor.released = true
	writer := anchor.writer
	command := anchor.command
	anchor.mu.Unlock()
	writer.Close()
	// The anchor's status is not the Git result. Cancellation kills it on purpose.
	_ = command.Wait()
}

// signalOwnedGitGroup signals the process group whose leader is process.
// Setpgid makes that process the leader, so the group id is its pid.
// Kill(-1) would signal every process the caller may signal, so a missing or
// implausible pid is refused instead of being negated.
func signalOwnedGitGroup(process *os.Process) error {
	if process == nil || process.Pid <= 1 {
		return os.ErrInvalid
	}
	err := syscall.Kill(-process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
