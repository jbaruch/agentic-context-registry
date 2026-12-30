//go:build darwin || linux

package eval

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestUnclassifiedEvalFailureStopsSpending(t *testing.T) {
	for _, agent := range []string{"codex", "grok"} {
		report := runReport{Agent: agent, Repeats: 3}
		dir := t.TempDir()
		calls := 0
		err := report.evaluate(t.Context(), dir, dir, []scenario{{ID: "example"}}, func(context.Context, invocation) (invocationResult, error) {
			calls++
			return invocationResult{}, nil // The solver produced no answer or files to grade.
		})
		if calls != 1 || err == nil || !strings.Contains(err.Error(), "no answer to grade") {
			t.Errorf("%s: calls=%d, err=%v", agent, calls, err)
		}
	}
}

func TestNativeFailureStopsSpending(t *testing.T) {
	const spend = "Your API project has reached its spend limit."
	const team = "You’ve hit your team’s API rate limit. Ask a team admin to purchase more credits for higher limits, or try again later."
	const contextLimit = "Codex ran out of room in the model's context window. Start a new thread or clear earlier history before retrying."
	for _, tc := range []struct {
		name, agent, event, stderr, wantText string
		calls                                int
	}{
		{"spend limit", "codex", `{"type":"turn.failed","error":{"message":"` + spend + `"}}`, "", "account", 1},
		{"team rate limit", "grok", `{"type":"result","subtype":"error_during_execution","errors":["` + team + `"],"is_error":true}`, "", "account", 1},
		{"authentication", "grok", `{"type":"result","subtype":"error_during_execution","errors":["authentication failed"],"is_error":true}`, "", "account", 1},
		{"stderr rate limit", "grok", "", "429 Too Many Requests", "account", 1},
		{"max turns", "grok", `{"type":"result","subtype":"error_max_turns","errors":["max turns reached"],"is_error":true}`, "", "turn", 3},
		{"context limit", "codex", `{"type":"turn.failed","error":{"message":"` + contextLimit + `"}}`, "", "context window", 3},
		{"unknown turn", "codex", `{"type":"error","message":"unexpected route; Authorization: Bearer privatevalue"}`, "", "unexpected route", 1},
		{"unknown result", "grok", `{"type":"result","subtype":"error_during_execution","result":"unsupported region XAI_API_KEY=privatevalue","is_error":true}`, "", "unsupported region", 1},
		{"unknown stderr", "codex", "", "invalid deployment sk-privatevalue API_TOKEN=Bearer privatevalue Authorization: Basic privatevalue", "invalid deployment", 1},
		{"unknown event", "codex", `{"type":"engine.failed","message":"unsupported backend","token":"privatevalue"}`, "", "unsupported backend", 1},
		{"unknown event", "grok", `{"type":"engine.failed","message":"unsupported backend","token":"privatevalue"}`, "", "unsupported backend", 1},
		{"corrupt stream", "grok", "unknown deployment xai-privatevalue", "", "unknown deployment", 1},
	} {
		t.Run(tc.agent+"/"+tc.name, func(t *testing.T) {
			source := checkout(t, "a")
			commitFixture(t, source)
			dir := t.TempDir()
			name, prepare, _ := native(tc.agent)
			version := "grok 1.0.122"
			if name == "codex" {
				version = "codex-cli 0.180.0"
			}
			write(t, dir, name, `#!/bin/bash
set -euo pipefail
if [[ "$1" == --version ]]; then echo "`+version+`"; exit 0; fi
/bin/cat >/dev/null
/bin/cat "${0%/*}/stderr" >&2
/bin/cat "${0%/*}/event"
exit 1
`)
			write(t, dir, "stderr", tc.stderr)
			write(t, dir, "event", tc.event)
			calls := 0
			count := func(ctx context.Context, exe, template string, rev revision, report *runReport) (runner, []cli.Notice, error) {
				run, notices, err := prepare(ctx, exe, template, rev, report)
				return func(ctx context.Context, in invocation) (invocationResult, error) { calls++; return run(ctx, in) }, notices, err
			}
			result, err := runInstalled(t.Context(), cli.Invocation{EvalRun: true, EvalRunner: name, EvalRepeats: 3}, source, "fixture", filepath.Join(dir, name), count)
			if err == nil || calls != tc.calls || !strings.Contains(result.Message, tc.wantText) || strings.Contains(result.Message+err.Error(), "privatevalue") {
				t.Fatalf("calls=%d, error=%v, report=%s", calls, err, result.Message)
			}
		})
	}
}
