package producerconvert

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

func TestMovedExactMarkdownSkillFilesRequireNativeBoundaries(t *testing.T) {
	const file = "skills/check/data.txt"
	const mount = ".tessl/plugins/upstream/orbit/"
	const checkout = "plugins/orbit/"
	const doc = checkout + "skills/inspect/SKILL.md"
	for _, tc := range []struct {
		name, operand, shape string
		blocked              bool
	}{
		{"padded code span", mount + file, "Read `` @ ``.", false},
		{"code span attached to prose", mount + file, "Read prefix`@`.", true},
		{"plain link with fragment and title", "./" + file, `Read [data](@#entry "Title").`, false},
		{"link attached to prose", file, "Read prefix[data](@#entry).", true},
		{"tight angle link with relative alias", file, "Read [data](<@#entry>).", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := fixture(t)
			const header = "# Inspect\r\n"
			original := header + strings.Replace(tc.shape, "@", tc.operand, 1) + "\r\n"
			put(t, root, doc, original, 0o644)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				if tc.blocked {
					refusedInstruction(t, root, doc, before, report, err)
					if len(report.Blockers) != 1 || !strings.Contains(report.Blockers[0].Reason, "Markdown operand does not have a native rebasing boundary") || !slices.Equal(report.Blockers[0].Lines, []int{2}) {
						t.Fatalf("dry=%t: expected one native boundary blocker at line 2, got %+v", dry, report.Blockers)
					}
					continue
				}
				want := header + strings.Replace(tc.shape, "@", checkout+file, 1) + "\r\n"
				if err != nil || report.Wrote == dry || !slices.ContainsFunc(report.Changes, func(c Change) bool {
					return c.Path == doc && c.Before == original && c.After == want
				}) {
					t.Fatalf("dry=%t: expected exact file rewrite, got %+v, %v", dry, report.Blockers, err)
				}
				if dry {
					if !matches(before, treeAt(t, root)) {
						t.Fatal("preview changed the checkout")
					}
					continue
				}
				got := read(t, root, doc)
				if got != want {
					t.Fatalf("checkout has %q, want %q", got, want)
				}
				native := packageref.RebaseSkillReferences([]byte(got), checkout+"skills/check", ".codex/skills/check")
				if want := header + strings.Replace(tc.shape, "@", ".codex/skills/check/data.txt", 1) + "\r\n"; string(native) != want {
					t.Fatalf("native output has %q, want %q", native, want)
				}
			}
		})
	}
}

func TestGitSkillInventoryDeadlineIsActionable(t *testing.T) {
	root := t.TempDir()
	ctx, cancel := context.WithDeadline(t.Context(), time.Time{})
	defer cancel()
	files, err := publishableSkillFiles(ctx, root, []string{"skills/check/data.txt"})
	if files != nil || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected inventory to fail with the deadline cause, got %v, %v", files, err)
	}
	for _, want := range []string{"Git skill inventory timed out", "git rev-parse", root, "then retry"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("timeout diagnostic %q is missing %q", err, want)
		}
	}
}
