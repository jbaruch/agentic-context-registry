package skillquality

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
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

func reviewExecutable(ctx context.Context, agent string) (string, error) {
	switch agent {
	case "claude-code", "claude":
		return absoluteExecutable("claude")
	case "antigravity":
		return absoluteExecutable("agy")
	case "cursor":
		if path, err := absoluteExecutable("cursor-agent"); err == nil {
			return path, nil
		}
		// Grok also installs an executable named agent. Only send the skill
		// after its help identifies it as Cursor.
		if path, err := absoluteExecutable("agent"); err == nil && isCursorAgent(ctx, path) {
			return path, nil
		}
		return "", diagnostic.WithAdvice(errors.New("Cursor Agent unavailable"), "install cursor-agent or the Cursor agent CLI on PATH")
	default:
		return absoluteExecutable(agent)
	}
}

func isCursorAgent(ctx context.Context, path string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	dir, err := os.MkdirTemp("", "acr-cursor-help-*")
	if err != nil {
		return false
	}
	help, err := nativeMetadata(ctx, dir, path, nil, "--help")
	removed := os.RemoveAll(dir)
	return removed == nil && err == nil && bytes.Contains(help, []byte("Start the Cursor Agent"))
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

func (r agentRunner) run(ctx context.Context, prompt []byte) ([]byte, string, error) {
	name := r.input.SkillReviewRunner
	path, err := reviewExecutable(ctx, name)
	if err != nil {
		return nil, "", err
	}
	var args []string
	var parse func([]byte, *agentReview) error
	switch name {
	case "cursor":
		args = []string{"--print", "--mode", "ask", "--sandbox", "enabled",
			"--disable-project-configs", "--exclude-workspace-context", "--output-format", "stream-json"}
		parse = cursorOrGrokEvent
	case "antigravity":
		args = []string{"--input-format", "stream-json", "--output-format", "stream-json", "--mode", "plan", "--sandbox", "--no-server", "--settings",
			`{"disableSlashCommands":false,"permissions":{"deny":["command(*)","read_file(*)","write_file(*)","read_url(*)","execute_url(*)","mcp(*)"]}}`}
		parse = antigravityEvent
	case "grok":
		args = []string{"-p", "--tools", "", "--deny", "MCPTool", "--permission-mode", "dontAsk",
			"--sandbox", "strict", "--disable-web-search", "--no-subagents", "--no-memory",
			"--max-turns", "1", "--output-format", "stream-json"}
		parse = cursorOrGrokEvent
	case "copilot":
		args = []string{"-p", "Review the supplied skill using the supplied rubric.",
			"--available-tools=", "--deny-tool", "shell,write,read,memory,url", "--sandbox",
			"--disable-builtin-mcps", "--no-custom-instructions", "--no-ask-user",
			"--disallow-temp-dir", "--sync-session=off", "--output-format", "json", "--stream", "off"}
		parse = copilotEvent
	}
	if model := r.input.SkillReviewModel; model != "" {
		args = append(args, "--model", model)
	}
	return runNativeReview(ctx, r.input, name, path, args, prompt, func(reader io.Reader) ([]byte, string, error) {
		answer, model, err := readAgentReview(reader, parse)
		if name == "cursor" && errors.Is(err, errAgentFailed) {
			err = diagnostic.WithAdvice(err, "check Cursor login and use a private temporary parent already trusted in Cursor")
		}
		return answer, model, err
	})
}
