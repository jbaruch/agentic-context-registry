package realizeapp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter/grok"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestGrokNativeHookContract(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Grok native hook projection is scoped to Linux and macOS")
	}
	for _, subdir := range []string{"", "nested '$ notes"} {
		name := "root"
		if subdir != "" {
			name = "nested"
		}
		t.Run(name, func(t *testing.T) { testGrokNativeHooks(t, subdir) })
	}
}

func testGrokNativeHooks(t *testing.T, subdir string) {
	t.Helper()
	base, packageRoot, state, value := realizationFixture(t)
	workspace := filepath.Join(base, "checkout '$ notes")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	initRepository(t, workspace)
	project := filepath.Join(workspace, subdir)
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	const fixture = `#!/bin/bash
set -euo pipefail
printf '%s\n' "$#" "$1" "$2" "$(pwd -P)" > "$CLAUDE_PROJECT_DIR/argv"
/bin/cat > "$CLAUDE_PROJECT_DIR/input.json"
case "$(/bin/cat "$CLAUDE_PROJECT_DIR/reply-mode")" in
  exit2) printf '%s\n' 'fixture exit two' >&2; exit 2 ;;
  exit2-empty) exit 2 ;;
  crash) printf '%s\n' '[acr] stale index'; exit 7 ;;
  timeout) printf '%s\n' '{"decision":"block","reason":"partial reply"}'; exec /bin/sleep 30 ;;
  reply) exec /bin/cat "$CLAUDE_PROJECT_DIR/reply" ;;
  *) exit 9 ;;
esac
`
	writeFixture(t, filepath.Join(packageRoot, "hooks", "fixture.sh"), []byte(fixture), 0o755)
	args := []string{"# ' literal $", ""}
	value.Artifacts.Hooks = []manifest.HookArtifact{
		{ID: "start", Event: manifest.HookSessionStart, Path: "hooks/fixture.sh", Args: args},
		{ID: "gate", Event: manifest.HookPreToolUse, Path: "hooks/fixture.sh", Args: args},
		{ID: "prompt", Event: manifest.HookUserPromptSubmit, Path: "hooks/fixture.sh", Args: args},
		{ID: "end", Event: manifest.HookSessionEnd, Path: "hooks/fixture.sh", Args: args},
		{ID: "after", Event: manifest.HookPostToolUse, Path: "hooks/fixture.sh", Args: args},
		{ID: "stop", Event: manifest.HookStop, Path: "hooks/fixture.sh", Args: args},
	}
	state.Project.Agents, state.Project.Freshness = []string{"grok"}, "none"
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	userConfig := filepath.Join(project, ".grok/hooks/user.json")
	user := []byte("{\"hooks\":{}}\n")
	writeFixture(t, userConfig, user, 0o644)
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	for _, operation := range []string{"realize", "check"} {
		stdout, stderr, status := runCLI(t, application, operation, "--project", project, "--json")
		if status != cli.ExitSuccess {
			t.Fatalf("%s exit = %d, stdout = %q, stderr = %q", operation, status, stdout, stderr)
		}
		if notices := grokNotices(t, stdout); len(notices) != 0 {
			t.Fatalf("%s notices = %#v", operation, notices)
		}
	}
	if got := readProjectFile(t, project, ".grok/hooks/user.json"); !bytes.Equal(got, user) {
		t.Fatalf("user hook config changed: %q", got)
	}
	config := readProjectFile(t, project, grok.HooksConfig)
	if bytes.Contains(config, []byte(base)) {
		t.Fatalf("config contains checkout location: %s", config)
	}
	type handler struct {
		Type       string
		Command    string
		Timeout    int
		FailClosed bool
	}
	var document struct {
		Hooks map[string][]struct{ Hooks []handler }
	}
	if err := json.Unmarshal(config, &document); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"SessionStart", "PreToolUse", "UserPromptSubmit", "SessionEnd", "PostToolUse", "Stop"} {
		groups := document.Hooks[event]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 {
			t.Fatalf("%s has unexpected handlers: %#v", event, groups)
		}
		hook := groups[0].Hooks[0]
		timeout := 5
		if event == "Stop" {
			timeout = 600
		}
		if hook.Type != "command" || hook.Timeout != timeout || hook.FailClosed != (event == "PreToolUse" || event == "UserPromptSubmit") {
			t.Fatalf("%s handler = %#v", event, hook)
		}
	}
	if len(document.Hooks) != 6 {
		t.Fatalf("unexpected events: %v", document.Hooks)
	}
	if subdir != "" {
		if _, err := os.Stat(filepath.Join(workspace, grok.HooksConfig)); !os.IsNotExist(err) {
			t.Fatalf("nested realization wrote outside the ACR project: %v", err)
		}
	}
	// Use the original configuration bytes after relocation. No Grok CLI
	// runs here, only the generated native command with synthetic stdin.
	moved := filepath.Join(base, "relocated '$ checkout")
	if err := os.Rename(workspace, moved); err != nil {
		t.Fatal(err)
	}
	workspace, project = moved, filepath.Join(moved, subdir)
	run := func(event string, input map[string]any, root, searchPath string) (string, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/bin/bash", "-c", document.Hooks[event][0].Hooks[0].Command)
		cmd.Dir = workspace
		cmd.Env = append(os.Environ(), "GROK_WORKSPACE_ROOT="+root, "PATH="+searchPath)
		data, err := json.Marshal(input)
		if err != nil {
			t.Fatal(err)
		}
		cmd.Stdin = bytes.NewReader(data)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s command failed: %v: %s", event, err, &stderr)
		}
		return strings.TrimSpace(string(out)), stderr.String()
	}
	writeReply := func(mode, reply string) {
		t.Helper()
		writeFixture(t, filepath.Join(project, "reply-mode"), []byte(mode), 0o644)
		writeFixture(t, filepath.Join(project, "reply"), []byte(reply), 0o644)
	}
	toolInput := map[string]any{
		"hookEventName": "pre_tool_use", "sessionId": "test-session", "cwd": project, "workspaceRoot": workspace,
		"toolName": "read_file", "toolUseId": "test-call", "toolInput": map[string]string{"target_file": "sample.txt"},
	}
	startInput := map[string]any{"hookEventName": "session_start", "sessionId": "test-session", "cwd": project, "workspaceRoot": workspace}
	searchPath := os.Getenv("PATH")
	writeReply("reply", "fixture startup feedback")
	if reply, diagnostic := run("SessionStart", startInput, workspace, searchPath); reply != "{}" || !strings.Contains(diagnostic, "fixture startup feedback") {
		t.Fatalf("startup reply = %q, diagnostic = %q", reply, diagnostic)
	}
	input := func() map[string]any {
		t.Helper()
		var fields map[string]any
		if err := json.Unmarshal(readProjectFile(t, project, "input.json"), &fields); err != nil {
			t.Fatal(err)
		}
		return fields
	}
	if fields := input(); fields["hook_event_name"] != "SessionStart" || fields["source"] != "startup" || fields["session_id"] != "test-session" {
		t.Fatalf("canonical startup fields = %v", fields)
	}
	writeReply("reply", `{"hookSpecificOutput":{"hookEventName":"PreToolUse","additionalContext":"context only"}}`)
	if reply, diagnostic := run("PreToolUse", toolInput, workspace, searchPath); reply != "{}" || diagnostic != "" {
		t.Fatalf("neutral reply = %q, diagnostic = %q", reply, diagnostic)
	}
	fields := input()
	wantArgs := map[string]any{"target_file": "sample.txt"}
	if fields["hook_event_name"] != "PreToolUse" || fields["session_id"] != "test-session" || fields["cwd"] != project ||
		fields["tool_name"] != "read_file" || fields["tool_use_id"] != "test-call" || !reflect.DeepEqual(fields["tool_input"], wantArgs) {
		t.Fatalf("canonical tool fields = %v", fields)
	}
	physical, err := filepath.EvalSymlinks(project)
	if err != nil {
		t.Fatal(err)
	}
	if argv := string(readProjectFile(t, project, "argv")); argv != "2\n# ' literal $\n\n"+physical+"\n" {
		t.Fatalf("literal argv and project directory = %q", argv)
	}
	assertDenial := func(reply, reason string) {
		t.Helper()
		var denial struct{ Decision, Reason string }
		if err := json.Unmarshal([]byte(reply), &denial); err != nil || denial.Decision != "deny" || !strings.Contains(denial.Reason, reason) {
			t.Fatalf("expected native denial mentioning %q, got %q (%v)", reason, reply, err)
		}
	}
	for _, test := range []struct{ mode, output, reason string }{
		{"reply", `{"hookSpecificOutput":{"permissionDecision":"deny","permissionDecisionReason":"fixture policy"}}`, "fixture policy"},
		{"exit2", "", "fixture exit two"},
		{"reply", "{", "invalid hook response"},
		{"reply", `[acr] stale index`, "invalid hook response"},
		{"reply", `[{"decision":"block"}]`, "invalid hook response"},
		{"reply", `{"hookSpecificOutput":{"permissionDecision":"ask"}}`, "cannot express"},
		{"reply", `{"hookSpecificOutput":{"permissionDecision":"allow"}}`, "cannot express"},
		{"reply", `{"hookSpecificOutput":{"updatedInput":{}}}`, "input rewrite"},
		{"crash", "", "exited 7"},
		{"timeout", "", "timed out"},
	} {
		writeReply(test.mode, test.output)
		reply, _ := run("PreToolUse", toolInput, workspace, searchPath)
		assertDenial(reply, test.reason)
	}
	toolInput["toolInputTruncated"] = true
	reply, _ := run("PreToolUse", toolInput, workspace, searchPath)
	assertDenial(reply, "invalid native stdin")
	delete(toolInput, "toolInputTruncated")
	reply, _ = run("PreToolUse", toolInput, "", searchPath)
	assertDenial(reply, "GROK_WORKSPACE_ROOT")
	reply, _ = run("PreToolUse", toolInput, workspace, t.TempDir())
	assertDenial(reply, "Python >= 3.9 is unavailable")
	brokenPath := t.TempDir()
	writeFixture(t, filepath.Join(brokenPath, "python3"), []byte("#!/bin/bash\nprintf 'not a native reply'\nexit 7\n"), 0o755)
	reply, _ = run("PreToolUse", toolInput, workspace, brokenPath)
	assertDenial(reply, "translator failed")
	if subdir != "" {
		common := func(event string) map[string]any {
			return map[string]any{
				"hookEventName": event, "sessionId": "test-session", "cwd": project, "workspaceRoot": workspace,
				"transcriptPath": nil, "permissionMode": "fixture",
			}
		}
		assertCanonical := func(event string) map[string]any {
			t.Helper()
			fields := input()
			transcript, hasTranscript := fields["transcript_path"]
			if fields["hook_event_name"] != event || fields["session_id"] != "test-session" || fields["cwd"] != project ||
				fields["workspaceRoot"] != workspace || fields["permissionMode"] != "fixture" || !hasTranscript || transcript != nil {
				t.Fatalf("%s common canonical fields = %v", event, fields)
			}
			return fields
		}
		prompt := common("user_prompt_submit")
		prompt["prompt"], prompt["promptId"] = "fixture prompt", "test-prompt"
		end := common("session_end")
		end["reason"] = "shutdown"
		after := common("post_tool_use")
		after["toolName"], after["toolInput"], after["toolUseId"] = "read_file", wantArgs, "test-call"
		writeReply("reply", "")
		if reply, diagnostic := run("UserPromptSubmit", prompt, workspace, searchPath); reply != "{}" || diagnostic != "" {
			t.Fatalf("neutral prompt reply = %q, diagnostic = %q", reply, diagnostic)
		}
		if fields := assertCanonical("UserPromptSubmit"); fields["prompt"] != "fixture prompt" || fields["promptId"] != "test-prompt" {
			t.Fatalf("canonical prompt fields = %v", fields)
		}
		if reply, diagnostic := run("SessionEnd", end, workspace, searchPath); reply != "{}" || diagnostic != "" {
			t.Fatalf("neutral shutdown reply = %q, diagnostic = %q", reply, diagnostic)
		}
		if fields := assertCanonical("SessionEnd"); fields["reason"] != "shutdown" {
			t.Fatalf("canonical shutdown fields = %v", fields)
		}
		for _, result := range []struct {
			key  string
			data any
		}{
			{"toolResult", map[string]any{"content": []any{"fixture", float64(42)}}},
			{"tool_response", []any{false, "fixture"}},
			{"toolResult", nil},
		} {
			after[result.key] = result.data
			if reply, diagnostic := run("PostToolUse", after, workspace, searchPath); reply != "{}" || diagnostic != "" {
				t.Fatalf("neutral post-tool reply = %q, diagnostic = %q", reply, diagnostic)
			}
			fields := assertCanonical("PostToolUse")
			toolResponse, present := fields["tool_response"]
			if fields["tool_name"] != "read_file" || fields["tool_use_id"] != "test-call" ||
				!reflect.DeepEqual(fields["tool_input"], wantArgs) || !present || !reflect.DeepEqual(toolResponse, result.data) ||
				!reflect.DeepEqual(fields[result.key], result.data) {
				t.Fatalf("canonical post-tool fields = %v", fields)
			}
			delete(after, result.key)
		}
		assertBlock := func(reply, reason string) {
			t.Helper()
			var block struct{ Decision, Reason string }
			if err := json.Unmarshal([]byte(reply), &block); err != nil || block.Decision != "block" ||
				!strings.Contains(block.Reason, reason) || strings.Contains(block.Reason, "partial reply") ||
				strings.Contains(block.Reason, "drop this context") || strings.Contains(block.Reason, "stale index") {
				t.Fatalf("expected native block mentioning %q, got %q (%v)", reason, reply, err)
			}
		}
		for _, test := range []struct{ mode, output, reason string }{
			{"reply", `{"decision":"block","reason":"fixture policy","hookSpecificOutput":{"additionalContext":"drop this context"}}`, "fixture policy"},
			{"reply", `{"decision":"block","reason":"  "}`, "blocked the prompt"},
			{"reply", `{"continue":false,"reason":"fixture stop"}`, "fixture stop"},
			{"exit2", "", "fixture exit two"},
			{"exit2-empty", "", "blocked the prompt"},
			{"reply", "{", "invalid hook response"},
			{"reply", `{"decision":"approve"}`, "invalid hook response"},
			{"crash", "", "exited 7"},
			{"timeout", "", "timed out"},
		} {
			writeReply(test.mode, test.output)
			reply, diagnostic := run("UserPromptSubmit", prompt, workspace, searchPath)
			assertBlock(reply, test.reason)
			if strings.Contains(test.output, "additionalContext") && !strings.Contains(diagnostic, "dropped unsupported hook output") {
				t.Fatalf("missing unsupported context diagnostic: %q", diagnostic)
			}
		}
		for _, text := range []string{
			"plain prompt feedback",
			"[info] prompt feedback",
			" \n[acr] stale index",
			`[{"decision":"block"}]`,
			`[{"decision":"block"}`,
			`{"hookSpecificOutput":{"additionalContext":"fixture context"}}`,
		} {
			writeReply("reply", text)
			if reply, diagnostic := run("UserPromptSubmit", prompt, workspace, searchPath); reply != "{}" || !strings.Contains(diagnostic, "dropped unsupported hook output") {
				t.Fatalf("prompt context reply = %q, diagnostic = %q", reply, diagnostic)
			}
		}
		reply, _ = run("UserPromptSubmit", common("user_prompt_submit"), workspace, searchPath)
		assertBlock(reply, "invalid native stdin")
		reply, _ = run("UserPromptSubmit", prompt, "", searchPath)
		assertBlock(reply, "GROK_WORKSPACE_ROOT")
		missingPython := t.TempDir()
		reply, _ = run("UserPromptSubmit", prompt, workspace, missingPython)
		assertBlock(reply, "Python >= 3.9 is unavailable")
		reply, _ = run("UserPromptSubmit", prompt, workspace, brokenPath)
		assertBlock(reply, "translator failed")
		for _, passive := range []struct {
			event string
			data  map[string]any
		}{{"SessionEnd", end}, {"PostToolUse", after}} {
			for _, test := range []struct{ mode, output, diagnostic string }{
				{"reply", `{"decision":"block","hookSpecificOutput":{"additionalContext":"fixture context","updatedMCPToolOutput":{"rewritten":true}}}`, "dropped unsupported hook output"},
				{"exit2", "", "ignored exit 2"},
				{"reply", "{", "invalid hook response"},
				{"crash", "", "exited 7"},
				{"timeout", "", "timed out"},
			} {
				writeReply(test.mode, test.output)
				if reply, diagnostic := run(passive.event, passive.data, workspace, searchPath); reply != "{}" ||
					!strings.Contains(diagnostic, test.diagnostic) || strings.Contains(diagnostic, "partial reply") {
					t.Fatalf("%s %s reply = %q, diagnostic = %q", passive.event, test.mode, reply, diagnostic)
				}
			}
			if reply, diagnostic := run(passive.event, passive.data, workspace, missingPython); reply != "{}" || !strings.Contains(diagnostic, "Python >= 3.9 is unavailable") {
				t.Fatalf("%s missing interpreter reply = %q, diagnostic = %q", passive.event, reply, diagnostic)
			}
			if reply, diagnostic := run(passive.event, startInput, workspace, searchPath); reply != "{}" || !strings.Contains(diagnostic, "invalid native stdin") {
				t.Fatalf("%s malformed input reply = %q, diagnostic = %q", passive.event, reply, diagnostic)
			}
		}
		stop := common("stop")
		stop["stopHookActive"], stop["reason"], stop["lastAssistantMessage"] = false, "end_turn", "fixture answer"
		writeReply("reply", "")
		if reply, diagnostic := run("Stop", stop, workspace, searchPath); reply != "{}" || diagnostic != "" {
			t.Fatalf("neutral stop reply = %q, diagnostic = %q", reply, diagnostic)
		}
		if fields := assertCanonical("Stop"); fields["stop_hook_active"] != false || fields["last_assistant_message"] != "fixture answer" {
			t.Fatalf("canonical stop fields = %v", fields)
		}
		// Grok fires Stop again at session end; the package hook runs once per turn end.
		if err := os.Remove(filepath.Join(project, "input.json")); err != nil {
			t.Fatal(err)
		}
		closing := common("stop")
		closing["reason"] = "shutdown"
		if reply, diagnostic := run("Stop", closing, workspace, searchPath); reply != "{}" || diagnostic != "" {
			t.Fatalf("session-end stop reply = %q, diagnostic = %q", reply, diagnostic)
		}
		if _, err := os.Stat(filepath.Join(project, "input.json")); !os.IsNotExist(err) {
			t.Fatalf("session-end Stop ran the package hook: %v", err)
		}
		for _, test := range []struct{ mode, output, want, reason string }{
			{"reply", `{"decision":"block","reason":"run the tests"}`, "block", "run the tests"},
			{"exit2", "", "block", "fixture exit two"},
			{"reply", `{"continue":false,"stopReason":"budget spent"}`, "stop", "budget spent"},
		} {
			writeReply(test.mode, test.output)
			reply, _ := run("Stop", stop, workspace, searchPath)
			var decision struct {
				Decision, Reason, StopReason string
				Continue                     *bool
			}
			if err := json.Unmarshal([]byte(reply), &decision); err != nil {
				t.Fatalf("stop %s reply = %q (%v)", test.mode, reply, err)
			}
			blocked := decision.Decision == "block" && strings.Contains(decision.Reason, test.reason)
			stopped := decision.Continue != nil && !*decision.Continue && strings.Contains(decision.StopReason, test.reason)
			if (test.want == "block") != blocked || (test.want == "stop") != stopped {
				t.Fatalf("stop %s reply = %q", test.mode, reply)
			}
		}
		// A failing gate lets the turn end: Grok fails open on Stop either way.
		for _, test := range []struct{ mode, output, diagnostic string }{
			{"reply", "{", "invalid hook response"},
			{"crash", "", "exited 7"},
			{"reply", `{"hookSpecificOutput":{"additionalContext":"more"}}`, "dropped unsupported hook output"},
		} {
			writeReply(test.mode, test.output)
			if reply, diagnostic := run("Stop", stop, workspace, searchPath); reply != "{}" || !strings.Contains(diagnostic, test.diagnostic) {
				t.Fatalf("stop %s reply = %q, diagnostic = %q", test.mode, reply, diagnostic)
			}
		}
		executables, err := filepath.Glob(filepath.Join(project, ".grok/hooks/*/fixture.sh"))
		if err != nil || len(executables) != 6 {
			t.Fatalf("generated executables = %q (%v)", executables, err)
		}
		for _, executable := range executables {
			if err := os.Remove(executable); err != nil {
				t.Fatal(err)
			}
		}
		reply, _ = run("UserPromptSubmit", prompt, workspace, searchPath)
		assertBlock(reply, "cannot run hook")
		for event, data := range map[string]map[string]any{"SessionEnd": end, "PostToolUse": after} {
			if reply, diagnostic := run(event, data, workspace, searchPath); reply != "{}" || !strings.Contains(diagnostic, "cannot run hook") {
				t.Fatalf("%s missing executable reply = %q, diagnostic = %q", event, reply, diagnostic)
			}
		}
	}
	if err := os.Remove(filepath.Join(project, ".grok/hooks/acr-hook.py")); err != nil {
		t.Fatal(err)
	}
	reply, _ = run("PreToolUse", toolInput, workspace, searchPath)
	assertDenial(reply, "translator failed")
	if reply, diagnostic := run("SessionStart", startInput, workspace, searchPath); reply != "{}" || !strings.Contains(diagnostic, "translator failed") {
		t.Fatalf("advisory startup failure reply = %q, diagnostic = %q", reply, diagnostic)
	}
}

