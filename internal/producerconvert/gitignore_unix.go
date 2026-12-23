//go:build !windows

package producerconvert

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

func runGitIgnoreQuery(root *os.Root, args ...string) ([]byte, error) {
	return runGitIgnoreQueryWithEnv(root, os.Environ(), args...)
}

func runGitIgnoreQueryWithEnv(root *os.Root, env []string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Bind Git to this checkout without running fsmonitor or fetching objects.
	// An expanded sparse index is expected. Leave other diagnostics enabled.
	cmd := exec.CommandContext(ctx, "git", append([]string{"--git-dir=.git", "--work-tree=.", "-c", "core.fsmonitor=", "-c", "advice.sparseIndexExpanded=false"}, args...)...)
	cmd.Dir = root.Name()
	cmd.Env = append(slices.DeleteFunc(env, func(entry string) bool {
		// GIT_CONFIG redirects only "git config", not Git's ignore evaluation.
		return strings.HasPrefix(entry, "GIT_CONFIG=")
	}), "GIT_NO_LAZY_FETCH=1", "GIT_OPTIONAL_LOCKS=0",
		"GIT_LITERAL_PATHSPECS=0", "GIT_GLOB_PATHSPECS=0", "GIT_NOGLOB_PATHSPECS=0", "GIT_ICASE_PATHSPECS=0")
	command := args[0]
	if command == "check-ignore" {
		cmd.Stdin = strings.NewReader(agentsLockFile + "\x00")
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); !errors.Is(err, syscall.ESRCH) {
			return err
		}
		return os.ErrProcessDone
	}
	// Own the output pipes so their deadline applies even if a child inherits
	// them or Git exits with status 1 (an ordinary result for some queries).
	deadline, _ := ctx.Deadline()
	var readers, writers [2]*os.File
	for i := range readers {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, fmt.Errorf("open Git %s output pipe: %w", command, err)
		}
		defer r.Close()
		defer w.Close()
		if err := r.SetReadDeadline(deadline); err != nil {
			return nil, fmt.Errorf("set Git %s output deadline: %w", command, err)
		}
		readers[i], writers[i] = r, w
	}
	cmd.Stdout, cmd.Stderr = writers[0], writers[1]
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start Git %s for .gitignore: %w", command, err)
	}
	pipeErr := errors.Join(writers[0].Close(), writers[1].Close())
	hasDiagnostic := false
	stderrDone := make(chan error, 1)
	go func() {
		n, err := io.Copy(io.Discard, readers[1])
		hasDiagnostic = n != 0
		stderrDone <- err
	}()
	output, readErr := io.ReadAll(io.LimitReader(readers[0], gitPatternFileLimit))
	overflow := len(output) >= gitPatternFileLimit
	var killErr error
	aborted := overflow || readErr != nil || pipeErr != nil
	if aborted {
		killErr = cmd.Cancel()
	}
	stderrErr := <-stderrDone
	if stderrErr != nil && !aborted {
		killErr = cmd.Cancel()
	}
	if errors.Is(killErr, os.ErrProcessDone) {
		killErr = nil
	}
	err := cmd.Wait()
	if overflow {
		return nil, errors.Join(diagnostic.WithAdvice(fmt.Errorf("Git %s output reached the 100 MiB limit", command), "reduce the ignore source before retrying"), killErr)
	}
	if ctx.Err() != nil || errors.Is(readErr, os.ErrDeadlineExceeded) || errors.Is(stderrErr, os.ErrDeadlineExceeded) {
		return nil, fmt.Errorf("%w: %w", diagnostic.WithAdvice(fmt.Errorf("Git %s timed out checking .gitignore", command), "check the checkout's configuration and index"), errors.Join(context.DeadlineExceeded, killErr))
	}
	if ioErr := errors.Join(pipeErr, readErr, stderrErr, killErr); ioErr != nil {
		return nil, fmt.Errorf("read Git %s output for .gitignore: %w", command, ioErr)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 1 && !hasDiagnostic {
		if command == "config" && len(output) == 0 {
			return nil, nil // No configured value.
		}
		if command == "check-ignore" {
			return output, nil // No positive match.
		}
	}
	if err != nil {
		return nil, fmt.Errorf("inspect Git %s for .gitignore (check the checkout's configuration and index): %w", command, err)
	}
	if hasDiagnostic {
		return nil, diagnostic.WithAdvice(fmt.Errorf("Git %s reported a diagnostic while checking .gitignore", command), "check the checkout's configuration and index")
	}
	return output, nil
}

func openGitIgnoreSource(root *os.Root, name string) (*os.File, error) {
	if root != nil {
		return openProducerFileNoFollow(root, name)
	}
	return os.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
