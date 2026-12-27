//go:build darwin || linux

package eval

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestClaudeInvocation(t *testing.T) {
	const init = `{"type":"system","subtype":"init","tools":["Skill","Read"],"mcp_servers":[],"model":"fixture-model","skills":["native-sibling","native-target","failed"]}`
	const end = `{"type":"result","subtype":"success","is_error":false,"result":"final answer"}`
	const events = `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Skill","id":"a","input":{"skill":"native-sibling"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"a"}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Skill","id":"b","input":{"skill":"native-target"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"b"}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Skill","id":"c","input":{"skill":"failed"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"c","is_error":true}]}}
{"type":"assistant","message":{"content":[{"type":"text","text":"more work"}]}}`
	judgeInit := strings.Replace(init, `["Skill","Read"]`, `[]`, 1)
	for _, tc := range []struct {
		name   string
		role   invocationRole
		stream string
		want   error
	}{
		{"solve", solve, init + "\n" + events + "\n" + end, nil},
		{"incomplete skill evidence", solve, init + "\n" + strings.Replace(events, `"tool_use_id":"b"`, `"tool_use_id":"unrelated"`, 1) + "\n" + end, nil},
		{"judge", judge, judgeInit + "\n" + end, nil},
		{"judge tools", judge, init + "\n" + end, errClaudePolicy},
		{"MCP", solve, strings.Replace(init, "[]", "[{}]", 1) + "\n" + end, errClaudePolicy},
		{"undiscovered skill", solve, strings.Replace(init, "native-target", "unrelated", 1) + "\n" + end, errClaudePolicy},
		{"malformed", solve, init + "\n{private", errClaudeStream},
		{"oversized", solve, init + "\n" + strings.Repeat(" ", 2<<20) + "\n" + end, errClaudeStream},
		{"incomplete", solve, init + "\n" + events, errClaudeStream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			exe := filepath.Join(t.TempDir(), "claude")
			if err := os.WriteFile(exe, []byte("#!/bin/bash\nset -euo pipefail\nprintf '%s\\n' \"$@\" > args\n/bin/cat > prompt\n/bin/cat events\n"), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "events"), []byte(tc.stream), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := runClaude(t.Context(), exe, invocation{scenarioID: "skills/target/case", dir: dir, role: tc.role, prompt: []byte("literal task"), skills: map[string]string{"native-sibling": "sibling", "native-target": "target", "failed": "bad"}})
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.want != nil {
				return
			}
			if got.scenarioID != "skills/target/case" || got.answer != "final answer" || got.model != "fixture-model" {
				t.Fatalf("result = %#v", got)
			}
			args, err := os.ReadFile(filepath.Join(dir, "args"))
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"--no-session-persistence", "--effort\nlow", "--strict-mcp-config\n--mcp-config\n{\"mcpServers\":{}}"}
			if tc.role == solve {
				want = append(want, "--max-turns\n10", "--setting-sources\nproject", "Edit(/.claude/**)", "Edit(/.git)")
				if tc.name == "incomplete skill evidence" {
					if !errors.Is(got.activationErr, errClaudeActivation) || got.activated != nil {
						t.Fatalf("incomplete evidence = %#v", got)
					}
				} else if got.activationErr != nil || !slices.Equal(got.activated, []string{"sibling", "target"}) {
					t.Fatalf("activations = %v", got.activated)
				}
			} else {
				want = append(want, "--max-turns\n1", "--restricted", "--tools\n\n", "--setting-sources\n\n")
			}
			for _, arg := range want {
				if !strings.Contains(string(args), strings.TrimSuffix(arg, "\n")+"\n") {
					t.Errorf("missing %q", arg)
				}
			}
			prompt, err := os.ReadFile(filepath.Join(dir, "prompt"))
			if err != nil || string(prompt) != "literal task" {
				t.Fatalf("stdin = %q (%v)", prompt, err)
			}
		})
	}
}
