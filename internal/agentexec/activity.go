package agentexec

import (
	json "encoding/json/v2"
	"slices"
	"strings"
)

// ActivityFree reports whether an event has readable metadata and contains no isolated-session activity.
func ActivityFree(line []byte) bool {
	var fields map[string]any
	return json.Unmarshal(line, &fields) == nil && fields != nil && !IsolatedActivity(fields)
}

// Inspect protocol metadata, never the strings containing prompts or answers.
func IsolatedActivity(value any) bool {
	switch v := value.(type) {
	case []any:
		return slices.ContainsFunc(v, IsolatedActivity)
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
			if IsolatedActivity(child) {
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
