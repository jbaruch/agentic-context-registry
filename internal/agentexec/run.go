// Package agentexec runs native agent processes and owns their output pipe.
package agentexec

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"
)

var (
	ErrPipe    = errors.New("cannot open agent output pipe")
	ErrStart   = errors.New("cannot start agent")
	ErrExit    = errors.New("agent exited unsuccessfully")
	ErrCleanup = errors.New("cannot stop agent process group")
)

type group struct {
	started func(int) error
	stop    func() error
	finish  func() error
	release func()
}

// Run starts a CommandContext constructed with ctx. read must consume stdout
// to EOF or return an error. An incomplete stream at EOF retains the native exit status.
func Run(ctx context.Context, cmd *exec.Cmd, read func(io.Reader) error, prepare func(*exec.Cmd) (*group, error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var owned *group
	if prepare != nil {
		var err error
		owned, err = prepare(cmd)
		if err != nil {
			return err
		}
		defer owned.release()
	}
	stdout, writer, err := os.Pipe()
	if err != nil {
		return ErrPipe
	}
	defer stdout.Close()
	cmd.Stdout = writer
	cmd.WaitDelay = time.Second
	if err := cmd.Start(); err != nil {
		writer.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrStart
	}
	writer.Close()
	if owned != nil {
		if err := owned.started(cmd.Process.Pid); err != nil {
			stopErr := owned.stop()
			_ = cmd.Wait()
			return errors.Join(ErrCleanup, err, stopErr, owned.finish())
		}
	}
	stop := context.AfterFunc(ctx, func() { stdout.Close() })
	defer stop()
	drained := make(chan struct{})
	var waited chan error
	if owned != nil {
		// A helper can inherit stdout and keep the reader waiting after its
		// parent exits. The group's separate leader stays pinned through cleanup.
		waited = make(chan error, 1)
		go func() {
			err := cmd.Wait()
			if cleanupErr := owned.finish(); cleanupErr != nil {
				stdout.Close()
				err = errors.Join(err, cleanupErr)
			}
			select {
			case <-drained:
			case <-time.After(cmd.WaitDelay):
				stdout.Close()
				err = errors.Join(err, ErrCleanup)
			}
			waited <- err
		}()
	}
	readErr := read(stdout)
	close(drained)
	if ctx.Err() != nil {
		readErr = ctx.Err()
	}
	rejected := readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF)
	if rejected {
		if owned != nil {
			readErr = errors.Join(readErr, owned.stop())
		} else {
			_ = cmd.Process.Kill() // Wait below collects the exit, including an already exited process.
		}
	}
	var waitErr error
	if waited == nil {
		waitErr = cmd.Wait()
	} else {
		waitErr = <-waited
	}
	if errors.Is(waitErr, ErrCleanup) {
		return errors.Join(readErr, waitErr)
	}
	if rejected {
		return readErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil && !(readErr == nil && errors.Is(waitErr, exec.ErrWaitDelay)) {
		return errors.Join(ErrExit, waitErr)
	}
	return readErr
}
