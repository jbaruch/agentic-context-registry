package skillquality

import (
	"bufio"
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

func (r claudeRunner) run(ctx context.Context, prompt []byte) ([]byte, string, error) {
	args := []string{"-p", "--restricted", "--safe-mode", "--settings", `{"disableAllHooks":true}`, "--include-hook-events", "--tools", "",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "",
		"--no-session-persistence", "--output-format", "stream-json", "--verbose"}
	if r.input != nil && r.input.SkillReviewModel != "" {
		args = append(args, "--model", r.input.SkillReviewModel)
	}
	return runNativeReview(ctx, r.input, "claude", r.executable, args, prompt, readClaudeReview)
}

func readClaudeReview(stdout io.Reader) ([]byte, string, error) {
	const maxStreamBytes = 2 << 20
	input := &io.LimitedReader{R: stdout, N: maxStreamBytes + 1}
	lines := bufio.NewScanner(input)
	lines.Buffer(nil, maxStreamBytes)
	var initialized bool
	var model string
	var response []byte
	for lines.Scan() {
		var event struct {
			Type    string           `json:"type"`
			Subtype string           `json:"subtype"`
			Model   string           `json:"model"`
			Tools   []jsontext.Value `json:"tools"`
			MCP     []jsontext.Value `json:"mcp_servers"`
			IsError *bool            `json:"is_error"`
			Result  string           `json:"result"`
			Message struct {
				Model   string `json:"model"`
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
			Denials []jsontext.Value `json:"permission_denials"`
		}
		if input.N == 0 || response != nil || json.Unmarshal(lines.Bytes(), &event) != nil || event.Type == "" {
			return nil, "", fmt.Errorf("%w: malformed or oversized Claude Code event stream", errInvalidResponse)
		}
		switch {
		case event.Type == "system" && event.Subtype == "init":
			if initialized || (event.Model != "" && !reportedModel.MatchString(event.Model)) || event.Tools == nil || len(event.Tools) != 0 || event.MCP == nil || len(event.MCP) != 0 {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code did not confirm a single tool-less session with empty MCP inventory"), "check restricted mode support")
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
				default:
					return nil, "", fmt.Errorf("%w: Claude Code reported a tool or unexpected assistant content", errInvalidResponse)
				}
			}
		case event.Type == "rate_limit_event", event.Type == "system" && (event.Subtype == "thinking_tokens" || event.Subtype == "api_retry"):
		case event.Type == "result":
			if len(event.Denials) != 0 {
				return nil, "", fmt.Errorf("%w: Claude Code attempted a denied tool", errInvalidResponse)
			}
			if !initialized {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code omitted its restricted session inventory"), "check CLI compatibility")
			}
			if event.Subtype != "success" || event.IsError == nil || *event.IsError {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code reported an unsuccessful review"), "check native login and model availability")
			}
			response = []byte(event.Result)
			if len(response) > maxResponseBytes || !jsontext.Value(response).IsValid() || jsontext.Value(response).Kind() != '{' {
				return nil, "", fmt.Errorf("%w: expected a bounded JSON review object", errInvalidResponse)
			}
		default:
			return nil, "", fmt.Errorf("%w: unexpected Claude Code activity", errInvalidResponse)
		}
	}
	if lines.Err() != nil || input.N == 0 {
		return nil, "", fmt.Errorf("%w: incomplete or oversized Claude Code stream", errInvalidResponse)
	}
	if response == nil {
		return nil, "", diagnostic.WithAdvice(fmt.Errorf("Claude Code returned no successful result: %w", io.ErrUnexpectedEOF), "check login and restricted mode support")
	}
	return response, model, nil
}
