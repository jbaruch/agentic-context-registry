//go:build darwin || linux

package eval

import (
	"context"
	json "encoding/json/v2"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestUnclassifiedEvalFailureStopsSpending(t *testing.T) {
	report := runReport{Agent: "codex", Repeats: 3}
	dir := t.TempDir()
	calls := 0
	err := report.evaluate(t.Context(), dir, dir, []scenario{{ID: "example"}}, func(context.Context, invocation) (invocationResult, error) {
		calls++
		return invocationResult{}, nil // The solver produced no answer or files to grade.
	})
	if calls != 1 || err == nil || !strings.Contains(err.Error(), "no answer to grade") {
		t.Errorf("calls=%d, err=%v", calls, err)
	}
}

type nativeFailureCase struct {
	name, agent, event, stderr, wantText string
	calls                                int
}

func TestNativeFailureStopsSpending(t *testing.T) {
	const unsupported = "The 'x' model is not supported when using Codex with a ChatGPT account."
	const modelAdvice = "model is not supported by this account; choose another --model"
	const spend = "Your API project has reached its spend limit."
	const team = "You’ve hit your team’s API rate limit. Ask a team admin to purchase more credits for higher limits, or try again later."
	const contextLimit = "Codex ran out of room in the model's context window. Start a new thread or clear earlier history before retrying."
	testNativeFailures(t, []nativeFailureCase{
		{"stale answer", "copilot", `{"type":"assistant.message","data":{"content":"obsolete"}}
{"type":"model.call_failure","data":{"errorMessage":"rate limit exceeded"}}
{"type":"assistant.turn_retry"}
{"type":"assistant.message","data":{"phase":"commentary","content":"working"}}
{"type":"result","exitCode":0}`, "", "account", 1},
		{"terminal diagnosis", "grok", `{"type":"retry","subtype":"starting"}
{"type":"result","subtype":"error","is_error":true,"errors":["backend unavailable"]}`, "", "backend unavailable", 1},
		{"unfinished retry", "grok", `{"type":"retry","subtype":"starting","message":"rate limit exceeded"}`, "", "account", 1},
		{"rejected rate limit", "claude-code", `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected"}}`, "", "account", 1},
		{"account failure before turn limit", "claude-code", `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected"}}` + "\n" + `{"type":"result","subtype":"error_max_turns","is_error":true}`, "", "account", 1},
		{"account result", "claude-code", `{"type":"result","subtype":"error_max_turns","errors":["rate_limit"]}`, "", "account", 1},
		{"unknown result", "claude-code", `{"type":"result","subtype":"error_during_execution","result":"unmapped route token=privatevalue"}`, "", "unmapped route", 1},
		{"account event", "cursor", `{"type":"error","message":"rate limit exceeded"}`, "", "account", 1},
		{"multiline diagnostic", "cursor", "", "unmapped route password=\"first\nprivatevalue\"", "unmapped route", 1},
		{"unknown stderr", "cursor", "", "unmapped route cookie=privatevalue", "unmapped route", 1},
		{"account result", "antigravity", `{"event":"result","result":{"status":"WAITING","error":"insufficient_quota"}}`, "", "account", 1},
		{"unknown result", "antigravity", `{"event":"result","result":{"status":"ERROR","error":"unmapped route password=privatevalue"}}`, "", "unmapped route", 1},
		{"account status", "copilot", `{"type":"session.error","data":{"statusCode":429}}`, "", "account", 1},
		{"unknown session", "copilot", `{"type":"session.error","data":{"errorType":"routing","message":"unmapped route ghp_privatevalue"}}`, "", "unmapped route", 1},
		{"spend limit", "codex", `{"type":"turn.failed","error":{"message":"` + spend + `"}}`, "", "account", 1},
		{"unsupported model", "codex", `{"type":"turn.failed","error":{"message":"` + unsupported + `"}}`, "", modelAdvice, 1},
		{"unsupported model stderr", "codex", "", unsupported, modelAdvice, 1},
		{"team rate limit", "grok", `{"type":"result","subtype":"error_during_execution","errors":["` + team + `"],"is_error":true}`, "", "account", 1},
		{"context limit", "codex", `{"type":"turn.failed","error":{"message":"` + contextLimit + `"}}`, "", "context window", 3},
		{"unknown turn", "codex", `{"type":"error","message":"unexpected route; Authorization: token privatevalue"}`, "", "unexpected route", 1},
		{"unknown result", "grok", `{"type":"result","subtype":"error_during_execution","result":"unsupported region XAI_API_KEY=privatevalue","is_error":true}`, "", "unsupported region", 1},
		{"unknown stderr", "codex", "", "invalid deployment sk-privatevalue API_TOKEN=Bearer privatevalue Authorization: Basic privatevalue", "invalid deployment", 1},
		{"unknown event", "codex", `{"type":"engine.failed","message":"unsupported backend","token":"privatevalue"}`, "", "unsupported backend", 1},
		{"unknown event", "grok", `{"type":"engine.failed","message":"unsupported backend","token":"privatevalue"}`, "", "unsupported backend", 1},
		{"escaped credential", "grok", `{"type":"error","message":"unsupported backend {\"access_token\":\"FakeScheme privatevalue\"}"}`, "", "unsupported backend", 1},
		{"corrupt stream", "grok", "unknown deployment xai-privatevalue", "", "unknown deployment", 1},
	})
}

func TestNativeDiagnosticPrivacy(t *testing.T) {
	const nested = `{"type":"error","message":"backend {\u0022access_token\u0022:\u0022privatevalue\u0022}"}`
	testNativeFailures(t, []nativeFailureCase{
		{"folded", "codex", "", "backend Authorization: Bearer\r\n  privatevalue", "withheld", 1},
		{"block", "codex", "", "backend PaSsWoRd: |\n  privatevalue", "withheld", 1},
		{"nested", "codex", "", nested, "withheld", 1},
		{"hook", "codex", "", "", "hook failed", 1},
		{"ordinary", "codex", "", "backend route unavailable", "backend route unavailable", 1},
		{"raw error", "cursor", nested, "", "withheld", 1},
		{"raw error", "grok", nested, "", "withheld", 1},
	})
}

func TestSplitDiagnostic(t *testing.T) {
	var stderr evalStderr
	stderr.Write([]byte("backend autho"))
	stderr.Write([]byte("rization: Bearer\n fake"))
	stderr.Write([]byte("value\nmore"))
	got := agentexec.CleanDiagnostic(stderr.message())
	if !strings.HasPrefix(got, "backend ") || strings.Count(got, "withheld") != 1 || strings.Contains(got, "fakevalue") || strings.Contains(got, "more") {
		t.Fatal(got)
	}
}

func TestGrokStopSpending(t *testing.T) {
	testNativeFailures(t, []nativeFailureCase{
		{"authentication", "grok", `{"type":"result","subtype":"error_during_execution","errors":["authentication failed"],"is_error":true}`, "", "account", 1},
		{"stderr rate limit", "grok", "", "429 Too Many Requests", "account", 1},
		{"max turns", "grok", `{"type":"result","subtype":"error_max_turns","errors":["max turns reached"],"is_error":true}`, "", "turn", 3},
	})
}

func testNativeFailures(t *testing.T, cases []nativeFailureCase) {
	t.Helper()
	source := checkout(t, "a")
	commitFixture(t, source)
	for _, tc := range cases {
		t.Run(tc.agent+"/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			name, prepare, _ := native(tc.agent)
			version := map[string]string{"codex": "codex-cli 0.180.0", "grok": "grok 1.0.122", "claude-code": "2.1.352 (Claude Code)", "cursor": "2026.12.23-045d656", "antigravity": "1.6.6", "copilot": "GitHub Copilot CLI 1.0.129."}[tc.agent]
			write(t, dir, name, `#!/bin/bash
set -euo pipefail
if [[ "$1" == --version ]]; then echo "`+version+`"; exit 0; fi
if [[ "$1" == sandbox ]]; then exec /bin/cat SKILL.md; fi
/bin/cat >/dev/null
if [[ -x "${0%/*}/hook" ]]; then exec "${0%/*}/hook"; fi
/bin/cat "${0%/*}/stderr" >&2
/bin/cat "${0%/*}/event"
exit 1
`)
			if tc.name == "hook" {
				write(t, dir, "hook", `#!/bin/bash
set -euo pipefail
printf 'hook failed: Autho' >&2
printf 'rization: Bearer\n privatevalue\n' >&2
exit 2
`)
			}
			write(t, dir, "stderr", tc.stderr)
			write(t, dir, "event", tc.event)
			calls := 0
			count := func(ctx context.Context, exe, template string, rev revision, report *runReport) (runner, []cli.Notice, error) {
				run, notices, err := prepare(ctx, exe, template, rev, report)
				return func(ctx context.Context, in invocation) (invocationResult, error) { calls++; return run(ctx, in) }, notices, err
			}
			result, err := runInstalled(t.Context(), cli.Invocation{EvalRun: true, EvalRunner: tc.agent, EvalRepeats: 3}, source, "fixture", filepath.Join(dir, name), count)
			body, marshalErr := json.Marshal(result.Value)
			if marshalErr != nil {
				t.Fatal(marshalErr)
			}
			if err == nil || calls != tc.calls || !strings.Contains(result.Message, tc.wantText) || !strings.Contains(string(body), tc.wantText) ||
				tc.calls == 1 && !strings.Contains(err.Error(), tc.wantText) || strings.Contains(result.Message+err.Error()+string(body), "privatevalue") {
				t.Fatalf("calls=%d, error=%v, report=%s", calls, err, result.Message)
			}
		})
	}
}
