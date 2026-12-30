package skillquality

import (
	"bufio"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

type agentReview struct {
	runner, model, text           string
	started, turn, answered, done bool
	pending                       attemptFailure
}

var (
	errStreamLimit   = fmt.Errorf("%w: review event stream too large", errInvalidResponse)
	errAgentActivity = fmt.Errorf("%w: native CLI reported tool or isolated session activity", errInvalidResponse)
)

// Only a fresh, successful result clears a native failure.
type attemptFailure string

func (f attemptFailure) Error() string { return string(f) }

const errAgentFailed attemptFailure = "native review failed"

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
	if input.N == 0 || errors.Is(lines.Err(), bufio.ErrTooLong) {
		failure = errStreamLimit
	} else if lines.Err() != nil {
		failure = fmt.Errorf("%w: could not read complete review event stream", errInvalidResponse)
	}
	switch {
	case review.pending != "" && errors.Is(failure, errStreamLimit):
		// Keep the limit so the caller stops a runner blocked on its output.
		return nil, "", errors.Join(review.pending, failure)
	case review.pending != "" && failure != nil:
		// The agent reported its own failure. A bad line is only detail.
		return nil, "", fmt.Errorf("%w\n%v", review.pending, failure)
	case review.pending != "":
		return nil, "", review.pending
	case failure != nil:
		return nil, "", failure
	case review.runner == "claude" && !review.done:
		return nil, "", diagnostic.WithAdvice(fmt.Errorf("Claude Code returned no successful result: %w", io.ErrUnexpectedEOF), "check login and restricted mode support")
	case input.N == reviewStreamLimit+1:
		return nil, "", diagnostic.WithAdvice(fmt.Errorf("%s returned no review events: %w", review.runner, io.ErrUnexpectedEOF), "check native login and model availability, including quota")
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
		if r.runner == "codex" {
			if strings.HasPrefix(kind, "item.") {
				return errCodexActivity
			}
			return diagnostic.WithAdvice(errAgentActivity, codexActivityAdvice)
		}
		return errAgentActivity
	}
	if kind == "" {
		return errInvalidResponse
	}
	var err error
	terminal := "result"
	subtype, _ := fields["subtype"].(string)
	switch {
	case kind == "error":
		message, _ := fields["message"].(string)
		err = classifyNativeFailure(message)
	case kind == "retry", kind == "assistant.turn_retry",
		kind == "system" && subtype == "api_retry", kind == "connection" && subtype == "reconnecting":
		err = errAgentFailed
	case r.runner == "codex":
		terminal = "turn.completed"
		if model, ok := fields["model"].(string); ok && model != "" {
			r.model = model
		}
		err = r.codexEvent(kind, fields, line)
	case r.runner == "antigravity":
		err = r.antigravityEvent(kind, line)
	case r.runner == "copilot":
		err = r.copilotEvent(kind, line)
	case kind == "system", kind == "assistant", kind == "result":
		err = r.messageEvent(kind, fields, line)
	}
	if cause, ok := err.(attemptFailure); ok {
		// Keep the native diagnosis until a subsequent attempt completes with its own answer.
		r.text, r.answered, r.done = "", false, false
		if r.pending == "" || cause != errAgentFailed {
			r.pending = cause
		}
		return nil
	}
	if err == nil && kind == terminal {
		if r.done {
			return errInvalidResponse
		}
		r.done = true
		if strings.TrimSpace(r.text) != "" {
			r.pending = ""
		}
	}
	return err
}

func (r *agentReview) antigravityEvent(kind string, line []byte) error {
	var e struct {
		Init struct {
			Model string `json:"model"`
		} `json:"init"`
		Result struct {
			Status   string `json:"status"`
			Response string `json:"response"`
			Error    string `json:"error"`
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
			return classifyNativeFailure(e.Result.Error)
		}
		r.text = e.Result.Response
	}
	return nil
}