func TestHookStandDownKeepsFreshnessUnderGrok(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows realization supports only Codex")
	}
	root, packageRoot, state, value := realizationFixture(t)
	initRepository(t, root)
	value.Artifacts.Rules = nil
	state.Project.Agents = []string{"claude-code", "cursor", "grok"}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	realizeGrokSubset(t, application, root, "--agent", "cursor")
	const cursorPath = ".cursor/hooks.json"
	if config := readProjectFile(t, root, cursorPath); freshnessHookCount(t, cursorPath, config) != 1 || bytes.Contains(config, []byte("GROK_HOOK_EVENT")) {
		t.Fatalf("Cursor must provide freshness before Claude is realized: %s", config)
	}
	for _, args := range [][]string{nil, {"--agent", "cursor"}} {
		realizeGrokSubset(t, application, root, args...)
		for _, test := range []struct {
			path      string
			standDown bool
		}{
			{".claude/settings.json", false},
			{cursorPath, true},
		} {
			config := readProjectFile(t, root, test.path)
			if freshnessHookCount(t, test.path, config) != 1 || bytes.Contains(config, []byte("GROK_HOOK_EVENT")) != test.standDown {
				t.Errorf("realize %v: %s freshness binding under Grok: want stand-down %t, got %s", args, test.path, test.standDown, config)
			}
		}
	}
}

