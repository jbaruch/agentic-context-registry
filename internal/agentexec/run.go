// Package agentexec runs a native agent CLI and hands its stdout to a reader.
package agentexec

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// ErrExited reports that the agent CLI exited unsuccessfully after its output was read.
var ErrExited = errors.New("agent CLI exited unsuccessfully")

// Command describes one agent CLI invocation.
type Command struct {
	// Name labels the agent in diagnostics, such as "Claude Code".
	Name  string
	Path  string
	Args  []string
	Dir   string
	Stdin io.Reader
}

// Run starts the command and passes its stdout to read. A read error cancels
// the process and is returned in preference to its exit status. Context
// cancellation is returned as the context error.
func Run(ctx context.Context, c Command, read func(io.Reader) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	cmd.Dir = c.Dir
	cmd.Stdin = c.Stdin
	cmd.WaitDelay = time.Second
	// Own the pipe so cancellation also interrupts reads if a descendant holds stdout.
	stdout, writer, err := os.Pipe()
	if err != nil {
		return diagnostic.WithAdvice(errors.New("cannot open "+c.Name+" output pipe"), "check available file descriptors")
	}
	defer stdout.Close()
	stop := context.AfterFunc(ctx, func() { stdout.Close() })
	defer stop()
	cmd.Stdout = writer
	err = cmd.Start()
	writer.Close()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return diagnostic.WithAdvice(errors.New("cannot start "+c.Name), "check the native installation")
	}
	err = read(stdout)
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		cancel()
	}
	waitErr := cmd.Wait()
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if waitErr != nil {
		return ErrExited
	}
	return nil
}
