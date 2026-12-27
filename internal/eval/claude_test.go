//go:build darwin || linux

package eval

import (
	json "encoding/json/v2"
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
	bounded := judgeInit + "\n" + strings.Repeat(" ", (2<<20)-len(judgeInit)-1-len(end)) + end
	const forbiddenAfterSkill = `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Skill","input":{}},{"type":"tool_use","name":"Bash"}]}}`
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
		{"forbidden after incomplete skill", solve, init + "\n" + forbiddenAfterSkill + "\n" + end, errClaudePolicy},
		{"baseline", solve, `{"type":"system","subtype":"init","tools":["Read","Write","Edit"],"skills":[],"mcp_servers":[],"model":"fixture-model"}` + "\n" + end, nil},
		{"at stream limit", judge, bounded, nil},
		{"malformed", solve, init + "\n{private\n" + end, errClaudeStream},
		{"oversized", judge, bounded + "\n", errClaudeStream},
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
			skills := map[string]string{"native-sibling": "sibling", "native-target": "target", "failed": "bad"}
			if tc.name == "baseline" {
				skills = nil
			}
			got, err := runClaude(t.Context(), exe, invocation{scenarioID: "skills/target/case", dir: dir, role: tc.role, prompt: []byte("literal task"), skills: skills})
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
				want = append(want, "--permission-mode\nacceptEdits", "--max-turns\n10", "--setting-sources\nproject", "Edit(/.claude/**)", "Edit(/.git)")
				argv := strings.Split(string(args), "\n")
				i := slices.Index(argv, "--settings")
				var settings struct {
					Permissions map[string]bool `json:"permissions"`
				}
				if i < 0 || i+1 >= len(argv) || json.Unmarshal([]byte(argv[i+1]), &settings) != nil ||
					!settings.Permissions["blockReadsOutsideWorkingDirectories"] || !settings.Permissions["blockWritesOutsideWorkingDirectories"] {
					t.Fatalf("missing working-directory confinement in %q", argv)
				}
				if tc.name == "incomplete skill evidence" {
					if !errors.Is(got.activationErr, errClaudeActivation) || got.activated != nil {
						t.Fatalf("incomplete evidence = %#v", got)
					}
				} else {
					wantIDs := []string{"sibling", "target"}
					if tc.name == "baseline" {
						wantIDs = nil
					}
					if got.activationErr != nil || !slices.Equal(got.activated, wantIDs) {
						t.Fatalf("activations = %v (%v)", got.activated, got.activationErr)
					}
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
