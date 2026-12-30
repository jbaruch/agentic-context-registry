package skillquality

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sync"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

var errCodexActivity = errors.New("Codex reported a tool, error, or unexpected activity")

type codexRunner struct {
	input *cli.Invocation
}

func (r codexRunner) run(ctx context.Context, prompt []byte, usage *runnerUsage) ([]byte, string, error) {
	// exec's thread.started event omits the model. Select one explicitly and
	// reject reroute notifications so the JSON result identifies the scorer.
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
	return runNativeReview(ctx, r.input, "codex", "", args, prompt, func(reader io.Reader) ([]byte, string, error) {
		response, err := readCodexReview(reader, usage)
		if err != nil {
			return nil, "", err
		}
		return response, model, nil
	})
}

func readCodexReview(reader io.Reader, usage *runnerUsage) ([]byte, error) {
	lines := reviewScanner(reader)
	var answer []byte
	var thread, turn, done, reportedError bool
	invalid := fmt.Errorf("%w: invalid or incomplete Codex event stream", errInvalidResponse)
	for lines.Scan() {
		var event struct {
			runnerUsage
			Type string `json:"type"`
			Item struct {
				Type  string `json:"type"`
				Text  string `json:"text"`
				Phase string `json:"phase"`
			} `json:"item"`
		}
		if done || json.Unmarshal(lines.Bytes(), &event) != nil {
			return nil, invalid
		}
		switch event.Type {
		case "thread.started":
			if thread {
				return nil, invalid
			}
			thread = true
		case "turn.started":
			if !thread || turn {
				return nil, invalid
			}
			turn = true
		case "item.started", "item.updated", "item.completed":
			if !turn {
				return nil, invalid
			}
			switch event.Item.Type {
			case "reasoning":
			case "agent_message":
				if event.Type == "item.completed" && event.Item.Phase != "commentary" {
					if answer != nil {
						return nil, invalid
					}
					answer = []byte(event.Item.Text)
				}
			default:
				return nil, diagnostic.WithAdvice(errCodexActivity, "check the selected model and native CLI compatibility")
			}
		case "turn.completed":
			*usage = event.runnerUsage
			if !turn || answer == nil {
				return nil, invalid
			}
			done = true
		case "error":
			// exec emits the same notification for a reconnect and a terminal
			// error. turn.completed and a successful process exit confirm recovery.
			reportedError = true
		case "turn.failed":
			return nil, diagnostic.WithAdvice(errors.New("Codex review failed"), "check native login and model availability")
		default:
			return nil, invalid
		}
	}
	if err := lines.Err(); err != nil {
		return nil, err
	}
	if !done && reportedError {
		return nil, diagnostic.WithAdvice(fmt.Errorf("Codex did not complete its review: %w", io.ErrUnexpectedEOF), "check native login and model availability")
	}
	if lines.input.N == reviewStreamLimit+1 {
		return nil, diagnostic.WithAdvice(fmt.Errorf("Codex returned no review events: %w", io.ErrUnexpectedEOF), "check native login and model availability")
	}
	if !done {
		return nil, fmt.Errorf("%w: %w", invalid, io.ErrUnexpectedEOF)
	}
	return answer, nil
}

// Codex requires every object property to be required. The base schema
// admits null for fields skipped after the decisive answer.
var codexOutputSchema = sync.OnceValues(func() ([]byte, error) {
	var schema map[string]any
	if err := json.Unmarshal(reviewSchema, &schema); err != nil {
		return nil, err
	}
	requireSchemaProperties(schema)
	return json.Marshal(schema, json.Deterministic(true))
})

func requireSchemaProperties(node map[string]any) {
	if props, ok := node["properties"].(map[string]any); ok {
		node["required"] = slices.Sorted(maps.Keys(props))
	}
	for _, value := range node {
		if child, ok := value.(map[string]any); ok {
			requireSchemaProperties(child)
		}
	}
}
