package agentexec

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Keep only the overlap needed to recognize a diagnostic across writes.
type Stderr struct {
	tail    string
	Failure string
}

func (s *Stderr) Write(p []byte) (int, error) {
	if s.Failure == "quota exhausted" {
		return len(p), nil
	}
	text := s.tail + strings.ToLower(string(p))
	contains := func(terms ...string) bool {
		for _, term := range terms {
			if strings.Contains(text, term) {
				return true
			}
		}
		return false
	}
	switch {
	case contains("quota exceeded", "quota exhausted", "exceeded your quota", "exceeded your monthly quota",
		"insufficient_quota", "quota_exceeded", "usage limit", "usage_limit", "reached its spend limit", "api rate limit", "rate limit for your plan",
		"rate limit exceeded", "rate limit reached", "rate_limit",
		"too many requests", "429 too many", "billing_error", "insufficient credits", "credit balance"):
		s.Failure = "quota exhausted"
	case contains("unknown model", "model not found"):
		s.Failure = "unknown model"
	case s.Failure == "" && contains("not logged in", "authentication failed", "authentication failure", "unauthorized",
		"authentication_failed", "authentication_error", "invalid_api_key", "invalid api key", "403 forbidden"):
		s.Failure = "authentication failed"
	}
	const overlap = len("exceeded your monthly quota") - 1
	s.tail = strings.Clone(text[max(0, len(text)-overlap):])
	return len(p), nil
}

var ErrNativeFailure = errors.New("native CLI failure")
var ErrPromptLimit = errors.New("prompt exceeded its limit")

// NativeFailure classifies failed turns only. Normal stream text can mention
// account limits without indicating a failed request.
func NativeFailure(agent, subtype, message string) error {
	switch subtype {
	case "rate_limit", "authentication_failed", "billing_error", "oauth_org_not_allowed", "account_on_hold", "cloud_credential_error", "model_not_found", "authentication", "quota", "authorization", "billing":
		return ErrAccount
	}
	var account Stderr
	account.Write([]byte(subtype + " " + message))
	if account.Failure != "" {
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
