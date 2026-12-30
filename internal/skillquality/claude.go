package skillquality

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

type claudeRunner struct {
	executable string
	input      *cli.Invocation
}

func (r claudeRunner) run(ctx context.Context, prompt []byte, usage *runnerUsage) ([]byte, string, error) {
	args := agentexec.RestrictedClaudeArgs()
	if r.input != nil && r.input.SkillReviewModel != "" {
		args = append(args, "--model", r.input.SkillReviewModel)
	}
	return runNativeReview(ctx, r.input, agentReview{runner: "claude"}, r.executable, args, prompt, usage)
}

// Claude, Cursor and Grok use the same message and result envelopes.
func (r *agentReview) messageEvent(kind string, line []byte) error {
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
		if r.runner == "claude" && (r.started || (e.Model != "" && !agentexec.ValidIdentifier(e.Model)) || e.Tools == nil || len(e.Tools) != 0 || e.MCP == nil || len(e.MCP) != 0) {
			return diagnostic.WithAdvice(agentexec.ErrRestrictedSession, "check restricted mode support")
		}
		r.started = true
	case "result":
		if r.runner == "claude" && !r.started {
			return diagnostic.WithAdvice(errors.New("Claude Code omitted its restricted session inventory"), "check CLI compatibility")
		}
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
