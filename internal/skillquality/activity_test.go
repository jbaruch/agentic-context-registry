package skillquality

import (
	"fmt"
	"strings"
	"testing"
)

// Wire discriminators for the headless modes used by review, grouped by emitter.
// Each event is checked alone so another event cannot mask a missed rejection.
func TestReviewActivityInventory(t *testing.T) {
	for _, tc := range []struct{ runner, envelope, kinds string }{
		// Claude Code 2.1.352: https://code.claude.com/docs/en/agent-sdk/typescript
		{"claude", `{"type":"assistant","message":{"content":[{"type":"%s"}]}}`, "tool_use server_tool_use mcp_tool_use mcp_tool_result web_search_tool_result web_fetch_tool_result code_execution_tool_result bash_code_execution_tool_result text_editor_code_execution_tool_result tool_search_tool_result computer_tool_result"},
		{"claude", `{"type":"user","message":{"content":[{"type":"%s"}]}}`, "tool_result"},
		{"claude", `{"type":"stream_event","event":{"type":"content_block_start","content_block":{"type":"%s"}}}`, "tool_use server_tool_use"},
		{"claude", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"%s"}}}`, "input_json_delta"},
		{"claude", `{"type":"%s"}`, "tool_progress tool_use_summary"},
		{"claude", `{"type":"control_request","request":{"subtype":"%s"}}`, "can_use_tool"},
		{"claude", `{"type":"system","subtype":"%s"}`, "permission_denied hook_started hook_progress hook_response files_persisted local_command_output plugin_install"},
		{"claude", `{"type":"system","subtype":"informational","%s":"call"}`, "tool_use_id"},
		{"claude", `{"type":"user","%s":{"content":"read"}}`, "tool_use_result"},
		{"claude", `{"type":"%s","parent_tool_use_id":"agent"}`, "assistant user"},
		{"claude", `{"type":"result","%s":[{"name":"read"}]}`, "permission_denials"},
		// https://github.com/openai/codex/blob/rust-v0.180.0/codex-rs/exec/src/exec_events.rs
		{"codex", `{"type":"item.started","item":{"type":"%s"}}`, "command_execution mcp_tool_call tool_call collab_tool_call web_search todo_list"},
		{"codex", `{"type":"item.updated","item":{"type":"%s"}}`, "todo_list"},
		{"codex", `{"type":"item.completed","item":{"type":"%s"}}`, "command_execution file_change mcp_tool_call tool_call function_call_output hook_prompt sub_agent_activity collab_tool_call web_search todo_list"},
		// Cursor 2026.12.29-c9d2c23, dist-package/7675.index.js stream writer.
		{"cursor", `{"type":"tool_call","subtype":"%s"}`, "started completed"},
		{"cursor", `{"type":"interaction_query","subtype":"%s"}`, "request response"},
		{"cursor", `{"type":"system","subtype":"%s"}`, "background_shell_timeout"},
		// Grok 1.0.122: https://github.com/xai-org/grok-build/blob/main/crates/codegen/xai-grok-pager/docs/user-guide/14-headless-mode.md
		{"grok", `{"type":"assistant","message":{"content":[{"type":"%s"}]}}`, "tool_use server_tool_use web_search_tool_result"},
		{"grok", `{"type":"user","message":{"content":[{"type":"%s"}]}}`, "tool_result"},
		{"grok", `{"type":"%s"}`, "tool_call tool_call_update"},
		{"grok", `{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"%s"}}}`, "input_json_delta"},
		// Antigravity 1.6.5: https://antigravity.google/docs/cli/headless/#tool-calls-in-the-stream
		{"antigravity", `{"event":"step_update","step_update":{"step_type":"%s"}}`, "tool"},
		{"antigravity", `{"event":"step_update","step_update":{"%s":"run_command"}}`, "tool_name"},
		{"antigravity", `{"event":"step_update","step_update":{"%s":{"name":"run_command"}}}`, "tool_info"},
		{"antigravity", `{"event":"step_update","step_update":{"%s":{"subagents":[{}]}}}`, "subagent_info"},
		// Copilot CLI 1.0.129, copilot-sdk/generated/session-events.d.ts.
		{"copilot", `{"type":"%s"}`, "tool.user_requested tool.execution_start tool.execution_progress tool.execution_complete tool.shell_output tool_search.activated assistant.tool_call_delta assistant.server_tool_progress external_tool.requested external_tool.completed mcp_app.tool_call_complete skill.invoked"},
		{"copilot", `{"type":"%s"}`, "subagent.started subagent.configured subagent.completed subagent.failed subagent.selected subagent.deselected hook.start hook.progress hook.end"},
		{"copilot", `{"type":"%s"}`, "permission.requested permission.completed permission.carriedForward permission.messageAuthorization permission.messageAuthorizationRead permission.messageAuthorizationDegraded permission.assentDetected permission.contextualAuthorization session.permission_recovery"},
		{"copilot", `{"type":"assistant.message","data":{"%s":[{"name":"read"}]}}`, "toolRequests"},
		{"copilot", `{"type":"assistant.message","data":{"serverTools":{"%s":[{"id":"call"}]}}}`, "items rawContentBlocks"},
		{"copilot", `{"type":"assistant.usage","data":{"finishReason":"%s"}}`, "tool_calls"},
		{"copilot", `{"type":"model.call_finished","data":{"%s":true}}`, "containsBuiltInFileEditRequest"},
		{"copilot", `{"type":"session.completion_receipt","data":{"finalTool":{"%s":"id"}}}`, "toolCallId"},
		{"copilot", `{"type":"session.task_complete","data":{"blockedActions":[{"%s":"id"}]}}`, "toolCallId"},
		{"copilot", `{"type":"assistant.fusion_phase_activity","data":{"activity":"%s"}}`, "tool_started tool_completed"},
		{"copilot", `{"type":"%s","data":{"parentToolCallId":"id"}}`, "assistant.turn_start assistant.turn_end model.call_failure"},
		{"copilot", `{"type":"%s","data":{"toolCallId":"id"}}`, "assistant.fusion_phase_activity user_input.requested elicitation.requested human_response.recorded"},
	} {
		for _, kind := range strings.Fields(tc.kinds) {
			t.Run(tc.runner+"/"+kind, func(t *testing.T) {
				line := fmt.Sprintf(tc.envelope, kind)
				review := agentReview{runner: tc.runner}
				if err := review.consume([]byte(line)); !stopsReview(err) {
					t.Fatalf("accepted activity in %s: %v", line, err)
				}
			})
		}
	}
}

func TestReviewToolCallFields(t *testing.T) {
	for _, tc := range []struct {
		payload string
		active  bool
	}{
		{`{"tool_calls":[{"name":"read"}]}`, true},
		{`{"toolCalls":[],"toolRequests":{},"tool_call_id":"","tool_use_id":null}`, false},
		{`{"command":"summary","arguments":{"file":"report"},"input":{"tokenCount":17}}`, false},
		{`{"serverTools":{"provider":"github","items":[]},"containsBuiltInFileEditRequest":false}`, false},
		{`{"numToolCalls":0,"toolDefinitionsTokens":17,"finishReason":"stop"}`, false},
	} {
		review := agentReview{runner: "copilot"}
		err := review.consume([]byte(`{"type":"ui_progress","data":` + tc.payload + `}`))
		if (err != nil) != tc.active || tc.active && !stopsReview(err) {
			t.Errorf("%s: %v", tc.payload, err)
		}
	}
}

func TestReviewIgnoresClaudeBackgroundTasks(t *testing.T) {
	for _, kind := range []string{"task_started", "task_updated", "task_notification", "background_tasks_changed"} {
		review := agentReview{runner: "claude"}
		if err := review.consume([]byte(`{"type":"system","subtype":"` + kind + `"}`)); err != nil {
			t.Errorf("%s: %v", kind, err)
		}
	}
	review := agentReview{runner: "claude"}
	if err := review.consume([]byte(`{"type":"assistant","error":"rate_limit"}`)); err != nil || review.pending != attemptFailure("quota exhausted") {
		t.Errorf("rate limit: %v, pending %v", err, review.pending)
	}
}
