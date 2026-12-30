//go:build darwin || linux

package agentexec

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestOwnedGroup(t *testing.T) {
	parseErr := errors.New("reader rejected stream")
	for _, tc := range []struct {
		name, leader string
		want         error
	}{
		{"reader failure", "wait", parseErr},
		{"cancellation", "wait", context.Canceled},
		{"leader exits", "exit 0", nil},
		{"nonzero exit", "exit 3", ErrExit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			// The child holds stdout and the lifetime pipe until termination.
			// It announces readiness before the shell can exit.
			control, release, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer control.Close()
			defer release.Close()
			life, child, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer life.Close()
			defer child.Close()
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", `(echo ready; exec /bin/cat <&3) & read start <&4; `+tc.leader)
			gate, open, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer gate.Close()
			defer open.Close()
			cmd.ExtraFiles = []*os.File{control, gate, child}
			err = Run(ctx, cmd, func(r io.Reader) error {
				child.Close()
				b := bufio.NewReader(r)
				line, err := b.ReadString('\n')
				if err != nil || line != "ready\n" {
					return errors.New("child failed to announce readiness")
				}
				if _, err = open.WriteString("go\n"); err != nil {
					return err
				}
				switch tc.name {
				case "reader failure":
					return parseErr
				case "cancellation":
					cancel()
				}
				_, err = io.Copy(io.Discard, b)
				return err
			})
			if tc.want == parseErr && (errors.Is(err, ErrCleanup) || cmd.Cancel() != nil) {
				t.Fatalf("reader rejection did not retain a single successful stop: %v", err)
			}
			if !errors.Is(err, tc.want) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Fatalf("Run = %v, context = %v", err, ctx.Err())
			}
			if err := life.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := life.Read(make([]byte, 1)); err != io.EOF {
				t.Fatalf("child still holds lifetime pipe: %v", err)
			}
		})
	}
}

func TestCommandRequiresDeadline(t *testing.T) {
	ctx := context.Background()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "exit 0")
	err := Run(ctx, cmd, func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
	if err == nil || cmd.Process != nil {
		t.Fatalf("command without a deadline started: %v", err)
	}
}
