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
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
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
	if stderr.Failure != "" {
		return out, fmt.Errorf("%s: %w", stderr.Failure, agentexec.ErrAccount)
	}
	if detail != nil && err != nil && !errors.Is(err, errOrdinaryTurn) {
		return out, errors.Join(errRunnerPolicy, err, detail.err())
	}
	if err == nil || errors.Is(err, agentexec.ErrAccount) || errors.Is(err, errRepeatLimit) {
		return out, err
	}
	if detail := stderr.message(); detail != "" {
		err = fmt.Errorf("%w: %s", err, cleanNativeText(detail))
	}
	return out, err
}

// Preserve a bounded diagnostic on failure while scanning all stderr for account limits.
type evalStderr struct {
	agentexec.Stderr
	detail []byte
}

const maxStderrDetail = 4096

func (s *evalStderr) Write(p []byte) (int, error) {
	n := min(len(p), maxStderrDetail+1-len(s.detail))
	s.detail = append(s.detail, p[:n]...)
	return s.Stderr.Write(p)
}

func (s *evalStderr) message() string {
	if len(s.detail) <= maxStderrDetail {
		return string(s.detail)
	}
	// Drop the unfinished line so truncation cannot expose a partial credential.
	end := bytes.LastIndexByte(s.detail[:maxStderrDetail], '\n') + 1
	return string(s.detail[:end]) + "[truncated]"
}

var errRepeatLimit = errors.New("prompt exceeded its limit")

func nativePromptFailure(subtype, message string) error {
	var account agentexec.Stderr
	account.Write([]byte(subtype + " " + message))
	if account.Failure != "" {
		return agentexec.ErrAccount
	}
	const contextLimit = "Codex ran out of room in the model's context window. Start a new thread or clear earlier history before retrying."
	switch {
	case subtype == "error_max_turns":
		return fmt.Errorf("%w: maximum turns reached", errRepeatLimit)
	case strings.TrimSpace(message) == contextLimit:
		return fmt.Errorf("%w: %s", errRepeatLimit, contextLimit)
	}
	return fmt.Errorf("native CLI failure: %s", cleanNativeText(subtype+" "+message))
}

var nativeCredential = regexp.MustCompile(`(?i)` +
	`\b(?:sk-|xai-)[a-z0-9_.-]+` +
	`|\b(?:bearer|basic)\s+[^\s"',;]+` +
	`|\b(?:[a-z0-9_]*(?:api[_-]?key|token|password|secret)|authorization)["']?\s*[:=]\s*` +
	`(?:"[^"]*"|'[^']*'|(?:(?:bearer|basic)\s+)?[^\s,;&}]+)`)

func cleanNativeText(message string) string {
	for _, name := range []string{"CODEX_API_KEY", "XAI_API_KEY"} {
		if key := os.Getenv(name); key != "" {
			message = strings.ReplaceAll(message, key, "[redacted]")
		}
	}
	message = nativeCredential.ReplaceAllString(message, "[redacted]")
	return diagnostic.Escape(diagnostic.BoundedText(strings.TrimSpace(message)))
}

func accountDiagnostic(message string) bool {
	var stderr agentexec.Stderr
	stderr.Write([]byte(message))
	return stderr.Failure != ""
}
