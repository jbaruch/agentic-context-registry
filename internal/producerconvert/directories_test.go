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

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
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

func TestMarkdownSkillOperandPublicationAndAttachment(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	const selected = "plugins/orbit"
	const skill = selected + "/skills/check"
	const target = skill + "/data.txt"
	const header = "# Check\r\n\r\n"
	const mounted = ".tessl/plugins/upstream/orbit/skills/check/data.txt"
	const native = ".codex/skills/check/data.txt"
	const invalid = "owned reference is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration"
	const boundary = "Markdown operand does not have a native rebasing boundary; review the operand and provide its intended checkout or native path"
	for _, content := range []struct {
		name, doc string
		shipped   bool
	}{
		{"shipped", skill + "/SKILL.md", true},
		{"checkout-only", selected + "/README.md", false},
	} {
		for _, publication := range []string{"published", "absent", "unpublished"} {
			for _, tc := range []struct {
				name, body, operand string
				attached            bool
				line                int
			}{
				{"attached-link", "Read prefix[data](@).\r\n", target, true, 3},
				{"attached-bare", "Read prefix`@`.\r\n", target, true, 3},
				{"attached-double-quoted", "Read prefix`\"@\"`.\r\n", target, true, 3},
				{"attached-single-quoted", "Read prefix`'@'`.\r\n", target, true, 3},
				{"later-bare", "Read prefix`` cat\t@ ``.\r\n", mounted, false, 3},
				{"later-double-quoted", "Read prefix`` cat\t\"@\" ``.\r\n", mounted, false, 3},
				{"later-single-quoted", "Read prefix`` cat\t'@' ``.\r\n", target, false, 3},
				{"later-local-single-line", "Read prefix``cat '@'``.\r\n", "skills/check/data.txt", false, 3},
				{"later-dot-single-line", "Read prefix``cat --file=\"@\"``.\r\n", "./skills/check/data.txt", false, 3},
				{"later-after-paired-backslashes", "Read prefix``cat label\\\\ '@'``.\r\n", "skills/check/data.txt", false, 3},
				{"later-local-lf", "Read prefix``cat\n@``.\n", "skills/check/data.txt", false, 4},
				{"later-local-crlf", "Read préfixe`` \"cat file\"\r\n@ ``.\r\n", "skills/check/data.txt", false, 4},
				{"later-mounted-crlf", "Read prefix`` cat\r\n\"@\" ``.\r\n", mounted, false, 4},
				{"later-canonical-crlf", "Read prefix`` cat\r\n'@' ``.\r\n", target, false, 4},
				{"later-dot-local-lf", "Read prefix``cat\n@``.\n", "./skills/check/data.txt", false, 4},
				{"later-dot-local-crlf", "Read préfixe`` cat\r\n\"@\" ``.\r\n", "./skills/check/data.txt", false, 4},
				{"later-dot-before-folded-lf", "Read prefix``cat @\nsuffix``.\n", "./skills/check/data.txt", false, 3},
				{"later-dot-before-folded-crlf", "Read prefix``cat @\r\nsuffix``.\r\n", "./skills/check/data.txt", false, 3},
				{"later-dot-quoted-option-crlf", "Read prefix``cat\r\n--file=\"@\"``.\r\n", "./skills/check/data.txt", false, 4},
				{"later-empty-double-canonical", "Read prefix``cat \"\"@``.\r\n", target, false, 3},
				{"later-empty-single-canonical", "Read prefix``cat ''@``.\r\n", target, false, 3},
				{"later-empty-double-then-single-quoted", "Read prefix``cat\r\n\"\"'@'``.\r\n", "./skills/check/data.txt", false, 4},
				{"later-empty-single-then-double-quoted", "Read prefix``cat\n''\"@\"``.\n", "./skills/check/data.txt", false, 4},
				{"later-empty-before-and-after-option", "Read prefix``cat\r\n''--file=\"\"''@``.\r\n", "./skills/check/data.txt", false, 4},
				{"later-empty-after-assignment", "Read prefix``cat\nFILE=''\"@\"``.\n", mounted, false, 4},
			} {
				t.Run(content.name+"/"+publication+"/"+tc.name, func(t *testing.T) {
					doc := content.doc
					root := t.TempDir()
					producerGit(t, root, "init", "-q", "--template=")
					put(t, root, selected+"/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/check"]}`, 0o644)
					put(t, root, skill+"/SKILL.md", "# Check\n", 0o644)
					original := header + strings.Replace(tc.body, "@", tc.operand, 1)
					put(t, root, doc, original, 0o644)
					if publication != "absent" {
						put(t, root, target, "fixed data\n", 0o644)
					}
					if publication == "unpublished" {
						put(t, root, ".gitignore", "/"+target+"\n", 0o644)
					}
					checkoutRelative := !content.shipped && strings.HasPrefix(tc.operand, "./")
					var reason string
					switch {
					case publication != "published" && !checkoutRelative:
						reason = invalid
					case content.shipped && tc.attached:
						reason = boundary
					}
					want := header + strings.Replace(tc.body, "@", target, 1)
					if checkoutRelative {
						want = original
					}
					before := treeAt(t, root)
					opts := Options{PackageRoot: filepath.Join(root, selected), Repository: "https://github.com/destination/nebula"}
					for _, dry := range []bool{true, false} {
						opts.DryRun = dry
						report, err := Convert(opts)
						if reason != "" {
							refusedInstruction(t, root, doc, before, report, err)
							if len(report.Blockers) != 1 || report.Blockers[0].Path != doc || report.Blockers[0].Reason != reason || !slices.Equal(report.Blockers[0].Lines, []int{tc.line}) {
								t.Fatalf("dry=%t: expected %q at %s:%d, got %+v", dry, reason, doc, tc.line, report.Blockers)
							}
							continue
						}
						if err != nil || report.Wrote == dry || (publication == "published" && !slices.Contains(report.PublishedFiles, target)) {
							t.Fatalf("dry=%t: expected conversion with %s target %q, got %+v, %v", dry, publication, target, report, err)
						}
						for _, change := range report.Changes {
							if change.Path == doc && (original == want || change.Before != original || change.After != want) {
								t.Fatalf("dry=%t: unexpected change to %s: %+v", dry, doc, change)
							}
						}
						if original != want && !slices.ContainsFunc(report.Changes, func(change Change) bool { return change.Path == doc }) {
							t.Fatalf("dry=%t: missing exact change to %s", dry, doc)
						}
						if dry {
							if !matches(before, treeAt(t, root)) {
								t.Fatal("preview changed the checkout")
							}
							continue
						}
						got := read(t, root, doc)
						if got != want {
							t.Fatalf("applied Markdown = %q, want %q", got, want)
						}
						if content.shipped {
							rendered := packageref.RebaseMarkdownReferences([]byte(got), markdownSkillRebase(skill))
							if wantNative := header + strings.Replace(tc.body, "@", native, 1); string(rendered) != wantNative {
								t.Fatalf("native Markdown = %q, want %q", rendered, wantNative)
							}
						}
						absent(t, root, transactionPath)
					}
				})
			}
		}
	}
}

func TestNestedShippedEmptyQuoteEdges(t *testing.T) {
	const skill = "plugins/orbit/skills/check"
	const doc = skill + "/SKILL.md"
	const canonical = skill + "/data.txt"
	const local = "./skills/check/data.txt"
	const native = ".codex/skills/check/data.txt"
	const compound = "owned reference does not occupy the entire Markdown code span; migrate the compound reference manually"
	for _, lines := range []struct{ name, eol string }{{"lf", "\n"}, {"crlf", "\r\n"}} {
		for _, tc := range []struct {
			name, operand, source string
			refused               bool
		}{
			{"leading-bare", `""''@`, local, false},
			{"trailing-bare", `@''""`, local, false},
			{"trailing-quoted-canonical", `"@"''`, canonical, false},
			{"both-edges-quoted", `""'@'''""`, local, false},
			{"option-value", `''--file="""@"''`, local, false},
			{"nonempty-after-empty-suffix", `"@"''suffix`, local, true},
			{"nonempty-quoted-suffix", `"@"''"suffix"`, local, true},
			{"empty-looking-inside-nonempty-suffix", `@"''"`, local, true},
			{"unpaired-suffix", `"@"'''`, local, true},
			{"escaped-space-before-empty-prefix", `label\ ''@`, local, true},
			{"escaped-space-after-empty-suffix", `@''\ suffix`, local, true},
			{"control-before-empty-prefix", "label\v''@", local, true},
			{"control-after-empty-suffix", "@''\fsuffix", local, true},
			{"bare-cr-after-empty-suffix", "@''\rsuffix", local, true},
		} {
			t.Run(lines.name+"/"+tc.name, func(t *testing.T) {
				root, opts := fixture(t)
				body := "# Check" + lines.eol + lines.eol + "Read prefix`cat" + lines.eol + tc.operand + "`." + lines.eol
				original := strings.Replace(body, "@", tc.source, 1)
				want := strings.Replace(body, "@", canonical, 1)
				put(t, root, doc, original, 0o644)
				before := treeAt(t, root)
				for _, dry := range []bool{true, false} {
					opts.DryRun = dry
					report, err := Convert(opts)
					if tc.refused {
						refusedInstruction(t, root, doc, before, report, err)
						if len(report.Blockers) != 1 || report.Blockers[0].Path != doc || report.Blockers[0].Reason != compound || !slices.Equal(report.Blockers[0].Lines, []int{4}) {
							t.Fatalf("dry=%t: expected compound refusal at %s:4, got %+v", dry, doc, report.Blockers)
						}
						continue
					}
					if err != nil || report.Wrote == dry {
						t.Fatalf("dry=%t: expected conversion, got %+v, %v", dry, report, err)
					}
					index := slices.IndexFunc(report.Changes, func(change Change) bool { return change.Path == doc })
					if original == want && index != -1 || original != want && (index == -1 || report.Changes[index].Before != original || report.Changes[index].After != want) {
						t.Fatalf("dry=%t: expected exact change from %q to %q, got %+v", dry, original, want, report.Changes)
					}
					if dry {
						if !matches(before, treeAt(t, root)) {
							t.Fatal("preview changed the checkout")
						}
						continue
					}
					got := read(t, root, doc)
					if got != want {
						t.Fatalf("applied Markdown = %q, want %q", got, want)
					}
					rendered := packageref.RebaseMarkdownReferences([]byte(got), markdownSkillRebase(skill))
					if wantNative := strings.Replace(body, "@", native, 1); string(rendered) != wantNative {
						t.Fatalf("native Markdown = %q, want %q", rendered, wantNative)
					}
				}
			})
		}
	}
}

func TestNestedShippedFoldedQuotedCompoundsRefuseBeforeWrites(t *testing.T) {
	const doc = "plugins/orbit/skills/check/SKILL.md"
	const path = "./skills/check/data.txt"
	for _, tc := range []struct{ name, fold, operand string }{
		{"single-literal-backslash", "\n", `'\` + path + `'`},
		{"double-literal-backslash", "\r\n", `"\` + path + `"`},
		{"single-leading-content", "\r\n", `'prefix ` + path + `'`},
		{"double-leading-content", "\n", `"prefix ` + path + `"`},
		{"single-joined-prefix", "\n", `prefix'` + path + `'`},
		{"double-joined-prefix", "\r\n", `prefix"` + path + `"`},
		{"single-joined-suffix", "\n", `'` + path + `'suffix`},
		{"double-joined-suffix", "\r\n", `"` + path + `"suffix`},
		{"single-joined-quoted-suffix", "\r\n", `'` + path + `'"suffix"`},
		{"double-joined-quoted-suffix", "\n", `"` + path + `"'suffix'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := fixture(t)
			original := "# Check" + tc.fold + tc.fold + "Read prefix``cat" + tc.fold + tc.operand + "``." + tc.fold
			put(t, root, doc, original, 0o644)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				refusedInstruction(t, root, doc, before, report, err)
				if len(report.Blockers) != 1 || report.Blockers[0].Path != doc || !slices.Equal(report.Blockers[0].Lines, []int{4}) {
					t.Fatalf("dry=%t: expected refusal at %s:4, got %+v", dry, doc, report.Blockers)
				}
			}
		})
	}
}

func TestNestedShippedEscapedOperandsRefuseBeforeWrites(t *testing.T) {
	const doc = "plugins/orbit/skills/check/SKILL.md"
	const file = "skills/check/data.txt"
	const compound = "owned reference does not occupy the entire Markdown code span; migrate the compound reference manually"
	for _, tc := range []struct {
		name, space, operand string
		line                 int
	}{
		{"single-line-literal-backslash", " ", `'\` + file + `'`, 3},
		{"single-line-double-quoted-backslash", " ", `"\` + file + `"`, 3},
		{"single-line-escaped-space", " ", `prefix\ './` + file + `'`, 3},
		{"folded-lf-escaped-space", "\n", `prefix\ './` + file + `'`, 4},
		{"folded-crlf-escaped-space", "\r\n", `prefix\ './` + file + `'`, 4},
		{"folded-escaped-space-before-bare-path", "\r\n", `prefix\ ./` + file, 4},
		{"nonempty-value-with-empty-prefix", " ", `''"./` + file + ` extra"`, 3},
		{"nonempty-suffix-with-empty-prefix", "\n", `""'./` + file + `'suffix`, 4},
		{"literal-backslash-with-empty-prefix", "\r\n", `""'\./` + file + `'`, 4},
		{"escaped-space-before-empty-prefix", "\r\n", `prefix\ ''./` + file, 4},
		{"inner-assignment-with-empty-prefix", "\n", `''"NAME=./` + file + `"`, 4},
		// Literal control bytes join the path to adjacent text just as an escaped space does.
		{"after-vertical-tab", "\v", `''./` + file, 3},
		{"after-form-feed", "\f", `''./` + file, 3},
		{"after-bare-cr", "\r", `''./` + file, 3},
		{"before-vertical-tab-suffix", " ", "./" + file + "\vsuffix", 3},
		{"before-form-feed-suffix", " ", "./" + file + "\fsuffix", 3},
		{"before-bare-cr-suffix", " ", "./" + file + "\rsuffix", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := fixture(t)
			put(t, root, doc, "# Check\r\n\r\nRead prefix``cat"+tc.space+tc.operand+"``.\r\n", 0o644)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				refusedInstruction(t, root, doc, before, report, err)
				if len(report.Blockers) != 1 || report.Blockers[0].Path != doc || report.Blockers[0].Reason != compound || !slices.Equal(report.Blockers[0].Lines, []int{tc.line}) {
					t.Fatalf("dry=%t: expected compound refusal at %s:%d, got %+v", dry, doc, tc.line, report.Blockers)
				}
			}
		})
	}
}

func TestNestedReadmeQuotedPathRequiresPublishedFullValue(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	const selected = "plugins/orbit"
	const readme = selected + "/README.md"
	const prefix = "skills/check/data.txt"
	const full = prefix + " missing"
	const input = "Read prefix`\"" + full + "\"`.\n"
	const invalid = "owned reference is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration"
	for _, publication := range []string{"absent", "ignored", "published"} {
		t.Run(publication, func(t *testing.T) {
			root := t.TempDir()
			producerGit(t, root, "init", "-q", "--template=")
			put(t, root, selected+"/.tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"2.3.4","skills":["skills/check"]}`, 0o644)
			put(t, root, selected+"/skills/check/SKILL.md", "# Check\n", 0o644)
			put(t, root, selected+"/"+prefix, "published prefix\n", 0o644)
			put(t, root, readme, input, 0o644)
			if publication != "absent" {
				put(t, root, selected+"/"+full, "full quoted value\n", 0o644)
			}
			if publication == "ignored" {
				put(t, root, ".gitignore", "/"+selected+"/"+full+"\n", 0o644)
			}
			before := treeAt(t, root)
			opts := Options{PackageRoot: filepath.Join(root, selected), Repository: "https://github.com/destination/nebula"}
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				if publication != "published" {
					refusedInstruction(t, root, readme, before, report, err)
					if len(report.Blockers) != 1 || report.Blockers[0].Path != readme || report.Blockers[0].Reason != invalid || !slices.Equal(report.Blockers[0].Lines, []int{1}) {
						t.Fatalf("dry=%t: expected refusal for the full quoted value, got %+v", dry, report.Blockers)
					}
					continue
				}
				if err != nil || report.Wrote == dry || !slices.Contains(report.PublishedFiles, selected+"/"+prefix) || !slices.Contains(report.PublishedFiles, selected+"/"+full) {
					t.Fatalf("dry=%t: expected successful conversion with both published paths, got %+v, %v", dry, report, err)
				}
				if got := read(t, root, readme); got != input || slices.ContainsFunc(report.Changes, func(change Change) bool { return change.Path == readme }) {
					t.Fatalf("dry=%t: README changed to %q, changes %+v", dry, got, report.Changes)
				}
			}
		})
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
	files, fromGit, err := publishableSkillFiles(ctx, root, []string{"skills/check/data.txt"})
	if files != nil || fromGit || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected inventory to fail with the deadline cause, got files=%v, fromGit=%v, err=%v", files, fromGit, err)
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

func TestDescriptiveDirectoryAlternatePackagePath(t *testing.T) {
	const operand = "skills/alpha"
	const target = nestedDirectoryPackage + "/" + operand
	const doc = target + "/paths.md"
	const alternate = nestedDirectoryPackage + "/" + target
	const marker = "/marker.txt"
	const content = "Synthetic alternate directory.\n"
	for _, tc := range []struct{ name, directory string }{
		{"exact case", alternate},
		{"mixed case", nestedDirectoryPackage + "/Packages/orbit/" + operand},
		{"different name", nestedDirectoryPackage + "/Packages/orbit/skills/alphabet"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := nestedDirectoryFixture(t, operand)
			put(t, root, doc, "Use `"+target+"`.\n", 0o644)
			put(t, root, tc.directory+marker, content, 0o644)
			// Expect a collision only when the filesystem resolves the operand's
			// literal spelling from both bases, independent of the host OS.
			if _, err := os.Stat(filepath.Join(root, alternate)); err == nil {
				refusedBeforeWrites(t, root, opts, doc, "more than one checkout destination")
				return
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
			report, err := Convert(opts)
			if err != nil || !report.Wrote {
				t.Fatalf("expected conversion with a unique destination, wrote %t: %v", report.Wrote, err)
			}
			if got, want := read(t, root, doc), "Use `"+target+"/`.\n"; got != want {
				t.Fatalf("rewritten Markdown = %q, want %q", got, want)
			}
			if got := read(t, root, tc.directory+marker); got != content {
				t.Fatalf("alternate directory content changed to %q", got)
			}
		})
	}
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

func TestDescriptiveDirectoryDoesNotBypassCanonicalFileProof(t *testing.T) {
	const description = "Use `" + protectedDirectoryOperand + "`.\n"
	const link = "[entry](<" + protectedDirectorySkill + "/SKILL.md#alpha> \"Title\").\n"
	for _, tc := range []struct {
		name, prefix string
		blocked      bool
	}{
		{"separate link opener", "Read ", false},
		{"attached link opener", "Read prefix", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := nestedDirectoryFixture(t, protectedDirectoryOperand)
			original := description + tc.prefix + link
			put(t, root, protectedDirectoryMarkdown, original, 0o644)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				if tc.blocked {
					refusedInstruction(t, root, protectedDirectoryMarkdown, before, report, err)
					if len(report.Blockers) != 1 || !slices.Equal(report.Blockers[0].Lines, []int{2}) ||
						!strings.Contains(report.Blockers[0].Reason, "native rebasing boundary") {
						t.Fatalf("dry=%t: expected the canonical link to refuse on line 2, got %+v", dry, report.Blockers)
					}
					continue
				}
				want := protectedDirectoryRewrite + tc.prefix + link
				if err != nil || report.Wrote == dry || !slices.ContainsFunc(report.Changes, func(change Change) bool {
					return change.Path == protectedDirectoryMarkdown && change.Before == original && change.After == want
				}) {
					t.Fatalf("dry=%t: expected only the descriptive operand to change in Markdown, got %+v, %v", dry, report, err)
				}
				if dry && !matches(before, treeAt(t, root)) {
					t.Fatal("preview changed source")
				}
				if !dry && read(t, root, protectedDirectoryMarkdown) != want {
					t.Fatalf("applied Markdown should be %q", want)
				}
				absent(t, root, protectedDirectoryPrefix)
			}
		})
	}
}

func TestDescriptiveDirectoryRefusesExistingProtectedRootPrefix(t *testing.T) {
	for _, name := range []string{"empty directory", "populated directory", "dangling symlink"} {
		t.Run(name, func(t *testing.T) {
			root, opts := nestedDirectoryFixture(t, protectedDirectoryOperand)
			prefix := filepath.Join(root, protectedDirectoryPrefix)
			const marker = protectedDirectoryOperand + "/marker.txt"
			const markerBody = "Existing checkout content.\n"
			const linkTarget = "missing-fixture-target"
			// The prefix must stop the proof even when the operand is absent.
			switch name {
			case "empty directory":
				if err := os.Mkdir(prefix, 0o755); err != nil {
					t.Fatal(err)
				}
			case "populated directory":
				put(t, root, marker, markerBody, 0o644)
			case "dangling symlink":
				if err := os.Symlink(linkTarget, prefix); err != nil {
					t.Fatal(err)
				}
			}
			refusedBeforeWrites(t, root, opts, protectedDirectoryMarkdown, "cannot prove Markdown directory operand is unique")
			// The conversion snapshot excludes this prefix, so check it directly.
			switch name {
			case "empty directory":
				if entries, err := os.ReadDir(prefix); err != nil || len(entries) != 0 {
					t.Fatalf("protected directory changed: %v, %v", entries, err)
				}
			case "populated directory":
				if got := read(t, root, marker); got != markerBody {
					t.Fatalf("protected checkout bytes changed: %q", got)
				}
			case "dangling symlink":
				if got, err := os.Readlink(prefix); err != nil || got != linkTarget {
					t.Fatalf("protected symlink changed: %q, %v", got, err)
				}
			}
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
