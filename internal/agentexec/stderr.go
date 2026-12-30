package agentexec

import "strings"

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
