package skillquality

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"regexp"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

var errCodexActivity = errors.New("Codex reported a tool, error, or unexpected activity")

// Codex can switch models by itself and says so only in this message.
var codexReroute = regexp.MustCompile(`^model rerouted: \S+ -> (\S+)`)

type codexRunner struct {
	input *cli.Invocation
}

func (r codexRunner) run(ctx context.Context, prompt []byte, usage *runnerUsage) ([]byte, string, error) {
	// exec's thread.started event omits the model. Select one explicitly so the
	// JSON result identifies the scorer.
	model := r.input.SkillReviewModel
	if model == "" {
		// Recheck availability quarterly and when updating the supported Codex CLI.
		model = "gpt-6.2-sol"
	}
	args := []string{"--ask-for-approval", "never", "exec", "--ephemeral", "--ignore-user-config",
		"--ignore-rules", "--skip-git-repo-check", "--web-search", "disabled",
		"--no-read-memories", "--no-subagents", "--disable", "hooks", "--disable", "apps",
		"--disable", "plugins", "--disable", "shell_tool", "--disable", "unified_exec",
		"--disable", "multi_agent_v2", "--disable", "tool_suggest", "--disable", "memories",
		"--disable", "browser_use", "--disable", "computer_use", "--disable", "image_generation",
		"--disable", "goals", "--disable", "code_mode", "--disable", "remote_plugin",
		"-c", "project_doc_max_bytes=0", "-c", "skills.include_instructions=false",
		"-c", `mcp_servers={}`, "-c", `default_permissions="review"`,
		"-c", `permissions.review.filesystem={":workspace_roots"="read"}`,
		"-c", "permissions.review.network.enabled=false", "--model", model, "--json", "-"}
	return runNativeReview(ctx, r.input, agentReview{runner: "codex", model: model}, "", args, prompt, usage)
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
		if e.Item.Type == "agent_message" && e.Item.Phase != "commentary" {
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