// A subset preserves omitted bindings. Exercise the shell commands seen by
// each host, including imports left behind by the preceding realization.
func TestFreshnessSubsetTransitions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows realization supports only Codex")
	}
	probe := filepath.Join(t.TempDir(), "acr")
	writeFixture(t, probe, []byte("#!/bin/sh\n[ \"$1 $2\" = 'freshness run' ] && printf '%s %s\\n' \"$5\" \"$6\" >> \"$dispatch_log\"\n"), 0o755)
	for _, agents := range [][]string{{"claude-code", "cursor", "grok"}, {"claude-code", "cursor", "grok", "codex"}} {
		var subsets [][]string
		for mask := 1; mask < 1<<len(agents); mask++ {
			var subset []string
			for i, id := range agents {
				if mask&(1<<i) != 0 {
					subset = append(subset, id)
				}
			}
			subsets = append(subsets, subset)
		}
		// Each refused start leaves this same empty project for its agent list.
		for _, from := range append([][]string{nil}, subsets...) {
			name := "empty"
			if len(from) != 0 {
				name = strings.Join(from, "+")
			}
			t.Run(strings.Join(agents, "+")+"/"+name, func(t *testing.T) {
				start := t.TempDir()
				state := dependency.State{
					Project: dependency.Project{SchemaVersion: dependency.CurrentSchemaVersion, Agents: agents, Freshness: "install"},
					Lock:    dependency.Lockfile{SchemaVersion: dependency.CurrentSchemaVersion},
				}
				if err := dependency.WriteState(start, state); err != nil {
					t.Fatal(err)
				}
				if len(from) != 0 {
					before := hashProjectTree(t, start)
					if !realizeFreshnessSubset(t, start, agents, from, "") {
						if !reflect.DeepEqual(before, hashProjectTree(t, start)) {
							t.Fatal("refused starting selection changed the project")
						}
						return
					}
				}
				for _, to := range subsets {
					for _, policy := range []string{"install", "outdated"} {
						t.Run(strings.Join(to, "+")+"/"+policy, func(t *testing.T) {
							checkFreshnessTransition(t, start, probe, agents, from, to, policy)
						})
					}
				}
			})
		}
	}
}

