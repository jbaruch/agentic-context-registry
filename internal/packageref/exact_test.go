package packageref

import (
	"errors"
	"slices"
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
	source := "Run `skills/check/run.sh`.\n[helper](.tessl/plugins/old/demo/skills/check/run.sh)\nFILE=\"skills/check/run.sh\"\nhttps://example.test/skills/check/run.sh\nhttps://example.test/?file=skills/check/run.sh\n.tessl/plugins/foreign/demo/skills/check/run.sh\n"
	want := "Run `plugins/demo/skills/check/run.sh`.\n[helper](plugins/demo/skills/check/run.sh)\nFILE=\"plugins/demo/skills/check/run.sh\"\nhttps://example.test/skills/check/run.sh\nhttps://example.test/?file=skills/check/run.sh\n.tessl/plugins/foreign/demo/skills/check/run.sh\n"
	got, err := RewriteFiles([]byte(source), files, roots)
	if err != nil || string(got) != want {
		t.Fatalf("rewrite=%s %v", got, err)
	}
	if got, err := RewriteFiles([]byte("cat\vskills/check/run.sh\vsuffix"), files, roots); err != nil || string(got) != "cat\vplugins/demo/skills/check/run.sh\vsuffix" {
		t.Fatalf("legacy rewrite = %q, %v", got, err)
	}
	for _, invalid := range []string{`{"path":"skills/check/run.sh"}`, `open("skills/check/run.sh")`, "skills/check/run.sh$SUFFIX", "skills/check/$HELPER", "skills/check/missing.sh", "skills/check/../run.sh", ".tessl/plugins/old/demo/skills/check/", "**skills/check/run.sh**", "path:skills/check/run.sh"} {
		if _, err := RewriteFiles([]byte(invalid), files, roots); err == nil {
			t.Fatalf("accepted %s", invalid)
		}
	}
	// A real Unicode package path must refuse like an ASCII one.
	_, err = RewriteFiles([]byte("Read `é/check/missing.sh`."), nil, []string{"é/check/"})
	var ref *ReferenceError
	if !errors.As(err, &ref) || ref.Reason != incompleteReference {
		t.Fatalf("non-ASCII owned root: %v", err)
	}
}

func TestMarkdownDestinationFileLookup(t *testing.T) {
	const file = "skills/check/data.txt"
	const mapped = "plugins/demo/" + file
	const scheme = "mailto:archive/data.txt"
	const backtick = "skills/check/c`d.txt"
	const blockedBacktick = "skills/check/a`b.txt"
	files := map[string]string{
		file:              mapped,
		file + "#literal": "plugins/demo/skills/check/literal-target.txt",
		file + "#blocked": "",
		scheme:            "plugins/demo/" + scheme,
		backtick:          "plugins/demo/" + backtick,
		blockedBacktick:   "",
	}
	for _, tc := range []struct {
		raw, want string
		refused   bool
	}{
		{file + "#literal", files[file+"#literal"], false},
		{file + "#entry%20one#tail", mapped + "#entry%20one#tail", false},
		{scheme + "#entry", scheme + "#entry", false},
		{backtick + "#entry", "plugins/demo/" + backtick + "#entry", false},
		{"skills/check/zzz`b.txt#entry", "skills/check/zzz`b.txt#entry", false},
		{file + "#blocked", "", true},
		{blockedBacktick + "#entry", "", true},
	} {
		ranges := []MarkdownRange{{End: len(tc.raw), Kind: MarkdownDestination}}
		got, err := RewriteMarkdownFiles([]byte(tc.raw), files, []string{"skills/check/"}, ranges, nil)
		var ref *ReferenceError
		if tc.refused {
			if got != nil || !errors.As(err, &ref) || ref.Reason != incompleteReference {
				t.Errorf("destination %q: expected an owned-reference refusal, got %q, %v", tc.raw, got, err)
			}
		} else if err != nil || string(got) != tc.want {
			t.Errorf("destination %q: got %q, %v; want %q", tc.raw, got, err, tc.want)
		}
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
			got, _, err = RewriteShippedMarkdownFiles(content, files, roots, ranges, declared)
			check(got, err, tc.shippedReason)
		})
	}
}

func TestFoldedAttachmentPreservesFirstOperandAndRewritesLaterFiles(t *testing.T) {
	const first = "plugins/orbit/skills/check/first.txt"
	const local = "skills/check/data.txt"
	const canonical = "plugins/orbit/skills/check/data.txt"
	const native = ".codex/skills/check/data.txt"
	const mounted = ".tessl/plugins/upstream/orbit/skills/check/extra.txt"
	const canonicalExtra = "plugins/orbit/skills/check/extra.txt"
	const nativeExtra = ".codex/skills/check/extra.txt"
	const opener = "Read préfixe`` \"" + first + "\""
	const separator = "\t\""
	const closer = "\" ``.\r\n"
	files := map[string]string{first: first, local: canonical, canonical: canonical, mounted: canonicalExtra}
	roots := []string{"skills/check/", "plugins/orbit/skills/check/", ".tessl/plugins/upstream/orbit/"}
	refs := SkillReferences{Rebases: []SkillRebase{{SourceRoot: "plugins/orbit/skills/check", NativeRoot: ".codex/skills/check"}}}
	const fold = "\r\n"
	input := []byte(opener + fold + local + separator + mounted + closer)
	got, err := RewriteMarkdownFiles(input, files, roots, MarkdownFileRanges(input), files)
	if want := opener + fold + canonical + separator + canonicalExtra + closer; err != nil || string(got) != want {
		t.Fatalf("checkout Markdown = %q, %v; want %q", got, err, want)
	}
	if rendered, want := RebaseMarkdownReferences(got, refs), opener+fold+native+separator+nativeExtra+closer; string(rendered) != want {
		t.Fatalf("native Markdown = %q; want %q", rendered, want)
	}
}

