package skillquality

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"regexp"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

var errCodexActivity = errors.New("Codex reported a tool, error, or unexpected activity")

// Codex can switch models by itself and says so only in this message.
var codexReroute = regexp.MustCompile(`^model rerouted: \S+ -> (\S+)`)

type codexRunner struct {
	input      *cli.Invocation
	executable string
}

func (r codexRunner) run(ctx context.Context, prompt []byte, usage *runnerUsage) ([]byte, string, error) {
	args := agentexec.CodexIsolationArgs([]string{"--ask-for-approval", "never", "exec"}, true)
	args = append(args, "-c", `default_permissions="review"`,
		"-c", `permissions.review.filesystem={":workspace_roots"="read"}`,
		"-c", "permissions.review.network.enabled=false")
	if model := r.input.SkillReviewModel; model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, "--json", "-")
	return runNativeReview(ctx, r.input, agentReview{runner: "codex"}, r.executable, args, prompt, usage)
}

func (r *agentReview) codexEvent(kind string, line []byte) error {
	switch kind {
	case "thread.started":
		if r.started {
			return errInvalidResponse
		}
		r.started = true
	case "turn.started":
		if !r.started || r.turn {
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
		}
		if e.Item.Type == "agent_message" && (e.Item.Phase == "" || e.Item.Phase == "final_answer") {
			if !r.turn || r.answered || r.done {
				return errInvalidResponse
			}
			r.text, r.answered = e.Item.Text, true
		}
	case "turn.failed":
		return errAgentFailed
	case "turn.completed":
		if !r.turn || !r.answered {
			return errInvalidResponse
		}
		r.pending = nil
	}
	return nil
}
