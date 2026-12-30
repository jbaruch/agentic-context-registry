//go:build unix

package agentexec

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
)

// StartGroup pins the process group ID until release. Both closures are safe
// to use during cancellation, including a late signal after release.
func StartGroup(anchor *exec.Cmd) (signal func() error, release func(), err error) {
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, nil, err
	}
	defer reader.Close()
	anchor.Stdin = reader
	anchor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := anchor.Start(); err != nil {
		writer.Close()
		return nil, nil, err
	}
	var mu sync.Mutex
	released := false
	signal = func() error {
		mu.Lock()
		defer mu.Unlock()
		if released || anchor.Process.Pid <= 1 {
			return os.ErrProcessDone
		}
		err := syscall.Kill(-anchor.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	release = func() {
		mu.Lock()
		defer mu.Unlock()
		released = true
		writer.Close()
		_ = anchor.Wait()
	}
	return signal, release, nil
}

func ownGroup(ctx context.Context, cmd *exec.Cmd) (*group, error) {
	anchor := exec.CommandContext(ctx, "/bin/cat")
	signal, release, err := StartGroup(anchor)
	if err != nil {
		return nil, errors.Join(ErrStart, err)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: anchor.Process.Pid}
	cmd.Cancel = sync.OnceValue(signal)
	return &group{cmd.Cancel, release}, nil
}
