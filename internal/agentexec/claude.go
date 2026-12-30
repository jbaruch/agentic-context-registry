package agentexec

import (
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"regexp"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Reported IDs appear verbatim in the terminal, including context suffixes.
var ReportedModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,99}$`)

// Models keeps disagreement across assistant messages and across invocations.
type Models map[string]bool

func (m Models) Single(fallback string) string {
	if len(m) == 0 {
		return fallback
	}
	if len(m) == 1 {
		for id := range m {
			if ReportedModel.MatchString(id) {
				return id
			}
		}
	}
	return ""
}

var ErrAccount = errors.New("check the native account, quota and model availability")

func TerminalAccountError(code string) bool {
	switch code {
	case "rate_limit", "authentication_failed", "billing_error", "oauth_org_not_allowed", "account_on_hold", "cloud_credential_error", "model_not_found":
		return true
	}
	return false
}

var ErrRestrictedSession = errors.New("Claude Code did not confirm a single tool-less session with empty MCP inventory")

func RestrictedClaudeArgs() []string {
	return []string{"-p", "--restricted", "--safe-mode", "--settings", `{"disableAllHooks":true}`, "--include-hook-events", "--tools", "",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "",
		"--no-session-persistence", "--output-format", "stream-json", "--verbose"}
}

func ReadRestrictedClaude(stdout io.Reader, invalid error) ([]byte, string, error) {
	lines := NewStream(stdout, invalid)
	var initialized bool
	var fallback string
	models := Models{}
	var response []byte
	for lines.Scan() {
		var event struct {
			Error   string           `json:"error"`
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
		if response != nil || json.Unmarshal(lines.Bytes(), &event) != nil || event.Type == "" {
			return nil, "", fmt.Errorf("%w: malformed Claude Code event stream", invalid)
		}
		switch {
		case event.Type == "system" && event.Subtype == "init":
			if initialized || (event.Model != "" && !ReportedModel.MatchString(event.Model)) || event.Tools == nil || len(event.Tools) != 0 || event.MCP == nil || len(event.MCP) != 0 {
				return nil, "", diagnostic.WithAdvice(ErrRestrictedSession, "check restricted mode support")
			}
			initialized = true
			fallback = event.Model
		case event.Type == "assistant":
			if TerminalAccountError(event.Error) {
				return nil, "", ErrAccount
			}
			if event.Message.Model != "" {
				models[event.Message.Model] = true
			}
			for _, block := range event.Message.Content {
				switch block.Type {
				case "text", "thinking", "redacted_thinking":
				default:
					return nil, "", fmt.Errorf("%w: Claude Code reported a tool or unexpected assistant content", invalid)
				}
			}
		case event.Type == "rate_limit_event", event.Type == "system" && (event.Subtype == "thinking_tokens" || event.Subtype == "api_retry"):
		case event.Type == "result":
			if len(event.Denials) != 0 {
				return nil, "", fmt.Errorf("%w: Claude Code attempted a denied tool", invalid)
			}
			if !initialized {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code omitted its restricted session inventory"), "check CLI compatibility")
			}
			if event.Subtype != "success" || event.IsError == nil || *event.IsError {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code reported an unsuccessful invocation"), "check native login and model availability")
			}
			response = []byte(event.Result)
		default:
			return nil, "", fmt.Errorf("%w: unexpected Claude Code activity", invalid)
		}
	}
	if err := lines.Err(); err != nil {
		return nil, "", err
	}
	if response == nil {
		return nil, "", diagnostic.WithAdvice(fmt.Errorf("Claude Code returned no successful result: %w", io.ErrUnexpectedEOF), "check login and restricted mode support")
	}
	return response, models.Single(fallback), nil
}
