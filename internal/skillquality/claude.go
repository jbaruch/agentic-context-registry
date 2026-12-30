package skillquality

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Reported IDs appear verbatim in the terminal, including context suffixes.
var reportedModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,99}$`)

type claudeRunner struct {
	executable string
	input      *cli.Invocation
}

func (r claudeRunner) run(ctx context.Context, prompt []byte, usage *runnerUsage) ([]byte, string, error) {
	args := []string{"-p", "--restricted", "--safe-mode", "--settings", `{"disableAllHooks":true}`, "--include-hook-events", "--tools", "",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "",
		"--no-session-persistence", "--output-format", "stream-json", "--verbose", "--json-schema", string(reviewSchema)}
	if r.input != nil && r.input.SkillReviewModel != "" {
		args = append(args, "--model", r.input.SkillReviewModel)
	}
	return runNativeReview(ctx, r.input, "claude", r.executable, args, prompt, func(stdout io.Reader) ([]byte, string, error) { return readClaudeReview(stdout, usage) })
}

func readClaudeReview(stdout io.Reader, usage *runnerUsage) ([]byte, string, error) {
	lines := reviewScanner(stdout)
	var initialized bool
	var outputID string
	var model string
	var response []byte
	for lines.Scan() {
		var event struct {
			runnerUsage
			Type    string           `json:"type"`
			Subtype string           `json:"subtype"`
			Model   string           `json:"model"`
			Tools   []string         `json:"tools"`
			MCP     []jsontext.Value `json:"mcp_servers"`
			IsError *bool            `json:"is_error"`
			Output  jsontext.Value   `json:"structured_output"`
			Message struct {
				Model   string `json:"model"`
				Content []struct {
					Type      string `json:"type"`
					Name      string `json:"name"`
					ID        string `json:"id"`
					ToolUseID string `json:"tool_use_id"`
				} `json:"content"`
			} `json:"message"`
			Denials []jsontext.Value `json:"permission_denials"`
		}
		if response != nil || json.Unmarshal(lines.Bytes(), &event) != nil || event.Type == "" {
			return nil, "", fmt.Errorf("%w: malformed Claude Code event stream", errInvalidResponse)
		}
		switch {
		case event.Type == "system" && event.Subtype == "init":
			if initialized || (event.Model != "" && !reportedModel.MatchString(event.Model)) || len(event.Tools) != 1 || event.Tools[0] != "StructuredOutput" || event.MCP == nil || len(event.MCP) != 0 {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code did not confirm the structured output tool as its sole tool and an empty MCP inventory"), "check restricted mode support")
			}
			initialized = true
			model = event.Model
		case event.Type == "assistant":
			if event.Message.Model != "" {
				model = event.Message.Model
			}
			for _, block := range event.Message.Content {
				switch block.Type {
				case "text", "thinking", "redacted_thinking":
				case "tool_use":
					if block.Name != "StructuredOutput" || block.ID == "" || outputID != "" {
						return nil, "", errAgentActivity
					}
					outputID = block.ID
				default:
					return nil, "", fmt.Errorf("%w: Claude Code reported a tool or unexpected assistant content", errInvalidResponse)
				}
			}
		case event.Type == "user":
			if outputID == "" || len(event.Message.Content) != 1 {
				return nil, "", errAgentActivity
			}
			for _, block := range event.Message.Content {
				if block.Type != "tool_result" || block.ToolUseID != outputID {
					return nil, "", errAgentActivity
				}
				outputID = ""
			}
		case event.Type == "rate_limit_event", event.Type == "system" && (event.Subtype == "thinking_tokens" || event.Subtype == "api_retry"):
		case event.Type == "result":
			*usage = event.runnerUsage
			if len(event.Denials) != 0 {
				return nil, "", fmt.Errorf("%w: Claude Code attempted a denied tool", errInvalidResponse)
			}
			if !initialized {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code omitted its restricted session inventory"), "check CLI compatibility")
			}
			if event.Subtype == "error_max_structured_output_retries" {
				return nil, "", fmt.Errorf("%w: Claude Code could not produce the structured answer", errInvalidResponse)
			}
			if event.Subtype != "success" || event.IsError == nil || *event.IsError {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code reported an unsuccessful review"), "check native login and model availability")
			}
			if event.Output.Kind() != '{' {
				return nil, "", fmt.Errorf("%w: missing structured review object", errInvalidResponse)
			}
			response = event.Output
		default:
			return nil, "", fmt.Errorf("%w: unexpected Claude Code activity", errInvalidResponse)
		}
	}
	if err := lines.Err(); err != nil {
		return nil, "", err
	}
	if response == nil {
		return nil, "", diagnostic.WithAdvice(fmt.Errorf("Claude Code returned no successful result: %w", io.ErrUnexpectedEOF), "check login and restricted mode support")
	}
	return response, model, nil
}
