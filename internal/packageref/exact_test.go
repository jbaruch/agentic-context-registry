package packageref

import (
	"errors"
	"strings"
	"testing"
)

func TestRewriteFilesReportsEachUnresolvedReference(t *testing.T) {
	const source = "'quoted/file.md\nskills/check/missing.sh\n"
	_, err := RewriteFiles([]byte(source), nil, []string{"'quoted/file.md", "skills/check/"})
	var first *ReferenceError
	var all interface{ Unwrap() []error }
	if !errors.As(err, &first) || first.Offset != 0 || first.End != strings.IndexByte(source, '\n') ||
		!errors.As(err, &all) || len(all.Unwrap()) != 2 {
		t.Fatalf("expected both references, starting at the leading punctuation: %v", err)
	}
}

func TestExactOwnedPathsAndForeignBoundaries(t *testing.T) {
	files := map[string]string{"skills/check/run.sh": "plugins/demo/skills/check/run.sh", ".tessl/plugins/old/demo/skills/check/run.sh": "plugins/demo/skills/check/run.sh"}
	roots := []string{"skills/check/", ".tessl/plugins/old/demo/"}
	source := "Run `skills/check/run.sh`.\n[helper](.tessl/plugins/old/demo/skills/check/run.sh)\nFILE=\"skills/check/run.sh\"\nhttps://example.test/skills/check/run.sh\n.tessl/plugins/foreign/demo/skills/check/run.sh\n"
	want := "Run `plugins/demo/skills/check/run.sh`.\n[helper](plugins/demo/skills/check/run.sh)\nFILE=\"plugins/demo/skills/check/run.sh\"\nhttps://example.test/skills/check/run.sh\n.tessl/plugins/foreign/demo/skills/check/run.sh\n"
	got, err := RewriteFiles([]byte(source), files, roots)
	if err != nil || string(got) != want {
		t.Fatalf("rewrite=%s %v", got, err)
	}
	for _, invalid := range []string{`{"path":"skills/check/run.sh"}`, `open("skills/check/run.sh")`, "skills/check/run.sh$SUFFIX", "skills/check/$HELPER", "skills/check/missing.sh", "skills/check/../run.sh", ".tessl/plugins/old/demo/skills/check/"} {
		if _, err := RewriteFiles([]byte(invalid), files, roots); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
}

func TestMarkdownDestinationFileLookup(t *testing.T) {
	const file = "skills/check/data.txt"
	const mapped = "plugins/demo/" + file
	const scheme = "mailto:archive/data.txt"
	files := map[string]string{
		file:              mapped,
		file + "#literal": "plugins/demo/skills/check/literal-target.txt",
		scheme:            "plugins/demo/" + scheme,
	}
	for _, tc := range []struct{ raw, want string }{
		{file + "#literal", files[file+"#literal"]},
		{file + "#entry%20one#tail", mapped + "#entry%20one#tail"},
		{scheme + "#entry", scheme + "#entry"},
	} {
		ranges := []MarkdownRange{{End: len(tc.raw), Kind: MarkdownDestination}}
		got, err := RewriteMarkdownFiles([]byte(tc.raw), files, nil, ranges, nil)
		if err != nil || string(got) != tc.want {
			t.Errorf("destination %q: got %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
}

func TestShippedMarkdownQuotedAttachmentUsesRawPathOffsets(t *testing.T) {
	const path = "plugins/orbit/skills/check/data.txt"
	const source = "Read prefix``\r\n\"./" + path + "\" ``.\r\n"
	content := []byte(source)
	ranges := MarkdownFileRanges(content)
	files := map[string]string{path: path}
	roots := []string{"plugins/orbit/skills/check/"}
	got, err := RewriteMarkdownFiles(content, files, roots, ranges, files)
	if err != nil || string(got) != source {
		t.Fatalf("checkout Markdown = %q, %v; want original bytes", got, err)
	}
	got, err = RewriteShippedMarkdownFiles(content, files, roots, ranges, files)
	var ref *ReferenceError
	start := strings.Index(source, path)
	if got != nil || !errors.As(err, &ref) || ref.Reason != MarkdownNativeBoundary || ref.Offset != start || ref.End != start+len(path) {
		t.Fatalf("shipped Markdown = %q, %v; want boundary refusal at path offset %d", got, err, start)
	}
}

func TestFoldedAttachedQuotedPathUsesFullValueAndRawOffsets(t *testing.T) {
	const prefix = "skills/check/data.txt"
	const full = prefix + " other"
	const raw = prefix + "\r\nother"
	const opener = "Read préfixe`` \"./"
	roots := []string{"skills/check/"}
	for _, tc := range []struct {
		name, publication, tail, checkoutReason, shippedReason string
	}{
		{"absent", "absent", "", incompleteReference, incompleteReference},
		{"ignored", "ignored", "", incompleteReference, incompleteReference},
		{"published", "published", "", "", MarkdownNativeBoundary},
		{"joined-suffix", "published", "suffix", compoundReference, compoundReference},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := opener + raw + "\"" + tc.tail + " ``.\r\n"
			content := []byte(source)
			ranges := MarkdownFileRanges(content)
			files := map[string]string{prefix: prefix}
			declared := map[string]string{prefix: prefix}
			switch tc.publication {
			case "published":
				files[full], declared[full] = full, full
			case "ignored":
				files[full] = ""
			}
			check := func(got []byte, err error, reason string) {
				t.Helper()
				if reason == "" {
					if err != nil || string(got) != source {
						t.Fatalf("Markdown = %q, %v; want original bytes", got, err)
					}
					return
				}
				var ref *ReferenceError
				if got != nil || !errors.As(err, &ref) || ref.Reason != reason || ref.Offset != len(opener) || ref.End != len(opener)+len(raw) {
					t.Fatalf("Markdown = %q, %v; want %q at raw byte range [%d, %d), got %+v", got, err, reason, len(opener), len(opener)+len(raw), ref)
				}
			}
			got, err := RewriteMarkdownFiles(content, files, roots, ranges, declared)
			check(got, err, tc.checkoutReason)
			got, err = RewriteShippedMarkdownFiles(content, files, roots, ranges, declared)
			check(got, err, tc.shippedReason)
		})
	}
}

func TestBlockedMarkdownFileDestinationDoesNotFallThrough(t *testing.T) {
	const file = "skills/check/data.txt"
	const literal = file + "#literal"
	const blocked = "skills/check/a`b.txt"
	files := map[string]string{file: "pkg/" + file, literal: "", blocked: ""}
	for _, raw := range []string{literal, blocked, blocked + "#entry"} {
		ranges := []MarkdownRange{{End: len(raw), Kind: MarkdownDestination}}
		got, err := RewriteMarkdownFiles([]byte(raw), files, []string{"skills/check/"}, ranges, nil)
		var ref *ReferenceError
		if got != nil || !errors.As(err, &ref) || ref.Reason != incompleteReference {
			t.Errorf("destination %q: expected an owned-reference refusal, got %q, %v", raw, got, err)
		}
	}
}

func TestMarkdownDestinationBacktickFragmentLookup(t *testing.T) {
	const file = "skills/check/a`b.txt"
	const mapped = "plugins/demo/" + file
	files := map[string]string{file: mapped}
	// Roots include the skill tree so the owned-prefix refusal is reachable. The
	// backtick fallback must still precede it so R8 stays opaque without refusing.
	roots := []string{"skills/check/"}
	for _, tc := range []struct{ raw, want string }{
		{file + "#entry", mapped + "#entry"},               // R2: declared backtick file + fragment rebases, fragment preserved.
		{"https://host/`x`#frag", "https://host/`x`#frag"}, // R6: backtick URL + fragment stays opaque via the colon guard.
		{"`x`y", "`x`y"}, // R7: backtick, no fragment, undeclared stays opaque.
		{"skills/check/zzz`b.txt#entry", "skills/check/zzz`b.txt#entry"}, // R8: owned backtick path, pre-fragment undeclared, opaque with no refusal.
	} {
		ranges := []MarkdownRange{{End: len(tc.raw), Kind: MarkdownDestination}}
		got, err := RewriteMarkdownFiles([]byte(tc.raw), files, roots, ranges, nil)
		if err != nil || string(got) != tc.want {
			t.Errorf("destination %q: got %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
}

func TestNativePrefixAPIStillRebasesCrossSkillReferences(t *testing.T) {
	source := []byte("Run **`skills/b/run.sh`** and `.tessl/plugins/old/demo/skills/a/read.md`. Keep https://host/skills/a/read.md\n")
	got := RebasePackageReferences(source, SkillReferences{Identities: []string{"old/demo"}, Rebases: []SkillRebase{{SourceRoot: "skills/a", NativeRoot: ".agents/skills/a"}, {SourceRoot: "skills/b", NativeRoot: ".agents/skills/b"}}})
	if !strings.Contains(string(got), "**`.agents/skills/b/run.sh`**") || !strings.Contains(string(got), "`.agents/skills/a/read.md`") || !strings.Contains(string(got), "https://host/skills/a/read.md") {
		t.Fatalf("%s", got)
	}
}

func TestOwnedReferenceManualMigrationReasons(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{"**skills/check/run.sh**", `owned reference "skills/check/run.sh**" is in an unsupported context; the file requires manual migration`},
		{"skills/check/missing.sh", `owned reference "skills/check/missing.sh" is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration`},
	} {
		_, err := RewriteFiles([]byte(tc.source), map[string]string{"skills/check/run.sh": "plugins/demo/skills/check/run.sh"}, []string{"skills/check/"})
		if err == nil || err.Error() != tc.want {
			t.Fatalf("%q: error=%v; want %q", tc.source, err, tc.want)
		}
	}
}

func TestFirstOwnedReferenceFailureIsReported(t *testing.T) {
	source := "**skills/check/one.sh**\nskills/check/two.sh\nopen(\"skills/check/three.sh\")\n"
	want := `owned reference "skills/check/one.sh**" is in an unsupported context; the file requires manual migration`
	got, err := RewriteFiles([]byte(source), nil, []string{"skills/check/"})
	if err == nil || err.Error() != want || got != nil {
		t.Fatalf("rewrite=%q err=%v; want %s", got, err, want)
	}
}

func TestNonASCIIReferenceRootsRefuse(t *testing.T) {
	for _, tc := range []struct{ source, want string }{
		{"Read **é/check/missing.sh**.", `owned reference "é/check/missing.sh**." is in an unsupported context; the file requires manual migration`},
		{"Read `é/check/missing.sh`.", "owned reference \"é/check/missing.sh`.\" is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration"},
	} {
		got, err := RewriteFiles([]byte(tc.source), nil, []string{"é/check/"})
		if got != nil || err == nil || err.Error() != tc.want {
			t.Fatalf("%q: rewrite=%q err=%v; want %s", tc.source, got, err, tc.want)
		}
	}
}

func TestUnsupportedOwnedPositionsAndForeignURLs(t *testing.T) {
	files := map[string]string{"skills/check/run.sh": "plugins/demo/skills/check/run.sh"}
	roots := []string{"skills/check/", ".tessl/plugins/old/demo/", "rules/context.md", "hooks/start.sh"}
	for _, source := range []string{"**skills/check/run.sh**", "*skills/check/run.sh*", "path:skills/check/run.sh", "→skills/check/run.sh", `"see skills/check/run.sh"`, "echo x >skills/check/run.sh", "`rules/context.md`", "`hooks/start.sh`", "ROOT=.tessl/plugins/old/demo", "**.tessl/plugins/old/demo/skills/check/run.sh**"} {
		if _, err := RewriteFiles([]byte(source), files, roots); err == nil {
			t.Fatalf("accepted unsupported %s", source)
		}
	}
	for _, source := range []string{"https://host/skills/check/run.sh", "https://host/?file=skills/check/run.sh", "https://host/a'skills/check/run.sh", ".tessl/plugins/foreign/demo/skills/check/run.sh", "other/rules/context.md", "skills/checkmate/run.sh"} {
		got, err := RewriteFiles([]byte(source), files, roots)
		if err != nil || string(got) != source {
			t.Fatalf("foreign reference changed: %q %v", got, err)
		}
	}
}
