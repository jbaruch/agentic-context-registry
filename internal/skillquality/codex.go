package skillquality

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"regexp"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const codexActivityAdvice = "check the selected model and native CLI compatibility"

var errCodexActivity = diagnostic.WithAdvice(errors.New("Codex reported a tool, error, or unexpected activity"), codexActivityAdvice)

// Codex can switch models by itself and says so only in this message.
var codexReroute = regexp.MustCompile(`^model rerouted: \S+ -> (\S+)`)

type codexRunner struct {
	input      *cli.Invocation
	executable string
}

func (r codexRunner) run(ctx context.Context, prompt []byte, usage *runnerUsage) ([]byte, string, error) {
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
		"-c", "permissions.review.network.enabled=false"}
	if model := r.input.SkillReviewModel; model != "" {
		args = append(args, "--model", model)
	}
	args = append(args, "--json", "-")
	return runNativeReview(ctx, r.input, agentReview{runner: "codex"}, r.executable, args, prompt, usage)
}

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
			return classifyNativeFailure(strings.ToLower(e.Item.Message))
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
		return classifyNativeFailure(strings.ToLower(message))
	case "turn.completed":
		if r.pending == "" && (!r.turn || !r.answered) {
			return errInvalidResponse
		}
	}
	return nil
}