// Inspect protocol metadata, never the strings containing prompts or answers.
func isolatedActivity(value any) bool {
	switch v := value.(type) {
	case []any:
		return slices.ContainsFunc(v, isolatedActivity)
	case map[string]any:
		for key, child := range v {
			switch strings.ReplaceAll(strings.ToLower(key), "_", "") {
			case "usage", "modelusage", "tools", "mcpservers":
				continue
			case "servertools":
				hosted, _ := child.(map[string]any)
				if nonempty(hosted["items"]) || nonempty(hosted["rawContentBlocks"]) {
					return true
				}
			case "toolrequests", "toolcalls", "permissiondenials", "toolname", "toolcall", "toolinput", "toolinfo",
				"tooluseid", "tooluseresult", "toolcallid", "parenttooluseid", "parenttoolcallid", "permissionrequest", "toolargs", "subagentinfo",
				"containsbuiltinfileeditrequest", "numtoolcalls":
				if nonempty(child) {
					return true
				}
			case "type", "event", "subtype", "steptype", "activity", "finishreason", "stopreason":
				if name, ok := child.(string); ok && activityName(name) {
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

func nonempty(value any) bool {
	switch v := value.(type) {
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	case string:
		return v != ""
	case bool:
		return v
	case float64:
		return v != 0
	}
	return false
}

// Match action names on word boundaries. A permission mode change or tool
// inventory update can occur without any request or execution.
var eventSeparators = strings.NewReplacer(".", "_", "/", "_", "-", "_")

func activityName(name string) bool {
	if strings.HasPrefix(name, "permission.") {
		return true
	}
	name = eventSeparators.Replace(strings.ToLower(name))
	switch name {
	case "tool", "permission", "can_use_tool", "command_execution", "file_change", "web_search", "apply_patch",
		"tool_user_requested", "tool_shell_output", "external_tool_requested", "external_tool_completed",
		"input_json_delta", "tool_search_activated", "skill_invoked", "session_permission_recovery",
		"files_persisted", "local_command_output", "todo_list", "interaction_query", "background_shell_timeout", "plugin_install":
		return true
	}
	name = "_" + name + "_"
	for _, action := range []string{"tool_call", "tool_calls", "tool_use", "tool_result", "tool_requests", "tool_request", "tool_execution",
		"tool_progress", "tool_started", "tool_completed", "tool_input", "tool_output", "function_call", "subagent", "sub_agent",
		"permission_request", "permission_requested", "permission_denied", "request_permission", "request_approval",
		"approval_request", "approval_requested", "hook"} {
		if strings.Contains(name, "_"+action+"_") {
			return true
		}
	}
	return false
}

func (r *agentReview) copilotEvent(kind string, line []byte) error {
	var e struct {
		Data struct {
			Model        string `json:"model"`
			NewModel     string `json:"newModel"`
			ChosenModel  string `json:"chosenModel"`
			Content      string `json:"content"`
			Phase        string `json:"phase"`
			ErrorType    string `json:"errorType"`
			ErrorMessage string `json:"errorMessage"`
			Message      string `json:"message"`
		} `json:"data"`
		Exit *int `json:"exitCode"`
	}
	switch kind {
	case "assistant.message", "assistant.usage", "model.call_final_result", "model.call_start", "session.auto_mode_resolved", "session.model_change", "session.error", "model.call_failure", "result":
	default:
		return nil
	}
	if json.Unmarshal(line, &e) != nil {
		return errInvalidResponse
	}
	d := e.Data
	switch kind {
	case "assistant.message":
		if d.Content != "" && (d.Phase == "" || d.Phase == "final_answer") {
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
	case "model.call_failure":
		return classifyNativeFailure(d.ErrorMessage)
	case "session.error":
		switch d.ErrorType {
		case "quota":
			return attemptFailure("quota exhausted")
		case "authentication":
			return attemptFailure("authentication failed")
		}
		return classifyNativeFailure(d.Message)
	case "result":
		if e.Exit == nil {
			return errInvalidResponse
		}
		if *e.Exit != 0 {
			return errAgentFailed
		}
	}
	return nil
}
