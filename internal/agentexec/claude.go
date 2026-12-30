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
	for id := range m {
		if len(m) != 1 || !ReportedModel.MatchString(id) {
			return ""
		}
		return id
	}
	return fallback
}

var ErrAccount = errors.New("check the native account, quota and model availability")

func terminalAccountError(code string) bool {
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

type ClaudeEvent struct {
	Type    string           `json:"type"`
	Subtype string           `json:"subtype"`
	Error   string           `json:"error"`
	Model   string           `json:"model"`
	Tools   []string         `json:"tools"`
	Skills  []string         `json:"skills"`
	MCP     []jsontext.Value `json:"mcp_servers"`
	Denials []jsontext.Value `json:"permission_denials"`
	Result  *string          `json:"result"`
	IsError *bool            `json:"is_error"`
	Message struct {
		Model   string         `json:"model"`
		Content jsontext.Value `json:"content"`
	} `json:"message"`
}

// ReadClaude checks a restricted session unless a solver supplies its own
// inventory and tool evidence checks. Only the solver accepts user events.
func ReadClaude(stdout io.Reader, invalid error, observe func(ClaudeEvent) error) ([]byte, string, error) {
	lines := NewStream(stdout, invalid)
	var session *ClaudeEvent
	models := Models{}
	var result *string
	restricted := observe == nil
	for lines.Scan() {
		var e ClaudeEvent
		if result != nil || json.Unmarshal(lines.Bytes(), &e) != nil || e.Type == "" {
			return nil, "", fmt.Errorf("%w: malformed Claude Code event stream", invalid)
		}
		switch {
		case e.Type == "system" && e.Subtype == "init":
			if session != nil || e.Model != "" && !ReportedModel.MatchString(e.Model) ||
				restricted && (e.Tools == nil || len(e.Tools) != 0 || e.MCP == nil || len(e.MCP) != 0) {
				return nil, "", diagnostic.WithAdvice(ErrRestrictedSession, "check restricted mode support and session initialization")
			}
			session = &e
		case e.Type == "assistant" && terminalAccountError(e.Error):
			return nil, "", ErrAccount
		case e.Type == "assistant":
			if e.Message.Model != "" {
				models[e.Message.Model] = true
			}
			if restricted && !textOnly(e.Message.Content) {
				return nil, "", fmt.Errorf("%w: Claude Code reported a tool or unexpected assistant content", invalid)
			}
		case e.Type == "result" && restricted && len(e.Denials) > 0:
			return nil, "", fmt.Errorf("%w: Claude Code attempted a denied tool", invalid)
		case e.Type == "result":
			if e.Subtype != "success" || e.IsError != nil && *e.IsError {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code did not complete the invocation"), "check the turn cap, native login and model availability")
			}
			if session == nil || e.Result == nil || e.IsError == nil {
				return nil, "", invalid
			}
			result = e.Result
		case e.Type == "rate_limit_event", e.Type == "system" && (e.Subtype == "thinking_tokens" || e.Subtype == "api_retry"):
		case restricted:
			return nil, "", fmt.Errorf("%w: unexpected Claude Code activity", invalid)
		}
		if !restricted {
			if session == nil && (e.Type == "assistant" || e.Type == "user") {
				return nil, "", invalid
			}
			if err := observe(e); err != nil {
				return nil, "", err
			}
		}
	}
	if err := lines.Err(); err != nil {
		return nil, "", err
	}
	switch {
	case result != nil:
		return []byte(*result), models.Single(session.Model), nil
	case restricted:
		return nil, "", diagnostic.WithAdvice(fmt.Errorf("Claude Code returned no successful result: %w", io.ErrUnexpectedEOF), "check login and restricted mode support")
	case session == nil:
		return nil, "", fmt.Errorf("%w: Claude could not start a solve with scratch-only writes", ErrStart)
	default:
		return nil, "", invalid
	}
}

func textOnly(content jsontext.Value) bool {
	var blocks []struct {
		Type string `json:"type"`
	}
	if len(content) > 0 && json.Unmarshal(content, &blocks) != nil {
		return false
	}
	for _, block := range blocks {
		if block.Type != "text" && block.Type != "thinking" && block.Type != "redacted_thinking" {
			return false
		}
	}
	return true
}
