//go:build !windows

package skillquality

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

const claudeInit = `{"type":"system","subtype":"init","model":"fixture-model","tools":["StructuredOutput"],"mcp_servers":[]}`

func fakeClaude(t *testing.T, body string) (claudeRunner, string) {
	t.Helper()
	path := claudeScript(t, body)
	return claudeRunner{executable: path}, path
}

func claudeScript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(path, []byte("#!/bin/bash\nset -euo pipefail\n"+body), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestClaudeNativeReview(t *testing.T) {
	result, err := json.Marshal(map[string]any{
		"type": "result", "subtype": "success", "is_error": false, "result": "metadata only", "structured_output": json.RawMessage(goodAnswer),
	})
	if err != nil {
		t.Fatal(err)
	}
	r, path := fakeClaude(t, `
shopt -s nullglob dotglob
files=(*)
[[ $MAX_STRUCTURED_OUTPUT_RETRIES == 1 ]]
[[ ${#files[@]} -eq 0 ]]
printf '%s' "$PWD" > "$0.cwd"
printf '%s\0' "$@" > "$0.args"
/bin/cat > "$0.stdin"
printf '%s\n' '`+claudeInit+`' '{"type":"system","subtype":"api_retry","attempt":1,"error_status":429}' '{"type":"assistant","message":{"model":"native-scorer","content":[{"type":"tool_use","id":"out1","name":"StructuredOutput"}]}}' '{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"out1"}]}}'
/bin/cat "$0.result"
`)
	writeFile(t, path+".result", string(result))
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "demo", "SKILL.md"), reviewSkill)
	r.input = &cli.Invocation{ProjectDirectory: project, SkillPath: "demo"}
	response, model, err := r.run(t.Context(), []byte(reviewSkill), &runnerUsage{})
	if err != nil || !json.Valid(response) || model != "native-scorer" {
		t.Fatalf("native review failed: model=%q err=%v", model, err)
	}
	if _, _, err := parseReview(response, normalizedLines([]byte(reviewSkill)), false); err != nil {
		t.Fatal(err)
	}
	read := func(suffix string) []byte {
		t.Helper()
		data, err := os.ReadFile(path + suffix)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	args := strings.Split(strings.TrimSuffix(string(read(".args")), "\x00"), "\x00")
	want := []string{"-p", "--restricted", "--safe-mode", "--settings", `{"disableAllHooks":true}`, "--include-hook-events", "--tools", "", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "", "--no-session-persistence", "--output-format", "stream-json", "--verbose", "--json-schema", string(reviewSchema)}
	if !slices.Equal(args, want) {
		t.Fatalf("args = %q", args)
	}
	if stdin := read(".stdin"); !bytes.HasSuffix(stdin, []byte(reviewSkill)) {
		t.Fatal("stdin missing schema or skill prompt")
	}
	if _, err := os.Stat(string(read(".cwd"))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temporary working directory cleanup: %v", err)
	}
}

func TestClaudeStderrOnlyFailure(t *testing.T) {
	for _, tc := range []struct{ message, want string }{
		{strings.Repeat("warning: private-output\n", 540) + "Unknown model: private-output", "unknown model"},
		{"authentication successful", "exited unsuccessfully"},
		{"authentication failed", "sign in"},
		{"private-output", "exited unsuccessfully"},
	} {
		r := claudeRunner{executable: claudeScript(t, "echo '"+tc.message+"' >&2\nexit 1")}
		_, _, err := r.run(t.Context(), nil, &runnerUsage{})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.want) ||
			strings.Contains(err.Error(), "private-output") || strings.Contains(err.Error(), "login") {
			t.Errorf("stderr-only failure: %v", err)
		}
	}
}

