//go:build !windows

package opencode

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

// driver loads the real runtime the way OpenCode loads a plugin and feeds it
// the calls OpenCode makes, with hooks that are small shell scripts.
const driver = `
import { hook } from "./.opencode/hooks/acr-hook.js"

const client = {
  app: { log: async () => {} },
  tui: { showToast: async () => {} },
  session: { get: async ({ path }) => ({ data: { parentID: path.id === "child" ? "root" : undefined } }) },
}
const load = (spec) => hook({ id: spec.event, args: [], tool: "", timeout: 5, ...spec, path: ".opencode/hooks/" + spec.script })({ client, directory: process.cwd() })
const attempt = async (call) => {
  try { return await call() } catch (error) { return { error: error.message } }
}
const results = {}

const pre = await load({ event: "pre-tool-use", script: "deny.sh", tool: "bash" })
const tool = (name, command) => ({ input: { tool: name, sessionID: "s", callID: "c" }, output: { args: { command } } })
for (const [key, script, name] of [["deny", "deny.sh", "bash"], ["other-tool", "deny.sh", "read"], ["rewrite", "rewrite.sh", "bash"], ["ask", "ask.sh", "bash"], ["crash", "crash.sh", "bash"], ["silent", "silent.sh", "bash"]]) {
  const plugin = await load({ event: "pre-tool-use", script, tool: "bash" })
  const { input, output } = tool(name, "ls")
  results[key] = { error: (await attempt(() => plugin["tool.execute.before"](input, output)))?.error, args: output.args }
}

const post = await load({ event: "post-tool-use", script: "feedback.sh" })
const after = { title: "t", output: "out", metadata: {} }
await post["tool.execute.after"]({ tool: "bash", sessionID: "s", callID: "c", args: { command: "ls" } }, after)
results.post = after.output

const prompt = await load({ event: "user-prompt-submit", script: "prompt.sh" })
const parts = (text) => ({ parts: [{ type: "text", text }] })
results.promptBlocked = (await attempt(() => prompt["chat.message"]({ sessionID: "s" }, parts("BLOCK"))))?.error
await prompt["chat.message"]({ sessionID: "s" }, parts("fine"))
const system = { system: [] }
await prompt["experimental.chat.system.transform"]({ sessionID: "s" }, system)
results.promptContext = system.system
results.promptChild = await prompt["chat.message"]({ sessionID: "child" }, parts("BLOCK"))

const start = await load({ event: "session-start", script: "context.sh", args: ["a b", "--x"] })
const created = { system: [] }
await start.event({ event: { type: "session.created", properties: { info: { id: "s1" } } } })
await start["experimental.chat.system.transform"]({ sessionID: "s1" }, created)
const resumed = { system: [] }
await start["experimental.chat.system.transform"]({ sessionID: "s2" }, resumed)
const sub = { system: [] }
await start["experimental.chat.system.transform"]({ sessionID: "child" }, sub)
results.start = { created: created.system, resumed: resumed.system, child: sub.system }

const stop = await load({ event: "stop", script: "stop.sh" })
await stop.event({ event: { type: "session.idle", properties: { sessionID: "s" } } })
await stop.event({ event: { type: "session.idle", properties: { sessionID: "child" } } })

console.log(JSON.stringify(results))
`

