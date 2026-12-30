package skillquality

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"regexp"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Reported IDs appear verbatim in the terminal, including context suffixes.
var reportedModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,99}$`)

var errClaudeInventory = diagnostic.WithAdvice(errors.New("Claude Code did not confirm a single tool-less session with empty MCP inventory"), "check restricted mode support")

var errMissingClaudeInventory = diagnostic.WithAdvice(errors.New("Claude Code omitted its restricted session inventory"), "check CLI compatibility")

type claudeRunner struct {
	executable string
	input      *cli.Invocation
}

func (r claudeRunner) run(ctx context.Context, prompt []byte, usage *runnerUsage) ([]byte, string, error) {
	args := []string{"-p", "--restricted", "--safe-mode", "--settings", `{"disableAllHooks":true}`, "--include-hook-events", "--tools", "",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "",
		"--no-session-persistence", "--output-format", "stream-json", "--verbose"}
	if r.input != nil && r.input.SkillReviewModel != "" {
		args = append(args, "--model", r.input.SkillReviewModel)
	}
	return runNativeReview(ctx, r.input, agentReview{runner: "claude"}, r.executable, args, prompt, usage)
}

// Claude, Cursor and Grok use the same message and result envelopes.
func (r *agentReview) messageEvent(kind string, fields map[string]any, line []byte) error {
	if r.runner == "claude" && kind == "result" && !r.started {
		return errMissingClaudeInventory
	}
	var e struct {
		Subtype string           `json:"subtype"`
		Model   string           `json:"model"`
		Tools   []jsontext.Value `json:"tools"`
		MCP     []jsontext.Value `json:"mcp_servers"`
		IsError *bool            `json:"is_error"`
		Result  string           `json:"result"`
		Message struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	switch kind {
	case "system", "assistant", "result":
		if json.Unmarshal(line, &e) != nil {
			if r.runner == "claude" && kind == "system" && fields["subtype"] == "init" {
				return errClaudeInventory
			}
			return errInvalidResponse
		}
	default:
		return nil
	}
	switch kind {
	case "system":
		if e.Subtype != "init" {
			return nil
		}
		if r.runner == "claude" && (r.started || (e.Model != "" && !reportedModel.MatchString(e.Model)) || e.Tools == nil || len(e.Tools) != 0 || e.MCP == nil || len(e.MCP) != 0) {
			return errClaudeInventory
		}
		r.started = true
	case "result":
		if e.Subtype != "success" || (e.IsError == nil && r.runner == "claude") || (e.IsError != nil && *e.IsError) {
			return errAgentFailed
		}
		r.text, r.pending = e.Result, nil
	}
	if e.Model != "" {
		r.model = e.Model
	}
	if kind == "assistant" && e.Message.Model != "" {
		r.model = e.Message.Model
	}
	return nil
}
