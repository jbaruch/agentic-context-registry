//go:build !windows

package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

func TestBuiltRealizeStopsStalledGitInspection(t *testing.T) {
	binary := journeyBuiltBinary(t)
	for _, test := range []struct {
		name   string
		signal os.Signal
		final  bool
	}{
		{name: "interrupt", signal: os.Interrupt},
		{name: "hangup", signal: syscall.SIGHUP},
		{name: "final interrupt", signal: os.Interrupt, final: true},
		{name: "final Git failure", final: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := newJourneyProject(t, nil)
			if test.final {
				source := t.TempDir()
				pkg := newJourneyPackage(t, "local/example", "1.0.0")
				if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
					t.Fatal(err)
				}

				runDocsGit(t, project.root, "init", "-q")
				writeProjectText(t, project.root, gitExcludePath, "keep-*.local\n")
				project.runBinary(binary, 0, "install", "file:"+source, "--agent", "cursor", "--freshness", "none", "--non-interactive", "--lock-only")
				runDocsGit(t, project.root, "add", "--", "agents.yaml")
				if _, err := os.Stat(project.path(".cursor/skills/acr__local__example__advocate/SKILL.md")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("fixture must require a generated output write: %v", err)
				}

			} else {
				state := dependency.State{
					Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: []string{"cursor"}},
					Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
				}
				if err := dependency.WriteState(project.root, state); err != nil {
					t.Fatal(err)
				}
				runDocsGit(t, project.root, "init", "-q")
				runDocsGit(t, project.root, "add", "--", "agents.yaml")
			}
			before := project.snapshot()
			git, err := exec.LookPath("git")
			if err != nil {
				t.Fatal(err)
			}
			bin := t.TempDir()
			shim := `#!/bin/bash
set -euo pipefail
if [[ " $* " == *" ls-files "* ]]; then
    exec "$ACR_TEST_GIT_HOLDER"
fi
exec "$ACR_TEST_REAL_GIT" "$@"
`
			if test.final {
				shim = `#!/bin/bash
set -euo pipefail
# The same receipt inspection runs earlier without the project claim.
if [[ "${1-}" == -C && "${7-}" == ls-files && "${10-}" == ":(icase,literal).agents/.acr-applied.json" && -f "$2/.agents/.acr-transactions/.lock" ]]; then
    if [[ -n "${ACR_TEST_GIT_HOLDER-}" ]]; then
        exec "$ACR_TEST_GIT_HOLDER"
    fi
    printf 'synthetic corrupt index: inspect index before retry\n' >&2
    exit 23
fi
exec "$ACR_TEST_REAL_GIT" "$@"
`
			}
			if err := os.WriteFile(filepath.Join(bin, "git"), []byte(shim), 0755); err != nil {
				t.Fatal(err)
			}
			holder := filepath.Join(bin, "hold-git")
			command := exec.CommandContext(t.Context(), binary, "realize", "--project", project.root)
			command.Env = append(command.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"ACR_TEST_REAL_GIT="+git, "ACR_TEST_GIT_HOLDER=")
			if test.signal != nil {
				command.Env = append(command.Env, "ACR_TEST_GIT_HOLDER="+holder)
				err, output := interruptGitInspection(t, command, holder, test.signal)
				want := []string{"blocked Git inspection reads", "context canceled"}
				if test.final {
					want = append(want, "inspect tracked receipt spellings")
				}
				assertGitInspectionCLIError(t, err, output, want...)
			} else {
				output, err := command.CombinedOutput()
				assertGitInspectionCLIError(t, err, string(output), "inspect tracked receipt spellings",
					"verify the Git worktree", "exit status 23", "inspect the index before retry")
				if bytes.Contains(output, []byte("synthetic corrupt index")) || bytes.Contains(output, []byte("blocked Git inspection reads")) {
					t.Fatalf("ordinary Git failure exposed raw stderr or was treated as a pipe stall: %s", output)
				}
			}
			project.assertUnchanged(before, "stalled realization")
		})
	}
}

func assertGitInspectionCLIError(t *testing.T, err error, output string, want ...string) {
	t.Helper()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
		t.Errorf("realize = %v, want exit 1: %s", err, output)
	}
	for _, fragment := range append(want, "git ls-files", "retry") {
		if !strings.Contains(output, fragment) {
			t.Errorf("realize diagnostic %q is missing %q", output, fragment)
		}
	}
	if strings.Contains(output, "WaitDelay expired") {
		t.Errorf("expected signal or ordinary Git failure, got a pipe deadline: %s", output)
	}
}

