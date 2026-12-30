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
	usage  *runnerUsage
	runner string
	model  string
	text   string
	done   bool
}

var (
	errQuota         = errors.New("quota exhausted")
	errAgentActivity = fmt.Errorf("%w: native CLI reported a tool or unexpected activity", errInvalidResponse)
	errAgentFailed   = errors.New("native review failed; check native login, quota and model access")
)

const reviewStreamLimit = 2 << 20

type reviewStream struct {
	*bufio.Scanner
	input *io.LimitedReader
}

func reviewScanner(reader io.Reader) reviewStream {
	input := &io.LimitedReader{R: reader, N: reviewStreamLimit + 1}
	lines := bufio.NewScanner(input)
	lines.Buffer(nil, reviewStreamLimit)
	return reviewStream{lines, input}
}

func (s reviewStream) Scan() bool {
	return s.Scanner.Scan() && s.input.N > 0
}

func (s reviewStream) Err() error {
	if s.input.N == 0 || errors.Is(s.Scanner.Err(), bufio.ErrTooLong) {
		return fmt.Errorf("%w: review event stream too large", errInvalidResponse)
	}
	if s.Scanner.Err() != nil {
		return fmt.Errorf("%w: could not read complete review event stream", errInvalidResponse)
	}
	return nil
}

func readAgentReview(reader io.Reader, runner string, parse func([]byte, *agentReview) error, usage *runnerUsage) ([]byte, string, error) {
	s := reviewScanner(reader)
	review := agentReview{runner: runner, usage: usage}
	for s.Scan() {
		if review.done {
			return nil, "", errInvalidResponse
		}
		if err := parse(s.Bytes(), &review); err != nil {
			return nil, "", err
		}
	}
	if err := s.Err(); err != nil {
		return nil, "", err
	}
	if s.input.N == reviewStreamLimit+1 {
		return nil, "", fmt.Errorf("%w: %w", errAgentFailed, io.ErrUnexpectedEOF)
	}
	if !review.done {
		return nil, "", fmt.Errorf("%w: %w", errInvalidResponse, io.ErrUnexpectedEOF)
	}
	return []byte(review.text), review.model, nil
}

// These system notifications report actions in the native session.
func systemActivity(subtype string) bool {
	switch subtype {
	case "files_persisted", "local_command_output", "permission_denied", "plugin_install", "background_tasks_changed":
		return true
	}
	return strings.HasPrefix(subtype, "hook_") || strings.HasPrefix(subtype, "task_") || strings.HasPrefix(subtype, "tool_")
}

