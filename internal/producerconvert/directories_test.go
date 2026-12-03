package producerconvert

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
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

const (
	nestedDirectoryPackage     = "packages/orbit"
	protectedDirectoryPrefix   = ".vscode"
	protectedDirectoryOperand  = protectedDirectoryPrefix + "/alpha"
	protectedDirectorySkill    = nestedDirectoryPackage + "/" + protectedDirectoryOperand
	protectedDirectoryMarkdown = protectedDirectorySkill + "/paths.md"
	protectedDirectoryRewrite  = "Use `" + protectedDirectorySkill + "/`.\n"
)

func nestedDirectoryFixture(t *testing.T, operand string) (string, Options) {
	t.Helper()
	root := t.TempDir()
	producerGit(t, root, "init", "-q", "--template=")
	producerGit(t, root, "config", "core.excludesFile", os.DevNull)
	skill := nestedDirectoryPackage + "/" + operand
	put(t, root, nestedDirectoryPackage+"/.tessl-plugin/plugin.json", `{"name":"legacy/orbit","version":"1.2.3","skills":["`+operand+`"]}`, 0o644)
	put(t, root, skill+"/SKILL.md", "---\nname: alpha\ndescription: Synthetic directory fixture.\n---\n# Alpha\n", 0o644)
	put(t, root, skill+"/paths.md", "Use `"+operand+"`.\n", 0o644)
	return root, Options{PackageRoot: filepath.Join(root, nestedDirectoryPackage), Repository: "https://github.com/example/renamed"}
}

func TestDescriptiveDirectoryWithAbsentProtectedRootPrefix(t *testing.T) {
	root, opts := nestedDirectoryFixture(t, protectedDirectoryOperand)
	before := treeAt(t, root)
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		if err != nil || report.Wrote == dry {
			t.Fatalf("dry-run %t: expected successful conversion, wrote %t: %v", dry, report.Wrote, err)
		}
		i := slices.IndexFunc(report.Changes, func(change Change) bool { return change.Path == protectedDirectoryMarkdown })
		if i < 0 || report.Changes[i].After != protectedDirectoryRewrite {
			t.Fatalf("dry-run %t: expected checkout-relative directory rewrite: %+v", dry, report.Changes)
		}
		if !slices.Equal(report.PublishedFiles, []string{manifest.Filename, protectedDirectorySkill + "/SKILL.md", protectedDirectoryMarkdown}) {
			t.Fatalf("unexpected publication inventory: %v", report.PublishedFiles)
		}
		absent(t, root, protectedDirectoryPrefix)
		if dry && !matches(before, treeAt(t, root)) {
			t.Fatal("dry-run changed source")
		}
	}
	if got := read(t, root, protectedDirectoryMarkdown); got != protectedDirectoryRewrite {
		t.Fatalf("rewritten Markdown = %q, want %q", got, protectedDirectoryRewrite)
	}
}

func TestDescriptiveDirectoryRefusesExistingProtectedRootPrefix(t *testing.T) {
	for _, name := range []string{"empty directory", "dangling symlink"} {
		t.Run(name, func(t *testing.T) {
			root, opts := nestedDirectoryFixture(t, protectedDirectoryOperand)
			prefix := filepath.Join(root, protectedDirectoryPrefix)
			// Following either prefix could incorrectly suggest the operand is absent.
			var err error
			if name == "empty directory" {
				err = os.Mkdir(prefix, 0o755)
			} else {
				err = os.Symlink("missing-fixture-target", prefix)
			}
			if err != nil {
				t.Fatal(err)
			}
			refusedBeforeWrites(t, root, opts, protectedDirectoryMarkdown, "cannot prove Markdown directory operand is unique")
		})
	}
}

func TestDescriptiveDirectoryRefusesReservedMigrationPrefixes(t *testing.T) {
	for _, prefix := range []string{transactionPath, ReceiptPath, strings.ToUpper(transactionPath), strings.ToUpper(ReceiptPath)} {
		t.Run(prefix, func(t *testing.T) {
			operand := prefix + "/alpha"
			root, opts := nestedDirectoryFixture(t, operand)
			absent(t, root, prefix)
			refusedBeforeWrites(t, root, opts, nestedDirectoryPackage+"/"+operand+"/paths.md", "cannot prove Markdown directory operand is unique")
			absent(t, root, transactionPath)
		})
	}
}

func TestDescriptiveDirectoryRechecksProtectedRootPrefix(t *testing.T) {
	for _, phase := range []string{"validate", "commit"} {
		t.Run(phase, func(t *testing.T) {
			root, opts := nestedDirectoryFixture(t, protectedDirectoryOperand)
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			before := treeAt(t, root)
			prefix := filepath.Join(root, protectedDirectoryPrefix)
			report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == phase {
					return os.Mkdir(prefix, 0o755)
				}
				return nil
			}})
			var refusal *Error
			if report.Wrote || !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != protectedDirectoryOperand {
				t.Fatalf("late protected prefix should refuse at %s: wrote %t, err %v", phase, report.Wrote, err)
			}
			if info, err := os.Lstat(prefix); err != nil || !info.IsDir() {
				t.Fatalf("late protected prefix was not preserved: %v", err)
			}
			if !matches(before, treeAt(t, root)) {
				t.Fatal("failed apply changed source outside the fixture's protected prefix")
			}
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
		})
	}
}
