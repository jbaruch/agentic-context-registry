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
  crash) exit 7 ;;
  timeout) exec /bin/sleep 30 ;;
  reply) exec /bin/cat "$CLAUDE_PROJECT_DIR/reply" ;;
  *) exit 9 ;;
esac
`
	writeFixture(t, filepath.Join(packageRoot, "hooks", "fixture.sh"), []byte(fixture), 0o755)
	args := []string{"# ' literal $", ""}
	value.Artifacts.Hooks = []manifest.HookArtifact{
		{ID: "start", Event: manifest.HookSessionStart, Path: "hooks/fixture.sh", Args: args},
		{ID: "gate", Event: manifest.HookPreToolUse, Path: "hooks/fixture.sh", Args: args},
		{ID: "unverified", Event: manifest.HookPostToolUse, Path: "hooks/fixture.sh"},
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
		if notices := grokNotices(t, stdout); len(notices) != 1 || notices[0].Code != "adapter_hook_skipped" || !strings.Contains(notices[0].Message, "post-tool-use") {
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
	for _, event := range []string{"SessionStart", "PreToolUse"} {
		groups := document.Hooks[event]
		if len(groups) != 1 || len(groups[0].Hooks) != 1 {
			t.Fatalf("%s has unexpected handlers: %#v", event, groups)
		}
		hook := groups[0].Hooks[0]
		if hook.Type != "command" || hook.Timeout != 5 || hook.FailClosed != (event == "PreToolUse") {
			t.Fatalf("%s handler = %#v", event, hook)
		}
	}
	if len(document.Hooks) != 2 {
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
	if err := os.Remove(filepath.Join(project, ".grok/hooks/acr-hook.py")); err != nil {
		t.Fatal(err)
	}
	reply, _ = run("PreToolUse", toolInput, workspace, searchPath)
	assertDenial(reply, "translator failed")
	if reply, diagnostic := run("SessionStart", startInput, workspace, searchPath); reply != "{}" || !strings.Contains(diagnostic, "translator failed") {
		t.Fatalf("advisory startup failure reply = %q, diagnostic = %q", reply, diagnostic)
	}
}

func TestGrokRefusesRetainedHookBindings(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Grok native hook projection is scoped to Linux and macOS")
	}
	for _, test := range []struct{ first, second, target string }{
		{"claude-code", "grok", ".claude/settings.json"},
		{"cursor", "grok", ".cursor/hooks.json"},
		{"grok", "claude-code", grok.HooksConfig},
		{"grok", "cursor", grok.HooksConfig},
	} {
		t.Run(test.first+" to "+test.second, func(t *testing.T) {
			root, packageRoot, state, value := realizationFixture(t)
			initRepository(t, root)
			value.Artifacts.Rules = nil
			value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "gate", Event: manifest.HookPreToolUse, Path: "hooks/gate.sh"}}
			writeFixture(t, filepath.Join(packageRoot, "hooks/gate.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
			state.Project.Agents, state.Project.Freshness = []string{test.first}, "none"
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			withHook := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			if stdout, stderr, status := runCLI(t, withHook, "realize", "--project", root); status != cli.ExitSuccess {
				t.Fatalf("initial realization exit = %d, stdout = %q, stderr = %q", status, stdout, stderr)
			}
			current, err := dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			current.Project.Agents = []string{test.second}
			if err := dependency.WriteState(root, current); err != nil {
				t.Fatal(err)
			}
			value.Artifacts.Hooks = nil
			withoutHook := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value}), fallback: cli.UnavailableApplication{}}
			before := hashProjectTree(t, root)
			// Leave the previous binding scoped out.
			args := []string{"realize", "--project", root, "--agent", test.second}
			if test.second == "grok" {
				// Selecting only Grok refuses the omitted imported host even
				// before the package-sensitive retained hook check.
				if stdout, stderr, status := runCLI(t, withoutHook, args...); status != cli.ExitUsage || !strings.Contains(stderr, "--agent grok also needs "+test.first) {
					t.Fatalf("retained import selection exit = %d, stdout = %q, stderr = %q", status, stdout, stderr)
				}
			} else if stdout, stderr, status := runCLI(t, withoutHook, args...); status != cli.ExitConflict || !strings.Contains(stderr, test.target) {
				t.Fatalf("retained native hook selection exit = %d, stdout = %q, stderr = %q", status, stdout, stderr)
			}
			if after := hashProjectTree(t, root); !reflect.DeepEqual(after, before) {
				t.Fatalf("refused selection changed the project")
			}
			if stdout, stderr, status := runCLI(t, withoutHook, "realize", "--project", root); status != cli.ExitSuccess {
				t.Fatalf("full realization exit = %d, stdout = %q, stderr = %q", status, stdout, stderr)
			}
			if _, err := os.Stat(filepath.Join(root, test.target)); !os.IsNotExist(err) {
				t.Fatalf("full realization did not retire %s: %v", test.target, err)
			}
		})
	}
}