func TestClaudeNativeFailures(t *testing.T) {
	const success = `{"type":"result","subtype":"success","is_error":false,"structured_output":{}}`
	for _, tc := range []struct {
		name, stream string
		exit         string
		canceled     bool
	}{
		{"tool attempt", claudeInit + "\n" + `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Write"}]}}` + "\n" + success, "0", false},
		{"foreign tool result", claudeInit + "\n" + `{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"foreign"}]}}` + "\n" + success, "0", false},
		{"missing structured output", claudeInit + "\n" + strings.Replace(success, `"structured_output":{}`, `"result":"{}"`, 1), "0", false},
		{"missing login", `{"type":"result","subtype":"error_during_execution","is_error":true}`, "1", false},
		{"unknown model", claudeInit + "\n" + `{"type":"result","subtype":"error","is_error":true,"result":"private-output"}`, "1", false},
		{"missing init", success, "0", false},
		{"missing inventory", strings.Replace(claudeInit, `"tools":["StructuredOutput"]`, `"other":[]`, 1) + "\n" + success, "0", false},
		{"null MCP", strings.Replace(claudeInit, `"mcp_servers":[]`, `"mcp_servers":null`, 1) + "\n" + success, "0", false},
		{"tool enabled", strings.Replace(claudeInit, `"tools":["StructuredOutput"]`, `"tools":["Read"]`, 1) + "\n" + success, "0", false},
		{"MCP enabled", strings.Replace(claudeInit, `"mcp_servers":[]`, `"mcp_servers":[{}]`, 1) + "\n" + success, "0", false},
		{"invalid model", strings.Replace(claudeInit, "fixture-model", "bad model", 1) + "\n" + success, "0", false},
		{"duplicate init", claudeInit + "\n" + claudeInit + "\n" + success, "0", false},
		{"missing result", claudeInit, "0", false},
		{"error result", claudeInit + "\n" + strings.Replace(success, "false", "true", 1), "0", false},
		{"missing success flag", claudeInit + "\n" + strings.Replace(success, `"is_error":false,`, "", 1), "0", false},
		{"malformed stream", claudeInit + "\nprivate-output", "0", false},
		{"trailing result", claudeInit + "\n" + success + "\n" + success, "0", false},
		{"oversized event", strings.Repeat(" ", 2<<20) + claudeInit + "\n" + success, "0", false},
		{"nonzero exit", claudeInit + "\n" + success, "3", false},
		{"canceled before start", claudeInit + "\n" + success, "0", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, path := fakeClaude(t, "/bin/cat > /dev/null\necho private-output >&2\n/bin/cat \"$0.events\"\nexit "+tc.exit)
			writeFile(t, path+".events", tc.stream)
			ctx := t.Context()
			if tc.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			response, model, err := r.run(ctx, []byte("fixture"), &runnerUsage{})
			if tc.canceled && !errors.Is(err, context.Canceled) {
				t.Fatalf("run with canceled context: got %v, want context.Canceled", err)
			}
			if err == nil || response != nil || model != "" || strings.Contains(err.Error(), "private-output") {
				t.Fatalf("unexpected failure response: model=%q err=%v", model, err)
			}
		})
	}
}

