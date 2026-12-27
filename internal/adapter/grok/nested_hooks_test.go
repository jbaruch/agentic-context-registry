package grok

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/cursor"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// Replay the bindings each host actually loads. Grok marks imported Cursor
// entries with CURSOR_VERSION even when it starts outside another agent.
func TestNestedHookDispatch(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Grok native hooks require macOS or Linux")
	}
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ".git/HEAD"), "ref: refs/heads/main\n")
	writeFile(t, filepath.Join(root, "agents.yaml"), "fixture")
	writeFile(t, filepath.Join(root, runtimePath), string(adapter.GrokHookTranslator()))
	writeFile(t, filepath.Join(root, ".cursor/hooks/acr-hook.py"), string(adapter.HookTranslator()))
	const target = "record.sh"
	writeFile(t, filepath.Join(root, target), "#!/bin/sh\ncat >/dev/null && printf '%s\\n' \"$1\" >> \"$dispatch_log\"\n")
	if err := os.Chmod(filepath.Join(root, target), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, event := range adapter.SortedEvents() {
		owner := adapter.OwnerRef{Event: event}
		commands := map[string]string{
			"grok":   (hookProjection{owner: owner, target: target, args: []string{"grok"}}).command("").Command,
			"claude": (claudecode.Adapter{StandDown: []string{"grok", "cursor"}}).HookCommand(owner, target, []string{"claude"}),
			"cursor": (cursor.Adapter{StandDown: []string{"grok"}}).HookCommand(owner, target, []string{"cursor"}),
		}
		for _, host := range []string{"grok", "claude", "cursor"} {
			// Either ordering of two ancestors leaves the same inherited markers.
			for _, parent := range []string{"shell", "grok", "claude", "cursor", "grok+claude", "grok+cursor", "claude+cursor"} {
				if strings.Contains(parent, host) {
					continue
				}
				for _, imports := range []bool{false, true} {
					if host == "claude" && imports {
						continue // Claude Code only loads its own binding.
					}
					t.Run(fmt.Sprintf("%s/%s-in-%s/imports-%t", event, host, parent, imports), func(t *testing.T) {
						log := filepath.Join(t.TempDir(), "calls")
						loads := []string{host}
						if host == "grok" || host == "cursor" && imports {
							loads = append(loads, "claude")
						}
						if host == "grok" && imports {
							loads = append(loads, "cursor")
						}
						for _, binding := range loads {
							replayNestedHook(t, root, log, host, parent, binding, event, commands[binding])
						}
						calls, err := os.ReadFile(log)
						if err != nil || string(calls) != host+"\n" {
							t.Fatalf("dispatches = %q (%v), want only %s", calls, err, host)
						}
					})
				}
			}
		}
	}
}

func replayNestedHook(t *testing.T, root, log, host, parent, binding string, event manifest.HookEvent, command string) {
	t.Helper()
	payload := map[string]any{
		"session_id": "current", "hook_event_name": nativeEvents[event], "cwd": root,
	}
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", command)
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "dispatch_log=" + log, "CLAUDE_PROJECT_DIR=" + root}
	if host == "claude" || strings.Contains(parent, "claude") {
		cmd.Env = append(cmd.Env, "CLAUDECODE=1")
	}
	if host == "grok" || strings.Contains(parent, "grok") {
		id := "parent"
		if host == "grok" {
			id = "current"
		}
		cmd.Env = append(cmd.Env, "GROK_SESSION_ID="+id, "GROK_HOOK_EVENT="+strings.ReplaceAll(string(event), "-", "_"), "GROK_WORKSPACE_ROOT="+root)
	}
	if host == "cursor" || strings.Contains(parent, "cursor") || binding == "cursor" {
		cmd.Env = append(cmd.Env, "CURSOR_VERSION=headless")
	}
	if host == "cursor" || binding == "cursor" {
		native := nativeEvents[event]
		payload["hook_event_name"] = strings.ToLower(native[:1]) + native[1:]
		if event == manifest.HookUserPromptSubmit {
			payload["hook_event_name"] = "beforeSubmitPrompt"
		}
		payload["cursor_version"] = "headless"
		payload["conversation_id"] = "current"
	} else if host == "grok" {
		payload["sessionId"], payload["workspaceRoot"] = "current", root
		payload["hookEventName"] = strings.ReplaceAll(string(event), "-", "_")
		payload["toolName"], payload["toolUseId"], payload["toolInput"] = "read_file", "call", map[string]string{}
		payload["reason"], payload["prompt"] = "end_turn", "hello"
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdin = strings.NewReader(string(data))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	output, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v: %s", binding, err, stderr.String())
	}
	// Grok rejects empty stdout from an imported failClosed Cursor hook.
	if host == "grok" && binding == "cursor" && (event == manifest.HookUserPromptSubmit || event == manifest.HookPreToolUse) {
		if strings.TrimSpace(string(output)) != "{}" {
			t.Fatalf("imported Cursor %s reply = %q, want {}", event, string(output))
		}
	}
}
