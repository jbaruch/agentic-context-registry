package agentexec

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

var ErrExecutableUnavailable = errors.New("unavailable")

func AbsoluteExecutable(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return "", diagnostic.WithAdvice(fmt.Errorf("%s %w", name, ErrExecutableUnavailable), "install "+name+" and add its directory to PATH using an absolute path")
	}
	return path, nil
}

var ErrInCheckout = errors.New("directory is inside a Git checkout")

// CheckAncestors compares resolved ancestors by filesystem identity.
func CheckAncestors(dir string, excludeGit bool, forbidden ...os.FileInfo) (string, error) {
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	physical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	for dir := physical; ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil {
			return "", err
		}
		for _, excluded := range forbidden {
			if os.SameFile(info, excluded) {
				return "", errors.New("directory contains a protected input")
			}
		}
		if excludeGit {
			if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
				return "", ErrInCheckout
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
		}
		if dir == filepath.Dir(dir) {
			return physical, nil
		}
	}
}

// Capture runs local setup commands with bounded time and output.
func Capture(ctx context.Context, dir, path string, env []string, limit int64, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, cmd.Env = dir, env
	var data []byte
	err := Run(ctx, cmd, func(r io.Reader) error {
		var err error
		data, err = io.ReadAll(io.LimitReader(r, limit+1))
		if int64(len(data)) > limit {
			return errors.New("command output exceeds size limit")
		}
		return err
	})
	return data, err
}

// CodexIsolationArgs disables native extensions and, for reviews and judges, model tools.
func CodexIsolationArgs(args []string, restricted bool) []string {
	if restricted {
		args = append(args, "--ignore-user-config", "--disable", "goals", "--disable", "remote_plugin", "--disable", "memories",
			"--disable", "tool_suggest", "--disable", "hooks", "--disable", "shell_tool", "--disable", "unified_exec",
			"--disable", "multi_agent_v2", "--disable", "browser_use", "--disable", "computer_use",
			"--disable", "code_mode", "-c", "project_doc_max_bytes=0", "-c", "skills.include_instructions=false")
	}
	return append(args, "--ephemeral", "--ignore-rules",
		"--skip-git-repo-check", "--web-search", "disabled", "--no-read-memories", "--no-subagents",
		"--disable", "apps", "--disable", "plugins", "--disable", "image_generation",
		"-c", "mcp_servers={}")
}

func DisableGrokIntegrations(env []string) []string {
	for _, host := range []string{"CURSOR", "CLAUDE"} {
		for _, source := range []string{"RULES", "SKILLS", "MCPS", "HOOKS", "AGENTS"} {
			env = append(env, "GROK_"+host+"_"+source+"_ENABLED=0")
		}
	}
	return env
}