func newGitInspectionHolder(t *testing.T, holder string) (hold, guard, lifetime *os.File) {
	t.Helper()
	holdPath, lifePath := holder+".hold", holder+".lifetime"
	for _, path := range []string{holdPath, lifePath} {
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	open := func(path string, flag int) *os.File {
		f, err := os.OpenFile(path, flag, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := f.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
				t.Error(err)
			}
		})
		return f
	}
	// The owner is the only hold writer. Its exit releases the holder.
	hold = open(holdPath, os.O_RDWR)
	// Keep the read side from seeing EOF before the helper opens its end.
	guard = open(lifePath, os.O_RDWR)
	lifetime = open(lifePath, os.O_RDONLY)
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := `#!/bin/bash
set -euo pipefail
# Hold both Git pipes open without writing test runner output to them.
# The lifetime FIFO carries readiness and holder diagnostics.
ACR_TEST_GIT_HOLD_BASE="$0" exec '` + strings.ReplaceAll(binary, "'", `'\''`) + `' -test.run='^TestGitInspectionHolderProcess$' 3>&1 4>&2 >/dev/null 2>&1
`
	if err := os.WriteFile(holder, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return hold, guard, lifetime
}

func TestGitInspectionHolderProcess(t *testing.T) {
	base := os.Getenv("ACR_TEST_GIT_HOLD_BASE")
	if base == "" {
		return
	}
	// Open the lifetime endpoint without needing a surviving owner, so it
	// can carry holder failures as well as READY and EOF.
	life, err := os.OpenFile(base+".lifetime", os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open holder lifetime: %v", err)
	}
	defer life.Close()
	fail := func(err error) {
		if _, writeErr := fmt.Fprintln(life, err); writeErr != nil {
			t.Errorf("report holder failure on lifetime FIFO: %v", writeErr)
		}
		t.Fatal(err)
	}
	// A blocking open would wait forever if the owner had already exited.
	// Switch the same read-only descriptor to blocking for the read so a
	// live owner's empty FIFO waits in the kernel, including on Darwin.
	hold, err := syscall.Open(base+".hold", syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		fail(fmt.Errorf("open holder hold FIFO: %w", err))
	}
	defer syscall.Close(hold)
	if err := syscall.SetNonblock(hold, false); err != nil {
		fail(fmt.Errorf("make holder hold FIFO blocking: %w", err))
	}
	if _, err := fmt.Fprintln(life, "READY"); err != nil {
		t.Fatalf("publish holder readiness: %v", err)
	}
	var data [1]byte
	for {
		n, err := syscall.Read(hold, data[:])
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if err != nil {
			fail(fmt.Errorf("read holder hold FIFO: %w", err))
		}
		if n != 0 {
			fail(fmt.Errorf("unexpected holder hold data: %q", data[0]))
		}
		return // EOF is the only normal release.
	}
}

// Git does not inherit arbitrary descriptors from ACR. Use private FIFOs for
// readiness and lifetime so a helper can prove it is holding and has stopped
// independently of the Git and CLI output pipes.
func interruptGitInspection(t *testing.T, command *exec.Cmd, holder string, signal os.Signal) (error, string) {
	t.Helper()
	hold, guard, lifetime := newGitInspectionHolder(t, holder)
	outputFile, err := os.CreateTemp(filepath.Dir(holder), "acr-output-")
	if err != nil {
		t.Fatal(err)
	}
	defer outputFile.Close()
	command.Stdout, command.Stderr = outputFile, outputFile
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	output := func() string {
		t.Helper()
		content, err := os.ReadFile(outputFile.Name())
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	var waitErr error
	exited := make(chan struct{})
	go func() {
		waitErr = command.Wait()
		close(exited)
	}()
	defer func() {
		select {
		case <-exited:
		default:
			if err := command.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Error(err)
			}
			<-exited
		}
	}()

	events := make(chan error, 2)
	go func() {
		defer close(events)
		reader := bufio.NewReader(lifetime)
		if line, err := reader.ReadString('\n'); err != nil || line != "READY\n" {
			events <- fmt.Errorf("helper readiness = %q, %v, want READY", line, err)
			return
		}
		events <- nil
		if line, err := reader.ReadString('\n'); line != "" || !errors.Is(err, io.EOF) {
			events <- fmt.Errorf("helper lifetime = %q, %v, want EOF", line, err)
			return
		}
		events <- nil
	}()
	defer func() {
		// Release only after the verdict, including on failure. Removing the
		// names prevents a late start from reopening either FIFO.
		if err := errors.Join(os.Remove(holder+".lifetime"), os.Remove(holder+".hold")); err != nil {
			t.Error(err)
		}
		if err := hold.Close(); err != nil {
			t.Error(err)
		}
		if err := guard.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
			t.Error(err)
		}
		for range events {
		}
	}()

	// The Go test runner bounds missing events.
	select {
	case err := <-events:
		if err != nil {
			t.Fatal(err)
		}
	case <-exited:
		t.Fatalf("realize exited before Git helper readiness: %v: %s", waitErr, output())
	}
	if err := guard.Close(); err != nil {
		t.Fatal(err)
	}
	if err := command.Process.Signal(signal); err != nil {
		t.Fatalf("send %v after Git helper readiness: %v", signal, err)
	}
	<-exited
	if err := <-events; err != nil {
		t.Fatalf("Git helper did not stop after %v while the hold was unreleased: %v\nrealize: %v: %s", signal, err, waitErr, output())
	}
	return waitErr, output()
}
