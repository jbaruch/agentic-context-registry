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

// Run starts a CommandContext constructed with ctx. read must consume stdout
// to EOF or return an error. Its error takes precedence over a failed exit.
func Run(ctx context.Context, cmd *exec.Cmd, read func(io.Reader) error, group func(*exec.Cmd) (stop func() error, release func(), err error)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var stopGroup func() error
	if group != nil {
		stop, release, err := group(cmd)
		if err != nil {
			return err
		}
		defer release()
		stopGroup = stop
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
	stop := context.AfterFunc(ctx, func() { stdout.Close() })
	defer stop()
	drained := make(chan struct{})
	var waited chan error
	if stopGroup != nil {
		// A helper can inherit stdout and keep the reader waiting after its
		// parent exits. The group's separate leader stays pinned through cleanup.
		waited = make(chan error, 1)
		go func() {
			err := cmd.Wait()
			if cleanupErr := stopGroup(); cleanupErr != nil {
				stdout.Close()
				err = errors.Join(err, cleanupErr)
			}
			waited <- err
			select {
			case <-drained:
			case <-time.After(cmd.WaitDelay):
				stdout.Close()
			}
		}()
	}
	readErr := read(stdout)
	close(drained)
	if ctx.Err() != nil {
		readErr = ctx.Err()
	}
	if readErr != nil {
		if stopGroup != nil {
			readErr = errors.Join(readErr, stopGroup())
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
		return errors.Join(readErr, ErrCleanup)
	}
	if readErr != nil {
		return readErr
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil {
		return ErrExit
	}
	return nil
}
