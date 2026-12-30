package skillquality

import (
	"bufio"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
)

type agentReview struct {
	runner, model, text           string
	started, turn, answered, done bool
	pending                       error // A native retry can recover before the terminal result.
}

var (
	errStreamLimit   = fmt.Errorf("%w: review event stream too large", errInvalidResponse)
	errQuota         = errors.New("quota exhausted")
	errAgentActivity = fmt.Errorf("%w: native CLI reported tool or isolated session activity", errInvalidResponse)
	errAgentFailed   = errors.New("native review failed; check native login, quota and model access")
)

const reviewStreamLimit = 2 << 20

// Keep native accounting outside the model answer. Later snapshots supersede
// earlier ones only when the native CLI supplies the corresponding field.
func (u *runnerUsage) observe(snapshot runnerUsage) {
	if len(snapshot.Usage) > 0 {
		u.Usage = snapshot.Usage
	}
	if snapshot.TotalCostUSD != nil {
		u.TotalCostUSD = snapshot.TotalCostUSD
	}
}

func readAgentReview(reader io.Reader, review agentReview, usage *runnerUsage) ([]byte, string, error) {
	input := &io.LimitedReader{R: reader, N: reviewStreamLimit + 1}
	lines := bufio.NewScanner(input)
	lines.Buffer(nil, reviewStreamLimit)
	var failure error
	for lines.Scan() {
		line := jsontext.Value(lines.Bytes())
		var event struct {
			runnerUsage
			Data       jsontext.Value `json:"data"`
			Type       string         `json:"type"`
			Event      string         `json:"event"`
			Message    jsontext.Value `json:"message"`
			Result     jsontext.Value `json:"result"`
			StepUpdate jsontext.Value `json:"step_update"`
		}
		err := json.Unmarshal(line, &event)
		if err == nil {
			var nested runnerUsage
			switch {
			case review.runner == "antigravity" && event.Event == "step_update" && event.StepUpdate.Kind() == '{':
				err = json.Unmarshal(event.StepUpdate, &nested)
			case review.runner == "antigravity" && event.Event == "result":
				err = json.Unmarshal(event.Result, &nested)
			case event.Type == "assistant" && event.Message.Kind() == '{':
				err = json.Unmarshal(event.Message, &nested)
			case review.runner == "copilot" && event.Type == "assistant.usage" && event.Data.Kind() == '{':
				var data map[string]jsontext.Value
				err = json.Unmarshal(event.Data, &data)
				nested.Usage = make(map[string]jsontext.Value)
				for _, key := range []string{"inputTokens", "outputTokens", "cacheReadTokens", "cacheWriteTokens"} {
					if v := data[key]; v.Kind() == '0' {
						nested.Usage[key] = v
					}
				}
			}
			usage.observe(nested)
			usage.observe(event.runnerUsage)
		}
		eventErr := review.consume(line)
		if stopsReview(eventErr) {
			return nil, "", eventErr
		}
		if failure == nil {
			failure = eventErr
			if err != nil {
				failure = errInvalidResponse
			}
		}
	}
	switch {
	case input.N == 0 || errors.Is(lines.Err(), bufio.ErrTooLong):
		return nil, "", errStreamLimit
	case lines.Err() != nil:
		return nil, "", fmt.Errorf("%w: could not read complete review event stream", errInvalidResponse)
	case failure != nil:
		return nil, "", failure
	case review.pending != nil:
		return nil, "", review.pending
	case input.N == reviewStreamLimit+1 || review.runner == "claude" && !review.done:
		return nil, "", fmt.Errorf("%w: %w", errAgentFailed, io.ErrUnexpectedEOF)
	case !review.done:
		return nil, "", fmt.Errorf("%w: %w", errInvalidResponse, io.ErrUnexpectedEOF)
	}
	return []byte(review.text), review.model, nil
}

func stopsReview(err error) bool {
	return errors.Is(err, errAgentActivity) || errors.Is(err, errCodexActivity) ||
		errors.Is(err, errClaudeInventory) || errors.Is(err, errMissingClaudeInventory)
}

func (r *agentReview) consume(line []byte) error {
	var fields map[string]any
	if json.Unmarshal(line, &fields) != nil {
		return errInvalidResponse
	}
	kind, _ := fields["type"].(string)
	if r.runner == "antigravity" {
		kind, _ = fields["event"].(string)
	}
	if isolatedActivity(fields) {
		if r.runner == "codex" && strings.HasPrefix(kind, "item.") {
			return errCodexActivity
		}
		return errAgentActivity
	}
	if kind == "" {
		return errInvalidResponse
	}
	if kind == "error" {
		r.pending = errAgentFailed
		return nil
	}
	terminal := "result"
	if r.runner == "codex" {
		terminal = "turn.completed"
	}
	if kind == terminal {
		if r.done {
			return errInvalidResponse
		}
		r.done = true
	}
	switch r.runner {
	case "codex":
		if model, ok := fields["model"].(string); ok && model != "" {
			r.model = model
		}
		return r.codexEvent(kind, line)
	case "antigravity":
		return r.antigravityEvent(kind, line)
	case "copilot":
		return r.copilotEvent(kind, line)
	default:
		return r.messageEvent(kind, fields, line)
	}
}

