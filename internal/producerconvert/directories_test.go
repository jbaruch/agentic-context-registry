package producerconvert

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

func TestCanonicalExactMarkdownSkillFilesRequirePublicationAndNativeBoundaries(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	const nativeFile = ".codex/skills/check/data.txt"
	const header = "# Check\r\n\r\n"
	const code = "Read `` @ ``.\r\n"
	const link = "Read [data](@#entry \"Title\").\r\n"
	const boundary = "Markdown operand does not have a native rebasing boundary"
	const unpublished = "is not a complete declared file path"
	const readme = "# Checkout only\r\n\r\nRead prefix[guide](<./rules/guide.md#guide>).\r\n"
	for _, fixture := range []struct{ selected, skill string }{
		{".", "skills/check"},
		{"plugins/orbit", "skills/check"},
		{".", "~~~"},
	} {
		selected, skill := fixture.selected, fixture.skill
		group := selected
		if skill == "~~~" {
			group += "/" + skill
		}
		for _, tc := range []struct {
			name, body, blocker string
			ignored, tracked    bool
		}{
			{"published code", code, "", true, true},
			{"published link", link, "", false, false},
			{"attached code", "Read prefix`@`.\r\n", boundary, false, false},
			{"attached padded code", "Read préfixe`` @ ``.\r\n", boundary, false, false},
			{"attached link", "Read prefix[data](@#entry).\r\n", boundary, false, false},
			{"attached link without fragment", "Read prefix[data](@).\r\n", boundary, false, false},
			{"attached angle link", "Read préfixe[data]( <@#entry>).\r\n", boundary, false, false},
			{"unpublished code", code, unpublished, true, false},
			{"unpublished link", link, unpublished, true, false},
		} {
			t.Run(group+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				producerGit(t, root, "init", "-q", "--template=")
				doc := path.Join(selected, skill, "SKILL.md")
				target := path.Join(selected, skill, "data.txt")
				readmePath := path.Join(selected, "README.md")
				original := header + strings.Replace(tc.body, "@", target, 1)
				plugin := `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/check"],"rules":["rules/guide.md"]}`
				if skill == "~~~" {
					// The named Tessl skill supplies a valid ID independent of its directory name.
					plugin = `{"name":"upstream/orbit","version":"2.3.4","skills":{"check":{"path":"~~~/SKILL.md"}},"rules":["rules/guide.md"]}`
				}
				put(t, root, path.Join(selected, ".tessl-plugin/plugin.json"), plugin, 0o644)
				put(t, root, path.Join(selected, "rules/guide.md"), "---\nalwaysApply: true\n---\n# Guide\n", 0o644)
				put(t, root, readmePath, readme, 0o644)
				put(t, root, doc, original, 0o644)
				put(t, root, target, "fixed data\n", 0o644)
				if tc.ignored {
					put(t, root, ".gitignore", "/"+target+"\n", 0o644)
				}
				if tc.tracked {
					producerGit(t, root, "add", "-f", "--", target)
				}
				before := treeAt(t, root)
				opts := Options{PackageRoot: filepath.Join(root, selected), Repository: "https://github.com/destination/nebula"}
				for _, dry := range []bool{true, false} {
					opts.DryRun = dry
					report, err := Convert(opts)
					if tc.blocker != "" {
						refusedInstruction(t, root, doc, before, report, err)
						if len(report.Blockers) != 1 || !strings.Contains(report.Blockers[0].Reason, tc.blocker) || !slices.Equal(report.Blockers[0].Lines, []int{3}) {
							t.Fatalf("dry=%t: expected %q at line 3, got %+v", dry, tc.blocker, report.Blockers)
						}
						if tc.blocker == boundary {
							native := packageref.RebaseMarkdownReferences([]byte(original), markdownSkillRebase(path.Join(selected, skill)))
							if string(native) != original {
								t.Fatalf("native renderer changed a refused operand: %q", native)
							}
						}
						continue
					}
					if err != nil || report.Wrote == dry || !slices.Contains(report.PublishedFiles, target) {
						t.Fatalf("dry=%t: expected conversion with published target %q, got %+v, %v", dry, target, report, err)
					}
					if slices.ContainsFunc(report.Changes, func(c Change) bool { return c.Path == doc || c.Path == readmePath }) {
						t.Fatal("canonical operand or checkout README was scheduled for a write")
					}
					if dry && !matches(before, treeAt(t, root)) {
						t.Fatal("preview changed the checkout")
					}
					got := read(t, root, doc)
					if got != original || read(t, root, readmePath) != readme {
						t.Fatal("conversion changed the canonical operand or checkout-only link")
					}
					native := packageref.RebaseMarkdownReferences([]byte(got), markdownSkillRebase(path.Join(selected, skill)))
					if want := header + strings.Replace(tc.body, "@", nativeFile, 1); string(native) != want {
						t.Fatalf("native output has %q, want %q", native, want)
					}
				}
			})
		}
	}
}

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
		{"tight angle link with relative alias", "./" + file, "Read [data](<@#entry>).", false},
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
				native := packageref.RebaseMarkdownReferences([]byte(got), markdownSkillRebase(checkout+"skills/check"))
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
