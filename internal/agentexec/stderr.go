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
	switch {
	case strings.Contains(text, "quota exceeded"), strings.Contains(text, "quota exhausted"),
		strings.Contains(text, "exceeded your quota"), strings.Contains(text, "exceeded your monthly quota"),
		strings.Contains(text, "insufficient_quota"):
		s.Failure = "quota exhausted"
	case strings.Contains(text, "unknown model"), strings.Contains(text, "model not found"):
		s.Failure = "unknown model"
	case s.Failure == "" && (strings.Contains(text, "not logged in") || strings.Contains(text, "authentication failed") ||
		strings.Contains(text, "authentication failure") || strings.Contains(text, "unauthorized")):
		s.Failure = "authentication failed"
	}
	const overlap = len("exceeded your monthly quota") - 1
	s.tail = strings.Clone(text[max(0, len(text)-overlap):])
	return len(p), nil
}
