//go:build darwin || linux

package agentexec

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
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
			}, OwnGroup)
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

// Simulate a native hook launcher that creates a session and exits before its
// worker. The inherited descriptor proves the worker's lifetime without PID polling.
func TestMain(m *testing.M) {
	if len(os.Args) == 2 && os.Args[1] == "hook-session-fixture" {
		work := exec.Command("/bin/cat")
		work.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		work.Stdin = os.NewFile(3, "control")
		work.Stdout = os.Stdout
		work.ExtraFiles = []*os.File{os.NewFile(4, "lifetime")}
		if err := work.Start(); err != nil {
			os.Exit(2)
		}
		fmt.Fprintln(os.Stdout, "ready")
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestReparentedHookSession(t *testing.T) {
	for _, cancelOnReady := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		control, hold, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		life, child, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "hook-session-fixture")
		cmd.ExtraFiles = []*os.File{control, child}
		err = Run(ctx, cmd, func(stdout io.Reader) error {
			b := bufio.NewReader(stdout)
			line, err := b.ReadString('\n')
			if err != nil || line != "ready\n" {
				return fmt.Errorf("hook readiness: %q %v", line, err)
			}

			child.Close()
			if cancelOnReady {
				cancel()
			}
			_, err = io.Copy(io.Discard, b)
			return err
		}, OwnGroup)
		cancel()
		if !cancelOnReady && err != nil || cancelOnReady && (!errors.Is(err, context.Canceled) || errors.Is(err, ErrCleanup)) {
			t.Errorf("cancel=%v: %v", cancelOnReady, err)
		}
		if err = life.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, err = life.Read(make([]byte, 1)); err != io.EOF {
			t.Errorf("cancel=%v: hook session survived return: %v", cancelOnReady, err)
		}
		hold.Close()
		control.Close()
		life.Close()
		child.Close()
	}
}
