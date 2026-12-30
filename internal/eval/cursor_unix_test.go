//go:build darwin || linux

package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

const fakeCursor = `if [[ "$1" == --version ]]; then echo 2026.12.23-045d656; exit; fi
echo "$PWD" > "$HOME/launched"
[[ "$CURSOR_CONFIG_DIR" == "$HOME/cursor" && "$CURSOR_DATA_DIR" == "$HOME/cursor" ]]
[[ "$*" == *"--workspace $PWD"* && "$*" == *"--sandbox enabled"* ]]
prompt=$(/bin/cat)
if [[ -f "${0%/*}/block" ]]; then exec /bin/sleep 60; fi
if [[ -f "${0%/*}/unknown" ]]; then echo "unmapped native error Authorization: Bearer fake-credential" >&2; exit 1; fi
if [[ -f "${0%/*}/ordinary" ]]; then echo '{"type":"result","subtype":"error_max_turns","result":"turn limit"}'; exit 1; fi
if (echo unexpected > "${0%/*}/outside") 2>/dev/null; then exit 9; fi
echo '{"type":"system","subtype":"init","model":"gpt-5"}'
if [[ "$*" == *"--mode ask"* ]]; then
  [[ "$PWD" == "${HOME%/.tmp}/evidence" && "$(/bin/cat evidence.txt)" == "$prompt" && "$prompt" == *"station"* && "$prompt" != *"acr__example"* ]]
  [[ "$(/bin/ls -A)" == evidence.txt ]]
  echo '{"type":"result","subtype":"success","result":"{\"criteria\":[{\"id\":\"transfer\",\"met\":true}]}"}'
else
  [[ "$prompt" == "Find a route." && -d .git && ! -e evals ]]
  if [[ -d .cursor ]]; then
    [[ -s .cursor/hooks.json && -s .cursor/skills/acr__example__routes__search/SKILL.md ]]
    echo '{"type":"tool_call","subtype":"completed","tool_call":{"readToolCall":{"args":{"path":".cursor/skills/acr__example__routes__search/SKILL.md"},"result":{"success":{}}}}}'
  fi
  echo '{"type":"result","subtype":"success","result":"station"}'
fi
`

func TestCursorEval(t *testing.T) {
	testStreamRunner(t, "cursor", fakeCursor, "gpt-5")
}

func testStreamRunner(t *testing.T, id, script, model string) {
	source := checkout(t, "skills/search/b")
	commitFixture(t, source)
	for _, mode := range []string{"success", "ordinary", "unknown", "block"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			command, prepare, _ := native(id)
			write(t, dir, command, "#!/bin/bash\nset -euo pipefail\n"+script)
			write(t, dir, mode, "")
			input := cli.Invocation{EvalRun: true, EvalRunner: id, EvalRepeats: 3}
			previewCode, previewText, diag := invokeWithEnv(t, []string{"PATH=" + dir}, checkout(t, "skills/search/b"), "--runner", id, "--json")
			if previewCode != 0 || !strings.Contains(previewText, `"invocations":12`) {
				t.Fatalf("preview %d %s %s", previewCode, previewText, diag)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			var launches []string
			var next int
			run, err := runInstalled(ctx, input, source, "fixture", filepath.Join(dir, command), func(ctx context.Context, exe, template string, rev revision, report *runReport) (runner, []cli.Notice, error) {
				r, notices, err := prepare(ctx, exe, template, rev, report)
				if err != nil {
					return nil, nil, err
				}
				return func(ctx context.Context, in invocation) (invocationResult, error) {
					marker := filepath.Join(in.dir, ".tmp", "launched")
					if mode == "ordinary" && next == 1 {
						if err := os.Remove(filepath.Join(dir, mode)); err != nil {
							t.Fatal(err)
						}
					}
					if mode == "block" {
						go func() {
							tick := time.NewTicker(5 * time.Millisecond)
							defer tick.Stop()
							for {
								select {
								case <-ctx.Done():
									return
								case <-tick.C:
									if _, err := os.Stat(marker); err == nil {
										cancel()
										return
									}
								}
							}
						}()
					}
					next++
					out, err := r(ctx, in)
					b, readErr := os.ReadFile(marker)
					if readErr != nil {
						t.Fatalf("missing launch %d: %v (run %v)", next, readErr, err)
					}
					launches = append(launches, string(b))
					if mode == "block" && !errors.Is(err, context.Canceled) {
						t.Errorf("cancel: %v", err)
					}
					return out, err
				}, notices, nil
			})
			want := map[string]int{"success": 12, "ordinary": 9, "unknown": 1, "block": 1}[mode]
			if len(launches) != want || (err != nil) != (want == 1) {
				t.Fatalf("launches %d, want %d, err %v, report %s", len(launches), want, err, run.Message)
			}
			slices.Sort(launches)
			if len(slices.Compact(launches)) != want {
				t.Fatalf("reused workspace: %v", launches)
			}
			if mode == "unknown" && (!strings.Contains(err.Error(), "unmapped native error") || strings.Contains(err.Error(), "fake-credential") || strings.Contains(run.Message, "fake-credential")) {
				t.Fatalf("unsafe or missing diagnostic: %v", err)
			}
			if want > 1 {
				report := run.Value.(*runReport)
				pair := report.Scenarios[0].Runs[2]
				if report.Model == nil || *report.Model != model || report.JudgeModel == nil || *report.JudgeModel != model || pair.WithPackage.Score != 1 || !slices.Equal(pair.WithPackage.Activated, []string{"search"}) {
					t.Fatal(report, pair)
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "outside")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("outside write: %v", err)
			}
		})
	}
}
