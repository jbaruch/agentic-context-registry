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
	stop    func() error
	release func()
}

// Run starts a CommandContext constructed with ctx. read must consume stdout
// to EOF or return an error. An incomplete stream at EOF retains the native exit status.
func Run(ctx context.Context, cmd *exec.Cmd, read func(io.Reader) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, ok := ctx.Deadline(); !ok {
		return errors.New("native command requires a deadline")
	}
	owned, err := ownGroup(ctx, cmd)
	if err != nil {
		return err
	}
	defer owned.release()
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
	waited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if stopErr := owned.stop(); stopErr != nil && !errors.Is(stopErr, os.ErrProcessDone) {
			err = errors.Join(err, ErrCleanup, stopErr)
		}
		select {
		case <-drained:
		case <-time.After(cmd.WaitDelay):
			stdout.Close()
			err = errors.Join(err, ErrCleanup)
		}
		waited <- err
	}()
	readErr := read(stdout)
	close(drained)
	if ctx.Err() != nil {
		readErr = ctx.Err()
	}
	rejected := readErr != nil && !errors.Is(readErr, io.ErrUnexpectedEOF)
	if rejected {
		readErr = errors.Join(readErr, owned.stop())
	}
	waitErr := <-waited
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
