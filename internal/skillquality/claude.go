package skillquality

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"regexp"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Reported IDs appear verbatim in the terminal, including context suffixes.
var reportedModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,99}$`)

var errClaudeInventory = diagnostic.WithAdvice(errors.New("Claude Code did not confirm a single tool-less session with empty MCP inventory"), "check restricted mode support")

var errMissingClaudeInventory = diagnostic.WithAdvice(errors.New("Claude Code omitted its restricted session inventory"), "check CLI compatibility")

// Claude, Cursor and Grok use the same message and result envelopes.
func (r *agentReview) messageEvent(kind string, fields map[string]any, line []byte) error {
	var e struct {
		Subtype string           `json:"subtype"`
		Model   string           `json:"model"`
		Tools   []jsontext.Value `json:"tools"`
		MCP     []jsontext.Value `json:"mcp_servers"`
		IsError *bool            `json:"is_error"`
		Result  string           `json:"result"`
		Errors  []string         `json:"errors"`
		Message struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &e) != nil {
		if r.runner == "claude" && kind == "system" && fields["subtype"] == "init" {
			return errClaudeInventory
		}
		return errInvalidResponse
	}
	switch kind {
	case "assistant":
		if code, _ := fields["error"].(string); code != "" {
			return classifyNativeFailure(strings.ReplaceAll(code, "_", " "))
		}
	case "system":
		if e.Subtype != "init" {
			return nil
		}
		if r.runner == "claude" && (r.started || (e.Model != "" && !reportedModel.MatchString(e.Model)) || e.Tools == nil || len(e.Tools) != 0 || e.MCP == nil || len(e.MCP) != 0) {
			return errClaudeInventory
		}
		r.started = true
	case "result":
		if r.runner == "claude" && e.Subtype == "success" && !r.started {
			return errMissingClaudeInventory
		}
		if e.Subtype != "success" || (e.IsError == nil && r.runner == "claude") || (e.IsError != nil && *e.IsError) {
			if cause := classifyNativeFailure(strings.Join(e.Errors, "\n")); cause != errAgentFailed {
				return cause
			}
			switch {
			case fields["stop_reason"] == "refusal":
				return errRefused
			case e.Subtype == "error_max_turns":
				return errTurnLimit
			case fields["stop_reason"] == "max_tokens":
				return errTruncated
			}
			return errAgentFailed
		}
		r.text = e.Result
	}
	if e.Model != "" {
		r.model = e.Model
	}
	if kind == "assistant" && e.Message.Model != "" {
		r.model = e.Message.Model
	}
	return nil
}
