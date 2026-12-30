//go:build darwin || linux

package eval

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
)

func isolatedEnv(dir string) []string {
	tmp := filepath.Join(dir, ".tmp")
	return []string{"HOME=" + tmp, "TMPDIR=" + tmp, "PATH=" + os.Getenv("PATH"), "LANG=en_US.UTF-8"}
}

func evalVersion(ctx context.Context, executable, template, name string) (string, error) {
	probe, err := os.MkdirTemp(filepath.Dir(template), "probe-*")
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(filepath.Join(probe, ".tmp"), 0700); err != nil {
		return "", err
	}
	if alias := filepath.Base(executable); name == "" && slices.Contains([]string{"cursor", "agent", "antigravity"}, alias) {
		exe, args := scratchCommand(probe, executable, []string{"--help"})
		help, err := agentexec.Capture(ctx, probe, exe, isolatedEnv(probe), 1<<20, args...)
		if alias == "antigravity" {
			if err != nil || !bytes.Contains(help, []byte("--input-format")) || !bytes.Contains(help, []byte("--no-server")) {
				return "", failure("eval_runner_unavailable", "Install agy or verify that antigravity --help lists the headless CLI options.")
			}
		} else if err != nil || !bytes.Contains(help, []byte("Start the Cursor Agent")) {
			return "", failure("eval_runner_unavailable", "Install cursor-agent or verify that agent --help identifies Cursor Agent.")
		}
	}
	exe, args := scratchCommand(probe, executable, []string{"--version"})
	data, err := agentexec.Capture(ctx, probe, exe, isolatedEnv(probe), 1024, args...)
	fields := strings.Fields(string(data))
	if name == "" && err == nil && len(fields) == 1 && agentexec.ReportedModel.MatchString(fields[0]) {
		return fields[0], nil
	}
	if err != nil || len(fields) < 2 || fields[0] != name || !agentexec.ReportedModel.MatchString(fields[1]) {
		return "", failure("eval_runner_unavailable", "Check %s --version and host sandbox availability.", filepath.Base(executable))
	}
	return fields[1], nil
}

func runIsolated(ctx context.Context, executable string, in invocation, args, env []string, read func(io.Reader) (invocationResult, error)) (invocationResult, error) {
	return runIsolatedInput(ctx, executable, in, in.dir, args, env, bytes.NewReader(in.prompt), nil, read)
}

func runIsolatedInput(ctx context.Context, executable string, in invocation, cwd string, args, env []string, stdin io.Reader, detail *nativeDiagnostic, read func(io.Reader) (invocationResult, error)) (invocationResult, error) {
	timeout, limit := 10*time.Minute, maxFileBytes
	if in.role == judge {
		timeout, limit = 5*time.Minute, 2<<20
	}
	if !filepath.IsAbs(executable) || !filepath.IsAbs(in.dir) || len(in.prompt) == 0 || len(in.prompt) > limit || in.role != judge && in.role != solve {
		return invocationResult{}, errors.New("supply absolute paths and a bounded nonempty solve or judge prompt")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if err := os.MkdirAll(filepath.Join(in.dir, ".tmp"), 0700); err != nil {
		return invocationResult{}, errors.Join(errWorkspace, err)
	}
	if in.role == solve {
		if _, err := gitOutput(ctx, in.dir, "init", "--quiet", "--template="); err != nil {
			return invocationResult{}, errors.Join(errWorkspace, err)
		}
	}
	exe, args := scratchCommand(in.dir, executable, args)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = cwd, append(isolatedEnv(in.dir), env...), stdin
	var stderr evalStderr
	cmd.Stderr = &stderr
	if detail != nil {
		cmd.Stderr = io.MultiWriter(&stderr, detail)
	}
	var out invocationResult
	err := agentexec.Run(ctx, cmd, func(stdout io.Reader) error {
		var err error
		out, err = read(stdout)
		return err
	})
	if ctx.Err() != nil || errors.Is(err, agentexec.ErrCleanup) {
		return out, err
	}
	if stderr.account {
		return out, agentexec.ErrAccount
	}
	if stderr.Failure != "" {
		return out, fmt.Errorf("%s: %w", stderr.Failure, agentexec.ErrAccount)
	}
	if detail != nil && err != nil && !errors.Is(err, errOrdinaryTurn) {
		return out, errors.Join(errRunnerPolicy, err, detail.err())
	}
	return out, err
}

// Provider errors can span writes. Keep only enough text to match a split code.
type evalStderr struct {
	agentexec.Stderr
	tail    string
	account bool
}

func (s *evalStderr) Write(p []byte) (int, error) {
	if !s.account {
		message := s.tail + string(p)
		s.account = accountDiagnostic(message)
		s.tail = strings.Clone(message[max(0, len(message)-32):])
	}
	return s.Stderr.Write(p)
}

func accountDiagnostic(message string) bool {
	var diagnostic agentexec.Stderr
	diagnostic.Write([]byte(message))
	if diagnostic.Failure != "" {
		return true
	}
	message = strings.ToLower(message)
	for _, term := range []string{"usage limit", "usage_limit", "authentication_failed", "quota_exceeded", "insufficient_quota", "rate limit exceeded", "rate limit reached", "rate_limit", "billing_error", "invalid_api_key", "invalid api key", "authentication_error", "too many requests", "insufficient credits", "credit balance", "401 unauthorized", "403 forbidden", "429 too many"} {
		if strings.Contains(message, term) {
			return true
		}
	}
	return false
}