func (r *agentReview) antigravityEvent(kind string, line []byte) error {
	var e struct {
		Init struct {
			Model string `json:"model"`
		} `json:"init"`
		Result struct {
			Status   string `json:"status"`
			Response string `json:"response"`
		} `json:"result"`
	}
	switch kind {
	case "init", "result":
		if json.Unmarshal(line, &e) != nil {
			return errInvalidResponse
		}
		if kind == "init" {
			r.model = e.Init.Model
			return nil
		}
		if e.Result.Status != "SUCCESS" {
			return errAgentFailed
		}
		r.text, r.pending = e.Result.Response, nil
	}
	return nil
}

// Inspect protocol metadata, never the strings containing prompts or answers.
func isolatedActivity(value any) bool {
	switch v := value.(type) {
	case []any:
		for _, child := range v {
			if isolatedActivity(child) {
				return true
			}
		}
	case map[string]any:
		for key, child := range v {
			switch strings.ReplaceAll(strings.ToLower(key), "_", "") {
			case "usage", "modelusage", "tools", "mcpservers":
				continue
			case "toolrequests", "toolcalls", "permissiondenials":
				if items, ok := child.([]any); child != nil && (!ok || len(items) > 0) {
					return true
				}
			case "servertools":
				hosted, _ := child.(map[string]any)
				items, _ := hosted["items"].([]any)
				blocks, _ := hosted["rawContentBlocks"].([]any)
				if len(items)+len(blocks) > 0 {
					return true
				}
			case "containsbuiltinfileeditrequest":
				if child == true {
					return true
				}
			case "numtoolcalls":
				if count, _ := child.(float64); count > 0 {
					return true
				}
			case "toolname", "tool", "toolcall", "toolinput", "toolinfo", "tooluseid", "toolcallid",
				"parenttooluseid", "permissionrequest", "toolargs", "subagentinfo", "arguments", "input", "command":
				if child != nil && child != "" {
					return true
				}
			case "type", "event", "subtype", "steptype", "finishreason", "stopreason":
				name, _ := child.(string)
				if activityName(name) {
					return true
				}
			}
			if isolatedActivity(child) {
				return true
			}
		}
	}
	return false
}

// Match action names on word boundaries. A permission mode change or tool
// inventory update can occur without any request or execution.
var eventSeparators = strings.NewReplacer(".", "_", "/", "_", "-", "_")

func activityName(name string) bool {
	name = eventSeparators.Replace(strings.ToLower(name))
	switch name {
	case "tool", "permission", "can_use_tool", "command_execution", "file_change", "web_search", "apply_patch",
		"files_persisted", "local_command_output", "todo_list", "interaction_query", "background_shell_timeout", "plugin_install", "background_tasks_changed":
		return true
	}
	name = "_" + name + "_"
	for _, action := range []string{"tool_call", "tool_calls", "tool_use", "tool_result", "tool_requests", "tool_request", "tool_execution",
		"tool_started", "tool_completed", "tool_input", "tool_output", "function_call", "subagent", "sub_agent",
		"permission_request", "permission_requested", "permission_denied", "request_permission", "request_approval",
		"approval_request", "approval_requested", "hook", "task_started", "task_progress", "task_notification"} {
		if strings.Contains(name, "_"+action+"_") {
			return true
		}
	}
	return false
}

func (r *agentReview) copilotEvent(kind string, line []byte) error {
	var e struct {
		Data struct {
			Model       string `json:"model"`
			NewModel    string `json:"newModel"`
			ChosenModel string `json:"chosenModel"`
			Content     string `json:"content"`
			ErrorType   string `json:"errorType"`
		} `json:"data"`
		Exit *int `json:"exitCode"`
	}
	switch kind {
	case "assistant.message", "assistant.usage", "model.call_final_result", "model.call_start", "session.auto_mode_resolved", "session.model_change", "session.error", "result":
	default:
		return nil
	}
	if json.Unmarshal(line, &e) != nil {
		return errInvalidResponse
	}
	d := e.Data
	switch kind {
	case "assistant.message":
		if d.Content != "" {
			if r.answered || r.done {
				return errInvalidResponse
			}
			r.text, r.answered = d.Content, true
		}
		fallthrough
	case "assistant.usage", "model.call_final_result", "model.call_start":
		if d.Model != "" {
			r.model = d.Model
		}
	case "session.auto_mode_resolved":
		r.model = d.ChosenModel
	case "session.model_change":
		r.model = d.NewModel
	case "session.error":
		r.pending = errAgentFailed
		if d.ErrorType == "quota" {
			r.pending = errQuota
		}
	case "result":
		if e.Exit == nil {
			return errInvalidResponse
		}
		if *e.Exit != 0 {
			if r.pending != nil {
				return r.pending
			}
			return errAgentFailed
		}
		if r.answered {
			r.pending = nil
		}
	}
	return nil
}
