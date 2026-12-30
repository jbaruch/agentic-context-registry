package agentexec

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Classify native diagnostics only. Assistant answers can quote these messages.
func ReviewAccountCause(text string) string {
	text = strings.ToLower(text)
	switch {
	case strings.Contains(text, "quota exceeded"), strings.Contains(text, "quota exhausted"),
		strings.Contains(text, "exceeded your quota"), strings.Contains(text, "exceeded your monthly quota"),
		strings.Contains(text, "insufficient_quota"), strings.Contains(text, "rate limit"), strings.Contains(text, "usage limit"),
		strings.Contains(text, "credits required"), strings.Contains(text, "billing error"):
		return "quota exhausted"
	case strings.Contains(text, "unknown model"), strings.Contains(text, "model not found"), strings.Contains(text, "invalid model selection"),
		strings.Contains(text, unsupportedModel):
		return "unknown model"
	case strings.Contains(text, "not logged in") || strings.Contains(text, "authentication failed") ||
		strings.Contains(text, "authentication failure") || strings.Contains(text, "unauthorized") ||
		strings.Contains(text, "access token could not be refreshed"):
		return "authentication failed"
	}
	return ""
}

// Keep only the overlap needed to recognize a diagnostic across writes.
type Stderr struct {
	tail    string
	Failure string
	// Classify defaults to the provider diagnostics used by eval.
	Classify func(string) string
}

func (s *Stderr) Write(p []byte) (int, error) {
	if s.Failure == "quota exhausted" {
		return len(p), nil
	}
	text := s.tail + string(p)
	classify := s.Classify
	if classify == nil {
		classify = evalAccountCause
	}
	if cause := classify(text); cause != "" && (s.Failure == "" || cause != "authentication failed") {
		s.Failure = cause
	}
	const overlap = len("access token could not be refreshed") - 1
	s.tail = strings.Clone(text[max(0, len(text)-overlap):])
	return len(p), nil
}

const unsupportedModel = "model is not supported"

func evalAccountCause(text string) string {
	text = strings.ToLower(text)
	for _, term := range []string{"quota_exceeded", "usage limit", "usage_limit", "reached its spend limit", "rate_limit",
		"too many requests", "429 too many", "billing_error", "insufficient credits", "credit balance"} {
		if strings.Contains(text, term) {
			return "quota exhausted"
		}
	}
	if strings.Contains(text, unsupportedModel) {
		return unsupportedModel
	}
	if cause := ReviewAccountCause(text); cause != "" {
		return cause
	}
	for _, term := range []string{"authentication_failed", "authentication_error", "invalid_api_key", "invalid api key", "403 forbidden"} {
		if strings.Contains(text, term) {
			return "authentication failed"
		}
	}
	return ""
}

var ErrNativeFailure = errors.New("native CLI failure")
var ErrPromptLimit = errors.New("prompt exceeded its limit")

var errUnsupportedModel = fmt.Errorf("%w: model is not supported by this account; choose another --model in the native CLI", ErrNativeFailure)

func (s *Stderr) EvalFailure() error {
	if s.Failure == unsupportedModel {
		return errUnsupportedModel
	}
	if s.Failure != "" {
		return fmt.Errorf("%s: %w", s.Failure, ErrAccount)
	}
	return nil
}

// NativeFailure classifies failed turns only. Normal stream text can mention
// account limits without indicating a failed request.
func NativeFailure(agent, subtype, message string) error {
	switch subtype {
	case "rate_limit", "authentication_failed", "billing_error", "oauth_org_not_allowed", "account_on_hold", "cloud_credential_error", "model_not_found", "authentication", "quota", "authorization", "billing":
		return ErrAccount
	}
	if cause := evalAccountCause(subtype + " " + message); cause != "" {
		if cause == unsupportedModel {
			return errUnsupportedModel
		}
		return ErrAccount
	}
	const contextLimit = "Codex ran out of room in the model's context window. Start a new thread or clear earlier history before retrying."
	switch {
	case (agent == "claude-code" || agent == "grok" || agent == "cursor") && subtype == "error_max_turns":
		return fmt.Errorf("%w: turn cap reached", ErrPromptLimit)
	case agent == "antigravity" && subtype == "WAITING":
		return fmt.Errorf("%w: waiting for input", ErrPromptLimit)
	case agent == "codex" && strings.TrimSpace(message) == contextLimit:
		return fmt.Errorf("%w: %s", ErrPromptLimit, contextLimit)
	}
	return fmt.Errorf("%w: %s", ErrNativeFailure, CleanDiagnostic(subtype+" "+message))
}

// Discard the entire suffix. Neither quoting nor line breaks delimit a secret.
var credential = regexp.MustCompile(`(?is)(?:[\w.-]*(?:api[ _-]?key|token(?:\s*[:=]|["'\\])|secret|password|authorization|cookie)|` +
	`(?:access|auth|refresh|session|id|api) token|bearer|basic\s|AIza|sk-|xai-|key_|gh[pousr]_|github_pat_|ya29\.).*`)

func CleanDiagnostic(message string) string {
	for _, name := range []string{"CODEX_API_KEY", "XAI_API_KEY", "ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "CLAUDE_CODE_OAUTH_TOKEN", "CURSOR_API_KEY", "GEMINI_API_KEY", "COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		if key := os.Getenv(name); key != "" {
			message = strings.ReplaceAll(message, key, "[redacted]")
		}
	}
	message = credential.ReplaceAllString(message, "[rest withheld because it may contain a credential]")
	return diagnostic.Escape(diagnostic.BoundedText(strings.TrimSpace(message)))
}