func cursorOrGrokEvent(line []byte, review *agentReview) error {
	var e struct {
		runnerUsage
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
		Model   string `json:"model"`
		Message struct {
			Model   string `json:"model"`
			Content []struct {
				Type string `json:"type"`
			} `json:"content"`
		} `json:"message"`
		Result string `json:"result"`
		Error  bool   `json:"is_error"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type == "" {
		return errInvalidResponse
	}
	switch e.Type {
	case "system":
		if systemActivity(e.Subtype) {
			return errAgentActivity
		}
		if e.Subtype != "init" {
			return nil
		}
	case "user", "assistant":
		for _, c := range e.Message.Content {
			switch c.Type {
			case "text", "thinking":
			default:
				return errAgentActivity
			}
		}
	case "connection":
		if e.Subtype != "reconnecting" && e.Subtype != "reconnected" {
			return errAgentActivity
		}
	case "usage":
		if review.runner != "cursor" || e.Subtype != "model_call" {
			return errAgentActivity
		}
		return nil
	case "thinking", "retry":
	case "result":
		*review.usage = e.runnerUsage
		if e.Error || e.Subtype != "success" {
			return errAgentFailed
		}
		review.text, review.done = e.Result, true
	case "error":
		return errAgentFailed
	default:
		return errAgentActivity
	}
	if e.Model != "" {
		review.model = e.Model
	}
	if e.Type == "assistant" && e.Message.Model != "" {
		review.model = e.Message.Model
	}
	return nil
}

func antigravityEvent(line []byte, review *agentReview) error {
	var e struct {
		Event string `json:"event"`
		Init  struct {
			Model string `json:"model"`
		} `json:"init"`
		Step struct {
			Type     string         `json:"step_type"`
			Tool     string         `json:"tool_name"`
			Info     jsontext.Value `json:"tool_info"`
			Subagent jsontext.Value `json:"subagent_info"`
		} `json:"step_update"`
		Result struct {
			runnerUsage
			Status   string `json:"status"`
			Response string `json:"response"`
		} `json:"result"`
	}
	if json.Unmarshal(line, &e) != nil || e.Event == "" {
		return errInvalidResponse
	}
	switch e.Event {
	case "init":
		review.model = e.Init.Model
	case "step_update":
		if e.Step.Tool != "" || len(e.Step.Info) > 0 || len(e.Step.Subagent) > 0 {
			return errAgentActivity
		}
		switch e.Step.Type {
		case "user_input", "agent_response", "checkpoint":
		default:
			return errAgentActivity
		}
	case "result":
		*review.usage = e.Result.runnerUsage
		if e.Result.Status != "SUCCESS" {
			return errAgentFailed
		}
		review.text, review.done = e.Result.Response, true
	default:
		return errAgentActivity
	}
	return nil
}

func copilotEvent(line []byte, review *agentReview) error {
	var e struct {
		runnerUsage
		Type string `json:"type"`
		Data struct {
			Model        string `json:"model"`
			NewModel     string `json:"newModel"`
			FinishReason string `json:"finishReason"`
			ErrorType    string `json:"errorType"`
			Content      string `json:"content"`
			ChosenModel  string `json:"chosenModel"`
			ServerTools  *struct {
				Items  []jsontext.Value `json:"items"`
				Blocks []jsontext.Value `json:"rawContentBlocks"`
			} `json:"serverTools"`
			FileEdit bool             `json:"containsBuiltInFileEditRequest"`
			NumTools int              `json:"numToolCalls"`
			Tools    []jsontext.Value `json:"toolRequests"`
		} `json:"data"`
		Exit *int `json:"exitCode"`
	}
	if json.Unmarshal(line, &e) != nil || e.Type == "" {
		return errInvalidResponse
	}
	if hosted := e.Data.ServerTools; hosted != nil && (len(hosted.Items) > 0 || len(hosted.Blocks) > 0) {
		return errAgentActivity
	}
	if e.Data.FileEdit || e.Data.NumTools > 0 || len(e.Data.Tools) != 0 || e.Data.FinishReason == "tool_calls" || e.Data.FinishReason == "tool_use" {
		return errAgentActivity
	}
	switch e.Type {
	case "assistant.message":
		if e.Data.Content != "" {
			review.text = e.Data.Content
		}
	case "session.auto_mode_resolved":
		review.model = e.Data.ChosenModel
	case "session.model_change":
		review.model = e.Data.NewModel
	case "assistant.usage", "assistant.turn_start", "assistant.turn_end", "assistant.message_delta",
		"assistant.message_start", "assistant.streaming_delta", "assistant.intent", "assistant.reasoning", "assistant.reasoning_delta", "assistant.idle", "user.message",
		"model.call_start", "model.call_failure", "model.call_finished", "model.call_final_result",
		"session.title_changed", "session.usage_info", "session.start", "session.usage_checkpoint", "session.shutdown", "session.idle", "session.info",
		"session.sandbox_state_changed", "session.custom_agents_updated", "session.skills_loaded",
		"session.mcp_servers_loaded", "session.tools_updated", "instruction.update":
	case "session.error":
		if e.Data.ErrorType == "quota" {
			return errQuota
		}
		return errAgentFailed
	case "result":
		*review.usage = e.runnerUsage
		if e.Exit == nil {
			return errInvalidResponse
		}
		if *e.Exit != 0 {
			return errAgentFailed
		}
		review.done = true
	default:
		return errAgentActivity
	}
	if e.Data.Model != "" && (e.Type == "assistant.message" || e.Type == "assistant.usage" || e.Type == "model.call_final_result" || e.Type == "model.call_start") {
		review.model = e.Data.Model
	}
	return nil
}