func TestInvalidReviewDiagnostics(t *testing.T) {
	for _, tc := range []struct{ name, response, rule string }{
		{"not JSON", "private-output", "not JSON"},
		{"truncated", `{"description":"private-output`, "truncated"},
		{"too large", strings.Repeat(" ", maxResponseBytes) + "{}", "too large"},
		{"oversized event", strings.Repeat(" ", reviewStreamLimit), "event stream too large"},
		{"wrong root", "[]", "invalid field review: expected object"},
		{"missing", strings.Replace(goodAnswer, `"related":"no",`, "", 1), "missing field review.description.related"},
		{"extra", withClauses(`[{"line":2,"quote":"private-output"}]`), "extra field review.ambiguities.0.clauses.0.<redacted>"},
		{"private extra name", withClauses(`[{"line":2,"private-output":1}]`), "extra field review.ambiguities.0.clauses.0.<redacted>"},
		{"private duplicate name", withClauses(`[{"line":2,"private-output":1,"private-output":2}]`), "duplicate field <redacted>"},
		{"misplaced known name", withClauses(`[{"line":2,"reason":"private-output"}]`), "extra field review.ambiguities.0.clauses.0.reason"},
		{"unsafe extra name", withClauses(`[{"line":2,"private-output\ntext":"private-output"}]`), "extra field review.ambiguities.0.clauses.0.<redacted>"},
		{"wrong type", strings.Replace(goodAnswer, `"line":1`, `"line":"private-output"`, 1), "invalid field review.structure.line: expected null or integer (wrong type)"},
		{"line below one", strings.Replace(goodAnswer, `"line":1`, `"line":0`, 1), "invalid field structure.line: expected a nonblank source line"},
		{"step line below one", strings.Replace(goodAnswer, `"when":{"answer":"yes","line":1`, `"when":{"answer":"yes","line":0`, 1), "invalid field review.workflow.0.when.line: must be at least 1"},
		{"line out of range", strings.Replace(goodAnswer, `"line":1`, `"line":99999999999999999999`, 1), "invalid field structure.line: expected a nonblank source line"},
		{"invalid enum", strings.Replace(goodAnswer, `"related":"no"`, `"related":"private-output"`, 1), "invalid field review.description.related: not an allowed value"},
		{"blank enum", strings.Replace(goodAnswer, `"related":"no"`, `"related":""`, 1), "invalid field review.description.related: blank"},
		{"overlong reason", strings.Replace(goodAnswer, `"reason":"The title identifies the job."`, `"reason":"`+strings.Repeat("private-output", 40)+`"`, 1), "invalid field review.workflow.0.when.reason: too long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := t.TempDir()
			writeFile(t, filepath.Join(project, "my skill", "SKILL.md"), reviewSkill)
			path := filepath.Join(t.TempDir(), "codex")
			if err := os.WriteFile(path, []byte("#!/bin/bash\nset -euo pipefail\n/bin/cat >/dev/null\n/bin/cat \"$0.events\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			answer, err := json.Marshal(tc.response)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, path+".events", "{\"type\":\"thread.started\"}\n{\"type\":\"turn.started\"}\n"+
				`{"type":"item.completed","item":{"type":"agent_message","text":`+string(answer)+`}}`+"\n"+`{"type":"turn.completed"}`)
			exit, stdout, stderr := runReviewFixture(t, filepath.Dir(path), project, "", "my skill", "--runner", "codex", "--model", "fixture")
			failure := decodeQuality(t, stderr).Error
			retry := "acr review --json --runner codex --model fixture --project '" + project + "' -- 'my skill'"
			if exit != 1 || stdout != "" || failure == nil || failure.Code != "review_response_invalid" ||
				!strings.Contains(failure.Message, tc.rule) || !strings.HasSuffix(failure.Message, retry) ||
				strings.Contains(stderr, "private-output") {
				t.Fatalf("exit %d, want %q and retry %q, got %s", exit, tc.rule, retry, stderr)
			}
		})
	}
}

func TestClaudeRefusesProjectLocalTempBeforeLaunch(t *testing.T) {
	project, external := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(project, "demo", "SKILL.md"), reviewSkill)
	writeFile(t, filepath.Join(external, "demo", "SKILL.md"), reviewSkill)
	writeFile(t, filepath.Join(project, "tmp", "keep"), "")
	alias := filepath.Join(external, "temp-alias")
	if err := os.Symlink(filepath.Join(project, "tmp"), alias); err != nil {
		t.Fatal(err)
	}
	checkout := t.TempDir()
	gitDir := filepath.Join(t.TempDir(), ".git", "worktrees", "demo")
	writeFile(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/demo\n")
	writeFile(t, filepath.Join(checkout, ".git"), "gitdir: "+gitDir+"\n")
	writeFile(t, filepath.Join(checkout, "scratch", "keep"), "")
	_, executable := fakeClaude(t, "touch_marker=$0.started\nprintf started > \"$touch_marker\"")
	for _, tc := range []struct {
		temp string
		args []string
	}{
		{project, nil},
		{alias, []string{"demo"}},
		{filepath.Join(external, "demo"), []string{filepath.Join(external, "demo")}},
		{filepath.Join(checkout, "scratch"), nil},
	} {
		exit, _, stderr := runFixtureCLI(t, filepath.Dir(executable), "", []string{"TMPDIR=" + tc.temp}, append([]string{"review", "--project", project, "--runner", "claude", "--json"}, tc.args...)...)
		if exit != 1 || !strings.Contains(stderr, "review_runner_unavailable") || !strings.Contains(stderr, "set TMPDIR") {
			t.Fatalf("missing actionable temp refusal: %s", stderr)
		}
		if _, err := os.Stat(executable + ".started"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Claude launched or marker inaccessible: %v", err)
		}
	}
}

func TestClaudeReviewInterruption(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(path, []byte("#!/bin/bash\nset -euo pipefail\n"+interruptReview+blockReview(t, path)), 0700); err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	writeFile(t, filepath.Join(project, "SKILL.md"), reviewSkill)
	exit, _, stderr := runReviewFixture(t, filepath.Dir(path), project, "interrupt", "SKILL.md", "--runner", "claude")
	if exit != 1 || !strings.Contains(stderr, "context canceled") {
		t.Fatalf("interruption: %d %s", exit, stderr)
	}
}

func TestClaudeReviewUsage(t *testing.T) {
	for _, tc := range []struct {
		name, answer, subtype string
		exit                  int
	}{
		{"score", goodAnswer, "success", 0},
		{"invalid answer", "{}", "success", 1},
		{"native validation failure", "null", "error_max_structured_output_retries", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := t.TempDir()
			writeFile(t, filepath.Join(project, "SKILL.md"), reviewSkill)
			_, path := fakeClaude(t, "/bin/cat >/dev/null\n/bin/cat \"$0.events\"")
			event, err := json.Marshal(map[string]any{
				"type": "result", "subtype": tc.subtype, "is_error": tc.subtype != "success", "structured_output": json.RawMessage(tc.answer),
				"usage": map[string]int{"input_tokens": 17, "cache_read_input_tokens": 0, "output_tokens": 9}, "total_cost_usd": 0.012,
			})
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, path+".events", claudeInit+"\n"+string(event))
			exit, stdout, stderr := runReviewFixture(t, filepath.Dir(path), project, "", "SKILL.md", "--runner", "claude")
			var envelope struct {
				Result struct {
					Usage        map[string]int
					TotalCostUSD float64 `json:"total_cost_usd"`
					Total        json.RawMessage
				}
			}
			if exit != tc.exit || json.Unmarshal([]byte(stdout+stderr), &envelope) != nil {
				t.Fatalf("exit %d: %s %s", exit, stdout, stderr)
			}
			r := envelope.Result
			if !maps.Equal(r.Usage, map[string]int{"input_tokens": 17, "cache_read_input_tokens": 0, "output_tokens": 9}) || r.TotalCostUSD != 0.012 {
				t.Fatalf("lost native accounting: %+v", r)
			}
			if tc.exit == 1 && (stdout != "" || !strings.Contains(stderr, "review_response_invalid") || r.Total != nil) {
				t.Fatalf("unusable answer: %s %s", stdout, stderr)
			}
		})
	}
}
