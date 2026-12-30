package skillquality

import (
	json "encoding/json/v2"
	"errors"
	"regexp"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const codexActivityAdvice = "check the selected model and native CLI compatibility"

var errCodexActivity = diagnostic.WithAdvice(errors.New("Codex reported a tool, error, or unexpected activity"), codexActivityAdvice)

// Codex can switch models by itself and says so only in this message.
var codexReroute = regexp.MustCompile(`^model rerouted: \S+ -> (\S+)`)

func (r *agentReview) codexEvent(kind string, fields map[string]any, line []byte) error {
	switch kind {
	case "thread.started":
		if r.started {
			return errInvalidResponse
		}
		r.started = true
	case "turn.started":
		if !r.started || r.turn && (r.pending == "" || r.answered) {
			return errInvalidResponse
		}
		r.turn = true
	case "item.completed":
		var e struct {
			Item struct {
				Type    string `json:"type"`
				Phase   string `json:"phase"`
				Text    string `json:"text"`
				Message string `json:"message"`
			} `json:"item"`
		}
		if json.Unmarshal(line, &e) != nil {
			return errInvalidResponse
		}
		if e.Item.Type == "error" {
			if match := codexReroute.FindStringSubmatch(e.Item.Message); match != nil {
				r.model = match[1]
			}
			return classifyNativeFailure(e.Item.Message)
		}
		if e.Item.Type == "agent_message" && (e.Item.Phase == "" || e.Item.Phase == "final_answer") {
			if !r.turn || r.answered || r.done {
				return errInvalidResponse
			}
			r.text, r.answered = e.Item.Text, true
		}
	case "turn.failed":
		r.turn = false
		detail, _ := fields["error"].(map[string]any)
		message, _ := detail["message"].(string)
		return classifyNativeFailure(message)
	case "turn.completed":
		if r.pending == "" && (!r.turn || !r.answered) {
			return errInvalidResponse
		}
	}
	return nil
}