func TestFoldedUnsupportedOperandsRefuseAtRawOffsets(t *testing.T) {
	const local = "skills/check/data.txt"
	const canonical = "plugins/orbit/" + local
	const mount = tesslInstalledRoot + "upstream/orbit/"
	const rule = "rules/context.md"
	files := map[string]string{local: canonical, mount + local: canonical}
	declared := map[string]string{local: canonical, mount + local: canonical, rule: "plugins/orbit/" + rule}
	roots := []string{"skills/check/", "rules/", mount}
	for _, tc := range []struct{ name, before, path, after, reason string }{
		{"non-skill-later", "Read prefix``cat\r\n", rule, "``.\r\n", compoundReference},
		{"unattached-leading-path", "Read ``", local, "\r\nextra``.\r\n", compoundReference},
		{"later-dot-missing-lf", "Read prefix``cat\n", "./skills/check/missing.txt", "``.\n", incompleteReference},
		{"later-dot-joined-suffix", "Read prefix``cat\r\n\"", "./" + local, "\"suffix``.\r\n", compoundReference},
		{"later-dot-single-literal-backslash", "Read prefix``cat\n'\\", "./" + local, "'``.\n", compoundReference},
		{"later-dot-single-inner-assignment", "Read prefix``cat\n'NAME=", "./" + local, "'``.\n", compoundReference},
		{"later-dot-single-after-empty-quote-with-suffix", "Read prefix``cat\n\"\"'", "./" + local, "'suffix``.\n", compoundReference},
		{"later-legacy-unmatched-quote", "Read préfixe``cat\r\n", mount + local, "'``.\r\n", compoundReference},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := []byte(tc.before + tc.path + tc.after)
			got, evidence, err := RewriteShippedMarkdownFiles(content, files, roots, MarkdownFileRanges(content), declared)
			var ref *ReferenceError
			if got != nil || evidence != nil || !errors.As(err, &ref) || ref.Reason != tc.reason || ref.Offset != len(tc.before) || ref.End != len(tc.before)+len(tc.path) {
				t.Fatalf("Markdown = %q, %v; want %q at raw byte range [%d, %d), got %+v", got, err, tc.reason, len(tc.before), len(tc.before)+len(tc.path), ref)
			}
		})
	}
}

func TestLaterDotOperandsRebaseWithoutChangingForeignMarkdown(t *testing.T) {
	const local = "skills/check/data.txt"
	const canonical = "plugins/orbit/" + local
	const native = ".codex/skills/check/data.txt"
	const before = "Read prefix``cat\r\n"
	const after = " ./skills/foreign/data.txt https://example.test/./" + local + "``.\r\n" +
		"Read [foreign](<./skills/foreign/data.txt#entry>).\r\n"
	input := []byte(before + "./" + local + " './" + canonical + "' \"\"'./" + canonical + "'" + " \"" + canonical + "\"''" + after)
	files := map[string]string{local: canonical, canonical: canonical}
	roots := []string{"skills/check/", "plugins/orbit/skills/check/"}
	refs := SkillReferences{Rebases: []SkillRebase{{SourceRoot: "plugins/orbit/skills/check", NativeRoot: ".codex/skills/check"}}}
	got, _, err := RewriteShippedMarkdownFiles(input, files, roots, MarkdownFileRanges(input), files)
	if want := before + canonical + " '" + canonical + "' \"\"'" + canonical + "'" + " \"" + canonical + "\"''" + after; err != nil || string(got) != want {
		t.Fatalf("checkout Markdown = %q, %v; want %q", got, err, want)
	}
	if rendered, want := RebaseMarkdownReferences(got, refs), before+native+" '"+native+"' \"\"'"+native+"'"+" \""+native+"\"''"+after; string(rendered) != want {
		t.Fatalf("native Markdown = %q; want %q", rendered, want)
	}
}

func TestShippedFallbackEvidenceTracksExactSourceAndOutputSpans(t *testing.T) {
	const local = "skills/check/data.txt"
	const canonical = "plugins/orbit/" + local
	const legacy = tesslInstalledRoot + "upstream/orbit/" + local
	const before = "Read préfixe``cat\r\n\"\""
	const between = "'' --file='"
	const after = "'``.\r\n"
	// The same destination occurs four times. Find each span by construction,
	// including the unchanged operand and the ordinary fallback outside code.
	operands := []string{"./" + local, canonical, legacy, local}
	separators := []string{before, between, "' '", after + "Path: "}
	var input, want strings.Builder
	var expected []FileOperand
	for i, raw := range operands {
		input.WriteString(separators[i])
		want.WriteString(separators[i])
		expected = append(expected, FileOperand{input.Len(), input.Len() + len(raw), want.Len(), want.Len() + len(canonical), canonical})
		input.WriteString(raw)
		want.WriteString(canonical)
	}
	data := []byte(input.String())
	files := map[string]string{local: canonical, canonical: canonical, legacy: canonical}
	roots := []string{"skills/check/", "plugins/orbit/skills/check/", tesslInstalledRoot + "upstream/orbit/"}
	got, evidence, err := RewriteShippedMarkdownFiles(data, files, roots, MarkdownFileRanges(data), files)
	if err != nil || string(got) != want.String() || !slices.Equal(evidence, expected) {
		t.Fatalf("got %q, evidence %+v, err %v; want %q and %+v", got, evidence, err, want.String(), expected)
	}
}