func checkFreshnessTransition(t *testing.T, start, probe string, agents, previous, to []string, policy string) {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS(start)); err != nil {
		t.Fatal(err)
	}
	if policy != "install" {
		setFreshnessPolicy(t, root, policy)
	}

	// A retained Claude-only hook still runs in Cursor. Changing
	// either companion's policy also needs a joint realization.
	selectClaude, selectCursor := slices.Contains(to, "claude-code"), slices.Contains(to, "cursor")
	keptClaude, keptCursor := slices.Contains(previous, "claude-code"), slices.Contains(previous, "cursor")
	var companion string
	switch {
	case selectCursor && !selectClaude && keptClaude && (!keptCursor || policy != "install"):
		companion = "claude-code"
	case selectClaude && !selectCursor && keptCursor && policy != "install":
		companion = "cursor"
	}
	policies := map[string]string{}
	for _, id := range previous {
		policies[id] = "install"
	}
	if realizeFreshnessSubset(t, root, agents, to, companion) {
		for _, id := range to {
			policies[id] = policy
		}
		if selectClaude && keptCursor {
			policies["cursor"] = policy
		}
		if selectCursor && keptClaude {
			policies["claude-code"] = policy
		}
	}
	checkFreshnessDispatch(t, root, probe, agents, policies)
}

