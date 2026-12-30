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

func addHiddenHelper(t *testing.T, source string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(source, "agent-plugin.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, source, "agent-plugin.yaml", strings.Replace(string(data), "  skills:\n", "  skills:\n    - id: helper\n      path: skills/helper\n", 1))
	write(t, source, "skills/helper/SKILL.md", "---\nname: helper\ndescription: Internal helper.\nuser-invocable: false\n---\n")
}

func testStreamRunner(t *testing.T, id, script, model string) {
	source := checkout(t, "skills/search/b")
	addHiddenHelper(t, source)
	manifest, err := os.ReadFile(filepath.Join(source, "agent-plugin.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, source, "agent-plugin.yaml", strings.Replace(string(manifest), "artifacts:\n", `artifacts:
  rules:
    - id: guide
      path: rules/guide.md
      activation:
        mode: always
  scripts:
    - id: route
      path: scripts/route.sh
`, 1))
	write(t, source, "rules/guide.md", "Read [the route skill](skills/search/SKILL.md).")
	write(t, source, "scripts/route.sh", "#!/bin/sh\necho route\n")
	commitFixture(t, source)
	for _, mode := range []string{"success", "ordinary", "unknown", "block"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			command, prepare, _ := native(id)
			write(t, dir, command, "#!/bin/bash\nset -euo pipefail\n"+script)
			write(t, dir, mode, "")
			input := cli.Invocation{EvalRun: true, EvalRunner: id, EvalRepeats: 3}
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
				if slices.ContainsFunc(run.Notices, func(n cli.Notice) bool { return n.Code == "eval_activation_unverified" }) {
					t.Fatalf("observed skill read flagged as unverified: %+v", run.Notices)
				}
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