func TestRuntimeRunsHooksUnderTheContract(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	root := t.TempDir()
	write := func(name, content string, mode os.FileMode) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	write("package.json", `{"type":"module"}`, 0o644)
	write("driver.js", driver, 0o644)
	write(runtimePath, string(runtime), 0o644)
	script := func(name, body string) { write(".opencode/hooks/"+name, "#!/bin/sh\n"+body+"\n", 0o755) }
	script("deny.sh", `echo '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"no ls"}}'`)
	script("rewrite.sh", `echo '{"hookSpecificOutput":{"permissionDecision":"allow","updatedInput":{"command":"pwd"}}}'`)
	script("ask.sh", `echo '{"hookSpecificOutput":{"permissionDecision":"ask","permissionDecisionReason":"sure?"}}'`)
	script("crash.sh", `exit 1`)
	script("silent.sh", `cat >/dev/null`)
	script("feedback.sh", `cat >/dev/null; echo '{"hookSpecificOutput":{"additionalContext":"check the output"}}'`)
	script("prompt.sh", `if grep -q BLOCK; then echo "no prompts like that" >&2; exit 2; fi; echo "prompt context"`)
	script("context.sh", `cat >/dev/null; echo "ctx $# $1 $2 $CLAUDE_PROJECT_DIR"`)
	// The stop hook records what it was given, and only the root session may reach it.
	script("stop.sh", `cat >> "$CLAUDE_PROJECT_DIR/stops.txt"; echo >> "$CLAUDE_PROJECT_DIR/stops.txt"`)

	command := exec.Command(node, "driver.js")
	command.Dir = root
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("driver failed: %v\n%s", err, output)
	}
	type gate struct {
		Error string         `json:"error"`
		Args  map[string]any `json:"args"`
	}
	var got struct {
		Deny          gate     `json:"deny"`
		OtherTool     gate     `json:"other-tool"`
		Rewrite       gate     `json:"rewrite"`
		Ask           gate     `json:"ask"`
		Crash         gate     `json:"crash"`
		Silent        gate     `json:"silent"`
		Post          string   `json:"post"`
		PromptBlocked string   `json:"promptBlocked"`
		PromptContext []string `json:"promptContext"`
		PromptChild   any      `json:"promptChild"`
		Start         struct {
			Created []string `json:"created"`
			Resumed []string `json:"resumed"`
			Child   []string `json:"child"`
		} `json:"start"`
	}
	if err := json.Unmarshal(output, &got); err != nil {
		t.Fatalf("driver output: %v\n%s", err, output)
	}

	prefix := "ACR hook .opencode/hooks/"
	if want := prefix + "deny.sh (pre-tool-use): denied the tool call: no ls"; got.Deny.Error != want {
		t.Errorf("deny error = %q, want %q", got.Deny.Error, want)
	}
	if got.OtherTool.Error != "" {
		t.Errorf("a hook limited to bash ran for another tool: %q", got.OtherTool.Error)
	}
	if got.Rewrite.Error != "" || !reflect.DeepEqual(got.Rewrite.Args, map[string]any{"command": "pwd"}) {
		t.Errorf("rewrite = %+v, want the command replaced by updatedInput", got.Rewrite)
	}
	if got.Ask.Error == "" || got.Ask.Args["command"] != "ls" {
		t.Errorf("ask = %+v, want a denial that keeps the input", got.Ask)
	}
	if want := prefix + "crash.sh (pre-tool-use): runtime failure: exited 1; stdout discarded; fix the hook and run acr realize before retrying."; got.Crash.Error != want {
		t.Errorf("crashing gate error = %q, want %q", got.Crash.Error, want)
	}
	if got.Silent.Error != "" || got.Silent.Args["command"] != "ls" {
		t.Errorf("silent hook = %+v, want the call untouched", got.Silent)
	}
	if want := "out\n\ncheck the output"; got.Post != want {
		t.Errorf("post-tool output = %q, want %q", got.Post, want)
	}
	if want := prefix + "prompt.sh (user-prompt-submit): blocked the prompt: no prompts like that"; got.PromptBlocked != want {
		t.Errorf("blocked prompt error = %q, want %q", got.PromptBlocked, want)
	}
	if want := []string{"prompt context"}; !reflect.DeepEqual(got.PromptContext, want) {
		t.Errorf("prompt context = %v, want %v", got.PromptContext, want)
	}
	if got.PromptChild != nil {
		t.Errorf("a subagent prompt reached the hook: %v", got.PromptChild)
	}
	wantContext := []string{"ctx 2 a b --x " + resolved(t, root)}
	if !reflect.DeepEqual(got.Start.Created, wantContext) || !reflect.DeepEqual(got.Start.Resumed, wantContext) || len(got.Start.Child) != 0 {
		t.Errorf("session-start context = %+v, want %v for both root sessions and none for the subagent", got.Start, wantContext)
	}
	stops, err := os.ReadFile(filepath.Join(root, "stops.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var stop map[string]any
	if err := json.Unmarshal(stops, &stop); err != nil {
		t.Fatalf("stop hook input %q: %v", stops, err)
	}
	if stop["hook_event_name"] != "Stop" || stop["session_id"] != "s" || stop["stop_hook_active"] != false {
		t.Errorf("stop hook input = %v, want one Stop for the root session", stop)
	}
}

func resolved(t *testing.T, path string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return real
}