func realizeFreshnessSubset(t *testing.T, root string, agents, subset []string, companion string) bool {
	t.Helper()
	app := &Application{service: NewService(noPackageLoader{}), fallback: cli.UnavailableApplication{}}
	args := []string{"realize", "--project", root}
	for _, id := range subset {
		args = append(args, "--agent", id)
	}
	var refusal string
	if slices.Contains(subset, "grok") && len(subset) < len(agents) {
		refusal = "--agent grok also needs"
	} else if companion != "" {
		refusal = "add --agent " + companion
	}
	_, stderr, code := runCLI(t, app, args...)
	if code == cli.ExitSuccess {
		if refusal != "" {
			t.Errorf("realize %v succeeded, want refusal %q", subset, refusal)
		}
		return true
	}
	if refusal == "" || code != cli.ExitUsage || !strings.Contains(stderr, refusal) {
		t.Fatalf("realize %v exit %d: %s", subset, code, stderr)
	}
	return false
}

func checkFreshnessDispatch(t *testing.T, root, probe string, agents []string, policies map[string]string) {
	t.Helper()
	// The dispatch count includes every worker, even when Grok returns early.
	// Keep stdout open in the fixture worker so CombinedOutput waits for its exit.
	hooks, err := filepath.Glob(filepath.Join(root, ".*", "hooks", "*__freshness-session-start", "session-start.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, hook := range hooks {
		body, err := os.ReadFile(hook)
		if err != nil {
			t.Fatal(err)
		}
		const redirect = "for fd in range(3):"
		if !bytes.Contains(body, []byte(redirect)) {
			t.Fatalf("missing worker redirection in %s", hook)
		}
		writeFixture(t, hook, bytes.Replace(body, []byte(redirect), []byte("for fd in (0, 2):"), 1), 0755)
	}
	configs := map[string]string{
		"claude-code": ".claude/settings.json", "cursor": ".cursor/hooks.json",
		"grok": grok.HooksConfig, "codex": ".codex/config.toml",
	}
	for _, host := range []struct {
		id, env string
		loads   []string
	}{
		{"claude-code", "CLAUDECODE=1", []string{"claude-code"}},
		{"cursor", "CURSOR_VERSION=1", []string{"cursor", "claude-code"}},
		{"cursor", "CURSOR_VERSION=1", []string{"cursor"}},
		{"grok", "GROK_HOOK_EVENT=SessionStart", []string{"grok", "cursor", "claude-code"}},
		{"codex", "", []string{"codex"}},
	} {
		if !slices.Contains(agents, host.id) {
			continue
		}
		log := filepath.Join(root, host.id+".log")
		writeFixture(t, log, nil, 0o600)
		want := ""
		for _, owner := range host.loads {
			// Grok has no native freshness binding. Count calls from its imports.
			if policy := policies[owner]; owner != "grok" && policy != "" {
				want = "--policy " + policy + "\n"
			}
			path := configs[owner]
			data, err := os.ReadFile(filepath.Join(root, path))
			if os.IsNotExist(err) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, command := range freshnessCommands(t, path, data) {
				cmd := exec.Command("sh", "-c", command)
				cmd.Dir = root
				cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "ACR_BIN=" + probe, "dispatch_log=" + log, "ACR_STATE_HOME=" + filepath.Join(root, "state")}
				if host.env != "" {
					cmd.Env = append(cmd.Env, host.env)
				}
				input := `{"session_id":"fixture","source":"startup"}`
				if host.id == "grok" {
					cmd.Env = append(cmd.Env, "GROK_SESSION_ID=fixture")
					input = `{"session_id":"fixture","sessionId":"fixture","source":"startup"}`
				}
				cmd.Stdin = strings.NewReader(input)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s running %s: %v: %s", host.id, path, err, output)
				}
			}
		}
		got := string(readProjectFile(t, root, host.id+".log"))
		if got != want {
			t.Errorf("%s loading %v: freshness calls = %q, want %q", host.id, host.loads, got, want)
		}
	}
}

