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
	"runtime"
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
	env := isolatedEnv(probe)
	if name == "Claude Code" {
		env = append(os.Environ(), env...)
	}
	data, err := agentexec.Capture(ctx, probe, exe, env, 1024, args...)
	version := strings.TrimSpace(string(data))
	switch name {
	case "Claude Code":
		version = strings.TrimSuffix(version, " (Claude Code)")
		name = ""
	case "GitHub Copilot CLI":
		value, ok := strings.CutPrefix(version, name+" ")
		if ok {
			version, name = strings.TrimSuffix(value, "."), ""
		}
	}
	fields := strings.Fields(version)
	if name == "" && err == nil && len(fields) == 1 && agentexec.SafeIdentifier(fields[0]) {
		return fields[0], nil
	}
	if err != nil || len(fields) < 2 || fields[0] != name || !agentexec.SafeIdentifier(fields[1]) {
		return "", failure("eval_runner_unavailable", "Check %s --version and host sandbox availability.", filepath.Base(executable))
	}
	if name == "codex-cli" {
		// Starting the CLI alone does not exercise its nested command sandbox.
		if err := os.WriteFile(filepath.Join(probe, "SKILL.md"), []byte("probe"), 0600); err != nil {
			return "", err
		}
		exe, args := scratchCommand(probe, executable, []string{"sandbox", "-P", "eval", "-c", codexNetwork, "-c", codexSolverReads, "--", "/bin/cat", "SKILL.md"})
		data, err := agentexec.Capture(ctx, probe, exe, append(env, "CODEX_HOME="+filepath.Join(probe, ".tmp")), 5, args...)
		if err != nil || string(data) != "probe" {
			return "", failure("eval_runner_unavailable", "Codex sandbox could not read SKILL.md inside ACR’s sandbox. Choose another runner or host.")
		}
	}
	return fields[1], nil
}

func runIsolated(ctx context.Context, executable string, in invocation, args, env []string, read func(io.Reader) (invocationResult, error)) (invocationResult, error) {
	return runIsolatedInput(ctx, executable, in, in.dir, args, env, bytes.NewReader(in.prompt), in.role == solve, read)
}

func runIsolatedInput(ctx context.Context, executable string, in invocation, cwd string, args, env []string, stdin io.Reader, gitRoot bool, read func(io.Reader) (invocationResult, error)) (invocationResult, error) {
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
	if gitRoot {
		if _, err := gitOutput(ctx, in.dir, "init", "--quiet", "--template="); err != nil {
			return invocationResult{}, errors.Join(errWorkspace, err)
		}
	}
	exe, args := scratchCommand(in.dir, executable, args)
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Dir, cmd.Env, cmd.Stdin = cwd, append(isolatedEnv(in.dir), env...), stdin
	var stderr evalStderr
	cmd.Stderr = &stderr
	var out invocationResult
	err := agentexec.Run(ctx, cmd, func(stdout io.Reader) error {
		var err error
		out, err = read(stdout)
		return err
	})
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, agentexec.ErrCleanup) {
		return out, err
	}
	if stderr.Failure != "" {
		return out, fmt.Errorf("%s: %w", stderr.Failure, agentexec.ErrAccount)
	}
	if in.role == judge && errors.Is(err, io.ErrUnexpectedEOF) {
		err = errors.Join(errVerdict, err)
	}
	if ctx.Err() != nil || errors.Is(err, agentexec.ErrAccount) || errors.Is(err, agentexec.ErrPromptLimit) {
		return out, err
	}
	if detail := stderr.message(); detail != "" {
		err = fmt.Errorf("%w: %s", err, agentexec.CleanDiagnostic(detail))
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

// Keep native approvals and inherited restrictions inside the OS file-write boundary.
func scratchCommand(dir, exe string, args []string) (string, []string) {
	if runtime.GOOS == "darwin" {
		const profile = `(version 1)(allow default)(deny file-write*)(allow file-write* (subpath (param "SCRATCH")) (literal "/dev/null"))`
		return "/usr/bin/sandbox-exec", append([]string{"-D", "SCRATCH=" + dir, "-p", profile, exe}, args...)
	}
	return "/usr/bin/bwrap", append([]string{"--unshare-pid", "--die-with-parent", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--bind", dir, dir, "--", exe}, args...)
}
