package skillquality

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

type agentRunner struct{ input *cli.Invocation }

func lookupReviewExecutable(agent string) (string, error) {
	switch agent {
	case "claude-code", "claude":
		return absoluteExecutable("claude")
	case "antigravity":
		return absoluteExecutable("agy")
	case "cursor":
		return absoluteExecutable("cursor-agent")
	default:
		return absoluteExecutable(agent)
	}
}

// Only explicit Cursor selection may execute an ambiguous binary to identify it.
func reviewExecutable(ctx context.Context, input cli.Invocation) (string, error) {
	agent := input.SkillReviewRunner
	path, err := lookupReviewExecutable(agent)
	if err == nil || agent != "cursor" {
		return path, err
	}
	if path, err = absoluteExecutable("agent"); err == nil {
		parent, err := outsideReviewTemp(os.TempDir(), input)
		if err != nil {
			return "", err
		}
		matches, err := isCursorAgent(ctx, parent, path)
		if err != nil {
			return "", err
		}
		if matches {
			return path, nil
		}
	}
	return "", diagnostic.WithAdvice(errors.New("Cursor Agent unavailable"), "install cursor-agent or the Cursor agent CLI on PATH")
}

func isCursorAgent(ctx context.Context, parent, path string) (matches bool, err error) {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp(parent, "acr-cursor-help-*")
	if err != nil {
		return false, diagnostic.WithAdvice(diagnostic.WithContext("cannot create Cursor probe directory", diagnostic.FilesystemCause(err)), "check the temporary directory and its permissions")
	}
	defer func() {
		if cleanup := os.RemoveAll(dir); cleanup != nil {
			err = errors.Join(err, diagnostic.WithAdvice(diagnostic.WithContext("cannot remove Cursor probe directory", diagnostic.FilesystemCause(cleanup)), "check temporary directory permissions"))
		}
	}()
	help, err := nativeMetadata(probe, dir, path, nil, "--help")
	if ctx.Err() != nil {
		return false, fmt.Errorf("Cursor identity check interrupted: %w", ctx.Err())
	}
	if probe.Err() != nil {
		return false, diagnostic.WithAdvice(errors.New("Cursor identity check timed out"), "run agent --help and check that the Cursor CLI responds")
	}
	if err != nil {
		return false, diagnostic.WithAdvice(diagnostic.WithContext("cannot run agent --help", diagnostic.PathCause(err)), "check the agent executable on PATH")
	}
	return bytes.Contains(help, []byte("Start the Cursor Agent")), nil
}

// nativeMetadata reads a local help or configuration command without a prompt.
func nativeMetadata(ctx context.Context, dir, path string, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = dir, env, time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { stdout.Close() })
	defer stop()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(stdout, limit+1))
	stdout.Close()
	if err := errors.Join(err, cmd.Wait()); err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("native CLI metadata exceeds size limit")
	}
	return data, nil
}

func disableCopilotMCP(ctx context.Context, cmd *exec.Cmd) error {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	data, err := nativeMetadata(probe, cmd.Dir, cmd.Path, cmd.Env, "mcp", "list", "--json")
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var config struct {
		Servers map[string]jsontext.Value `json:"mcpServers"`
	}
	if err != nil || json.Unmarshal(data, &config) != nil || config.Servers == nil {
		cli.ReportNotice(ctx, cli.Notice{Code: "review_mcp_inventory_unavailable", Message: "Copilot could not list configured MCP servers. Built-in MCP and model tools remain disabled. Check copilot mcp list --json."})
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(config.Servers)) {
		cmd.Args = append(cmd.Args, "--disable-mcp-server="+name)
	}
	return nil
}

func (r agentRunner) run(ctx context.Context, prompt []byte, usage *runnerUsage) ([]byte, string, error) {
	name := r.input.SkillReviewRunner
	path, err := reviewExecutable(ctx, *r.input)
	if err != nil {
		return nil, "", err
	}
	var args []string
	var parse func([]byte, *agentReview) error
	switch name {
	case "cursor":
		args = []string{"--print", "--trust", "--mode", "ask", "--sandbox", "enabled",
			"--disable-project-configs", "--disable-indexing", "--disable-codebase-ref", "--output-format", "stream-json"}
		parse = cursorOrGrokEvent
	case "antigravity":
		args = []string{"--json-schema", string(reviewSchema), "--input-format", "stream-json", "--output-format", "stream-json", "--mode", "plan", "--sandbox", "--no-server", "--settings",
			`{"disableSlashCommands":false,"toolPermission":"strict","permissions":{"deny":["command(*)","read_file(*)","write_file(*)","read_url(*)","execute_url(*)","mcp(*)"]}}`}
		parse = antigravityEvent
	case "grok":
		args = []string{"-p", "--json-schema", string(reviewSchema), "--tools", "", "--deny", "Read", "--deny", "Grep", "--deny", "Edit",
			"--deny", "Bash", "--deny", "WebFetch", "--deny", "WebSearch", "--deny", "MCPTool", "--permission-mode", "dontAsk",
			"--sandbox", "strict", "--disable-web-search", "--no-subagents", "--no-memory",
			"--max-turns", "1", "--output-format", "stream-json"}
		parse = cursorOrGrokEvent
	case "copilot":
		args = []string{"--available-tools=", "--deny-tool", "shell,write,read,memory,url", "--sandbox",
			"--disable-builtin-mcps", "--no-custom-instructions", "--no-ask-user",
			"--disallow-temp-dir", "--sync-session=off", "--output-format", "json", "--stream", "off"}
		parse = copilotEvent
	}
	if model := r.input.SkillReviewModel; model != "" {
		args = append(args, "--model", model)
	}
	return runNativeReview(ctx, r.input, name, path, args, prompt, func(reader io.Reader) ([]byte, string, error) {
		return readAgentReview(reader, name, parse, usage)
	})
}