// Grok, Claude Code and Cursor each register every package hook natively.
// Grok also runs ACR's .claude/settings.json and .cursor/hooks.json entries,
// and Cursor runs the Claude ones, so those copies carry the stand-down for
// exactly the hosts that are selected beside them.
func TestGrokBesideClaudeCodeAndCursorHooks(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Grok native hook projection is scoped to Linux and macOS")
	}
	root, packageRoot, state, value := realizationFixture(t)
	initRepository(t, root)
	value.Artifacts.Rules = nil
	writeFixture(t, filepath.Join(packageRoot, "hooks/hook.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	value.Artifacts.Hooks = []manifest.HookArtifact{
		{ID: "start", Event: manifest.HookSessionStart, Path: "hooks/hook.sh"},
		{ID: "end", Event: manifest.HookSessionEnd, Path: "hooks/hook.sh"},
		{ID: "guard", Event: manifest.HookPreToolUse, Path: "hooks/hook.sh", Tool: manifest.HookToolShell},
		{ID: "seats", Event: manifest.HookStop, Path: "hooks/hook.sh"},
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	application := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
	realizeAgents := func(agents ...string) {
		t.Helper()
		current, err := dependency.LoadState(root)
		if err != nil {
			t.Fatal(err)
		}
		current.Project.Agents, current.Project.Freshness = agents, "none"
		if err := dependency.WriteState(root, current); err != nil {
			t.Fatal(err)
		}
		if stdout, stderr, status := runCLI(t, application, "realize", "--project", root); status != cli.ExitSuccess {
			t.Fatalf("realize %v exit = %d, stdout = %q, stderr = %q", agents, status, stdout, stderr)
		}
	}
	commands := func(path string) []string {
		t.Helper()
		var document struct {
			Hooks map[string][]json.RawMessage
		}
		if err := json.Unmarshal(readProjectFile(t, root, path), &document); err != nil {
			t.Fatal(err)
		}
		var result []string
		for _, entries := range document.Hooks {
			for _, raw := range entries {
				var entry struct {
					Command string
					Hooks   []struct{ Command string }
				}
				if err := json.Unmarshal(raw, &entry); err != nil {
					t.Fatal(err)
				}
				if entry.Command != "" {
					result = append(result, entry.Command)
				}
				for _, hook := range entry.Hooks {
					result = append(result, hook.Command)
				}
			}
		}
		if len(result) != 4 {
			t.Fatalf("%s commands = %q, want one per package hook", path, result)
		}
		return result
	}
	standsDown := func(path, variable string, want bool) {
		t.Helper()
		for _, command := range commands(path) {
			if strings.Contains(command, variable) != want {
				t.Fatalf("%s command stands down on %s = %t, want %t: %s", path, variable, !want, want, command)
			}
		}
	}

	realizeAgents("claude-code", "cursor", "grok")
	standsDown(".claude/settings.json", "GROK_HOOK_EVENT", true)
	standsDown(".claude/settings.json", "CURSOR_VERSION", true)
	standsDown(".cursor/hooks.json", "GROK_HOOK_EVENT", true)
	standsDown(grok.HooksConfig, "GROK_HOOK_EVENT", false)
	if grokEvents := string(readProjectFile(t, root, grok.HooksConfig)); !strings.Contains(grokEvents, `"Stop"`) {
		t.Fatalf("Grok binding lacks Stop: %s", grokEvents)
	}

	realizeAgents("claude-code", "cursor")
	standsDown(".claude/settings.json", "GROK_HOOK_EVENT", false)
	standsDown(".claude/settings.json", "CURSOR_VERSION", true)
	standsDown(".cursor/hooks.json", "GROK_HOOK_EVENT", false)
	if _, err := os.Stat(filepath.Join(root, grok.HooksConfig)); !os.IsNotExist(err) {
		t.Fatalf("removing grok kept its binding: %v", err)
	}
}
