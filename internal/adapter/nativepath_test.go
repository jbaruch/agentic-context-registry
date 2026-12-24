package adapter

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestNativeNameCollidesAcrossSchemes(t *testing.T) {
	t.Parallel()

	github, err := NativeArtifactName("github:example/orphan", "review-change")
	if err != nil {
		t.Fatal(err)
	}
	vendor, err := NativeArtifactName("vendor:example/orphan", "review-change")
	if err != nil {
		t.Fatal(err)
	}
	if github != vendor || github != "acr__example__orphan__review-change" {
		t.Fatalf("native names = %q and %q, want one cross-scheme identity", github, vendor)
	}
}

func TestSelectedNativeNameDoesNotCollideWithBareRepository(t *testing.T) {
	t.Parallel()

	for source, want := range map[string]string{
		"github:example/repo#alpha":  "acr___example__repo__alpha__guide",
		"github:example/repo__alpha": "acr__example__repo__alpha__guide",
	} {
		if name, err := NativeArtifactName(source, "guide"); err != nil || name != want {
			t.Errorf("NativeArtifactName(%q) = %q, %v; want %q", source, name, err, want)
		}
	}
}

func TestSelectedNativeDirectoryLengthLimit(t *testing.T) {
	t.Parallel()

	const source = "github:example/repo#alpha"
	const stem = "acr___example__repo__alpha__"
	for _, size := range []int{255, 256} {
		id := strings.Repeat("x", size-len(stem))
		want := stem + id
		if size == 256 {
			want = fmt.Sprintf("acr____%x", sha256.Sum256([]byte(source+"\x00"+id)))
		}
		name, err := NativeArtifactName(source, id)
		if err != nil || name != want {
			t.Errorf("%d-byte directory: got %q, %v; want %q", size, name, err, want)
		}
	}
	id := strings.Repeat("x", 256)
	if name, err := NativeArtifactName("github:example/repo", id); err != nil || name != "acr__example__repo__"+id {
		t.Fatalf("bare repository mapping changed: %q, %v", name, err)
	}
}

func TestNativeNPMNameLength(t *testing.T) {
	t.Parallel()

	owner, repository := strings.Repeat("a", 100), strings.Repeat("b", 110)
	source := "npm:" + owner + "/" + repository
	artifact := strings.Repeat("c", 29)
	want := "acr____npm__" + owner + "__" + repository + "__" + artifact
	if name, err := NativeArtifactName(source, artifact); err != nil || name != want || len(name) != 255 {
		t.Fatalf("native name at the limit = %q (%d bytes), error %v", name, len(name), err)
	}
	name, err := NativeArtifactName(source, artifact+"a")
	if err != nil || name == "" || len(name) > 255 {
		t.Fatalf("bounded native name = %q (%d bytes), error %v", name, len(name), err)
	}
	for _, input := range [][2]string{{source, artifact + "b"}, {source + "c", artifact + "a"}} {
		if other, err := NativeArtifactName(input[0], input[1]); err != nil || other == name || other == "" || len(other) > 255 {
			t.Fatalf("different npm identity produced %q and %v, want a distinct bounded name from %q", other, err, name)
		}
	}
}

const (
	rebaseSourceRoot = "skills/review-change"
	rebaseNativeRoot = ".codex/skills/acr__example__all-agents__review-change"
	rebaseIdentity   = "legacy-workspace/review-plugin"
)

func reviewChangeReferences() SkillReferences {
	return SkillReferences{
		Rebases:    []SkillRebase{{SourceRoot: rebaseSourceRoot, NativeRoot: rebaseNativeRoot}},
		Identities: []string{rebaseIdentity},
	}
}

// TestRebaseSkillReferencesKeepsTheTwoRootEntryPoint holds the exported
// signature an adapter built against boundary version 1 compiles against.
// Changing it is a package compatibility break the boundary constant would
// have to carry, so the original call keeps working and the whole-package
// form is a separate name.
func TestRebaseSkillReferencesKeepsTheTwoRootEntryPoint(t *testing.T) {
	t.Parallel()

	content := []byte("Run `skills/review-change/scripts/check.sh`. Keep `docs/check.sh`.\n")
	got := RebaseSkillReferences(content, rebaseSourceRoot, rebaseNativeRoot)
	want := "Run `.codex/skills/acr__example__all-agents__review-change/scripts/check.sh`. Keep `docs/check.sh`.\n"
	if string(got) != want {
		t.Fatalf("rebased skill = %q, want %q", got, want)
	}
	if trailing := RebaseSkillReferences(content, rebaseSourceRoot+"/", rebaseNativeRoot+"/"); string(trailing) != want {
		t.Fatalf("rebased with trailing separators = %q, want %q", trailing, want)
	}
	// The two-root form carries no identity, so it never rewrites a legacy
	// Tessl path — the caller could not have supplied the evidence.
	legacy := []byte(".tessl/plugins/" + rebaseIdentity + "/skills/review-change/scripts/check.sh")
	if got := RebaseSkillReferences(legacy, rebaseSourceRoot, rebaseNativeRoot); string(got) != string(legacy) {
		t.Fatalf("two-root form rewrote a legacy path = %q, want %q", got, legacy)
	}
}

// TestRebaseSkillReferenceBoundaries states, case by case, which references
// address this package's installed tree and which do not.
//
// Issue #92 round 1: the first fix decided by the single byte in front of a
// match, which rewrote a URL query value, a filename with a punctuation or
// non-ASCII prefix, and — through an identity reader that accepted any two
// slash-separated runs — a quote and a newline between two program literals.
// A reference is a whole token now, and a legacy Tessl path is this package's
// only when it names an identity the package is evidenced to own.
//
// Issue #92 round 5: the first interior position of a quoted argument may
// begin a reference, and the round-4 scanner read that eligibility as being
// outside the argument, so a quote written there opened a second argument and
// the first one's interior rebased. The two questions are separate now — the
// argument is active from its first interior byte, and only a supported
// reference at that byte is rewritten.
func TestRebaseSkillReferenceBoundaries(t *testing.T) {
	t.Parallel()

	rebased := rebaseNativeRoot + "/scripts/check.sh"
	legacy := ".tessl/plugins/" + rebaseIdentity + "/skills/review-change/scripts/check.sh"
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "package root at content start", in: "skills/review-change/scripts/check.sh", want: rebased},
		{name: "package root after a delimiter", in: "Run `skills/review-change/scripts/check.sh` now", want: "Run `" + rebased + "` now"},
		{name: "package root twice on one line", in: "skills/review-change/a and skills/review-change/b", want: rebaseNativeRoot + "/a and " + rebaseNativeRoot + "/b"},
		{name: "markdown destination", in: "[check](skills/review-change/scripts/check.sh)", want: "[check](" + rebased + ")"},
		{name: "bracket that opens a token", in: "See (skills/review-change/scripts/check.sh)", want: "See (" + rebased + ")"},
		{name: "quoted argument that is the reference", in: "\"skills/review-change/scripts/check.sh\"", want: "\"" + rebased + "\""},
		{name: "single-quoted argument that is the reference", in: "'skills/review-change/scripts/check.sh'", want: "'" + rebased + "'"},
		{name: "argument of a backquoted command", in: "`python3 skills/review-change/scripts/check.sh --info`", want: "`python3 " + rebased + " --info`"},
		{name: "unmatched quote opens no argument", in: "\"archive and skills/review-change/scripts/check.sh", want: "\"archive and " + rebased},
		{name: "nested opening brackets", in: "[(skills/review-change/scripts/check.sh)]", want: "[(" + rebased + ")]"},
		{name: "escaped leading punctuation", in: "\\" + legacy, want: "\\" + rebased},
		{name: "option assignment", in: "--helper=skills/review-change/scripts/check.sh", want: "--helper=" + rebased},
		{name: "short option assignment", in: "-h=skills/review-change/scripts/check.sh", want: "-h=" + rebased},
		{name: "environment assignment", in: "HELPER=skills/review-change/scripts/check.sh", want: "HELPER=" + rebased},
		{name: "quoted environment assignment", in: "HELPER=\"skills/review-change/scripts/check.sh\"", want: "HELPER=\"" + rebased + "\""},
		{name: "single-quoted environment assignment", in: "HELPER='skills/review-change/scripts/check.sh'", want: "HELPER='" + rebased + "'"},
		{name: "quoted option assignment", in: "cat --file=\"skills/review-change/scripts/check.sh\"", want: "cat --file=\"" + rebased + "\""},
		{name: "markdown label wrapped onto a second line", in: "[helper\nlabel](skills/review-change/scripts/check.sh)", want: "[helper\nlabel](" + rebased + ")"},
		{name: "reference at the first interior position", in: "\"skills/review-change/scripts/check.sh --leading\"", want: "\"" + rebased + " --leading\""},
		{name: "reference at the first interior position of an assignment value", in: "HELPER=\"skills/review-change/scripts/check.sh --leading\"", want: "HELPER=\"" + rebased + " --leading\""},
		{name: "own legacy identity", in: legacy, want: rebased},
		{
			name: "reference after an argument that ends in whitespace",
			in:   "sh skills/review-change/scripts/check.sh \"label \"\nsh skills/review-change/scripts/check.sh \"last\"",
			want: "sh " + rebased + " \"label \"\nsh " + rebased + " \"last\"",
		},
		{
			name: "reference after a single-quoted argument that ends in whitespace",
			in:   "sh skills/review-change/scripts/check.sh 'label '\nsh skills/review-change/scripts/check.sh 'last'",
			want: "sh " + rebased + " 'label '\nsh " + rebased + " 'last'",
		},
		{
			name: "reference on the same line as an argument that ends in whitespace",
			in:   "printf \"%s\" \"archive \" ; sh skills/review-change/scripts/check.sh ; printf \"%s\" \"tail\"",
			want: "printf \"%s\" \"archive \" ; sh " + rebased + " ; printf \"%s\" \"tail\"",
		},
		{
			name: "reference after an assignment value that ends in whitespace",
			in:   "LABEL=\"tag \" ; sh skills/review-change/scripts/check.sh \"$LABEL\"",
			want: "LABEL=\"tag \" ; sh " + rebased + " \"$LABEL\"",
		},
		{name: "empty argument before a reference", in: "sh \"\"skills/review-change/scripts/check.sh", want: "sh \"\"" + rebased},
		{name: "empty argument before a reference and a further argument", in: "sh \"\"skills/review-change/scripts/check.sh \"label\"", want: "sh \"\"" + rebased + " \"label\""},
		{name: "quoted reference carrying a suffix", in: "\"skills/review-change/scripts/check.sh\".bak", want: "\"" + rebased + "\".bak"},

		{name: "opaque word concatenated onto a quoted argument", in: "\"archive \"skills/review-change/scripts/check.sh", want: "\"archive \"skills/review-change/scripts/check.sh"},
		{name: "opaque word concatenated onto a single-quoted argument", in: "'archive 'skills/review-change/scripts/check.sh", want: "'archive 'skills/review-change/scripts/check.sh"},
		{name: "opaque word concatenated onto an assignment value", in: "LABEL=\"archive \"skills/review-change/scripts/check.sh", want: "LABEL=\"archive \"skills/review-change/scripts/check.sh"},

		{name: "another identity with the same skill path", in: ".tessl/plugins/other-workspace/other-plugin/skills/review-change/scripts/check.sh", want: ".tessl/plugins/other-workspace/other-plugin/skills/review-change/scripts/check.sh"},
		{name: "another identity with another skill path", in: ".tessl/plugins/other-workspace/other-plugin/skills/other/check.sh", want: ".tessl/plugins/other-workspace/other-plugin/skills/other/check.sh"},
		{name: "url path segment", in: "https://example.com/skills/review-change/scripts/check.sh", want: "https://example.com/skills/review-change/scripts/check.sh"},
		{name: "parenthesis inside a url path", in: "https://example.com/(skills/review-change/scripts/check.sh)", want: "https://example.com/(skills/review-change/scripts/check.sh)"},
		{name: "bracket inside a url query", in: "https://example.com/?next=[skills/review-change/scripts/check.sh]", want: "https://example.com/?next=[skills/review-change/scripts/check.sh]"},
		{name: "parenthesis inside a filename", in: "archive(skills/review-change/scripts/check.sh)", want: "archive(skills/review-change/scripts/check.sh)"},
		{name: "label close inside a filename", in: "archive](skills/review-change/scripts/check.sh)", want: "archive](skills/review-change/scripts/check.sh)"},
		{name: "label close inside a url", in: "https://example.com/a](skills/review-change/scripts/check.sh)", want: "https://example.com/a](skills/review-change/scripts/check.sh)"},
		{name: "apostrophe inside a url", in: "https://example.com/a'skills/review-change/scripts/check.sh", want: "https://example.com/a'skills/review-change/scripts/check.sh"},
		{name: "apostrophe inside a filename", in: "archive'skills/review-change/scripts/check.sh", want: "archive'skills/review-change/scripts/check.sh"},
		{name: "double quote inside a filename", in: "archive\"skills/review-change/scripts/check.sh", want: "archive\"skills/review-change/scripts/check.sh"},
		{name: "whitespace inside a quoted argument", in: "\"archive\n skills/review-change/scripts/check.sh\"", want: "\"archive\n skills/review-change/scripts/check.sh\""},
		{name: "whitespace inside a single-quoted argument", in: "'archive skills/review-change/scripts/check.sh'", want: "'archive skills/review-change/scripts/check.sh'"},
		{name: "single quotes inside a double-quoted argument", in: "\"archive 'nested' skills/review-change/scripts/check.sh\"", want: "\"archive 'nested' skills/review-change/scripts/check.sh\""},
		{name: "double quotes inside a single-quoted argument", in: "'archive \"nested\" skills/review-change/scripts/check.sh'", want: "'archive \"nested\" skills/review-change/scripts/check.sh'"},
		{name: "escaped quote inside a quoted argument", in: "\"archive \\\" skills/review-change/scripts/check.sh\"", want: "\"archive \\\" skills/review-change/scripts/check.sh\""},
		{name: "quoted assignment value that is not the reference", in: "HELPER=\"archive skills/review-change/scripts/check.sh\"", want: "HELPER=\"archive skills/review-change/scripts/check.sh\""},
		{name: "single quote at the first interior position", in: "\"'archive' skills/review-change/scripts/check.sh\"", want: "\"'archive' skills/review-change/scripts/check.sh\""},
		{name: "double quote at the first interior position", in: "'\"archive\" skills/review-change/scripts/check.sh'", want: "'\"archive\" skills/review-change/scripts/check.sh'"},
		{name: "quote at the first interior position of an assignment value", in: "LABEL=\"'archive' skills/review-change/scripts/check.sh\"", want: "LABEL=\"'archive' skills/review-change/scripts/check.sh\""},
		{name: "quoted path at the first interior position", in: "\"'skills/review-change/scripts/check.sh' archive\"", want: "\"'skills/review-change/scripts/check.sh' archive\""},
		{name: "markdown label opened inside a word", in: "note[label](skills/review-change/scripts/check.sh)", want: "note[label](skills/review-change/scripts/check.sh)"},
		{name: "markdown label from a previous line", in: "[label]\narchive](skills/review-change/scripts/check.sh)", want: "[label]\narchive](skills/review-change/scripts/check.sh)"},
		{name: "markdown label across a blank line", in: "[label\n\narchive](skills/review-change/scripts/check.sh)", want: "[label\n\narchive](skills/review-change/scripts/check.sh)"},
		{name: "brace inside a filename", in: "archive{skills/review-change/scripts/check.sh}", want: "archive{skills/review-change/scripts/check.sh}"},
		{name: "angle bracket inside a filename", in: "archive<skills/review-change/scripts/check.sh>", want: "archive<skills/review-change/scripts/check.sh>"},
		{name: "url query value", in: "https://example.com/?next=skills/review-change/scripts/check.sh", want: "https://example.com/?next=skills/review-change/scripts/check.sh"},
		{name: "url fragment", in: "https://example.com/archive#skills/review-change/scripts/check.sh", want: "https://example.com/archive#skills/review-change/scripts/check.sh"},
		{name: "punctuation filename prefix", in: "archive#skills/review-change/scripts/check.sh", want: "archive#skills/review-change/scripts/check.sh"},
		{name: "non-ASCII filename prefix", in: "caf\u00e9skills/review-change/scripts/check.sh", want: "caf\u00e9skills/review-change/scripts/check.sh"},
		{name: "interior directory segment", in: "vendor/skills/review-change/scripts/check.sh", want: "vendor/skills/review-change/scripts/check.sh"},
		{name: "longer leading directory name", in: "myskills/review-change/scripts/check.sh", want: "myskills/review-change/scripts/check.sh"},
		{name: "sibling directory name", in: "skills/review-change-archive/scripts/check.sh", want: "skills/review-change-archive/scripts/check.sh"},
		{name: "absolute path", in: "/home/user/skills/review-change/scripts/check.sh", want: "/home/user/skills/review-change/scripts/check.sh"},
		{name: "explicit relative path", in: "./skills/review-change/scripts/check.sh", want: "./skills/review-change/scripts/check.sh"},
		{name: "identity missing the package segment", in: ".tessl/plugins/legacy-workspace/skills/review-change/scripts/check.sh", want: ".tessl/plugins/legacy-workspace/skills/review-change/scripts/check.sh"},
		{name: "whitespace inside the identity", in: ".tessl/plugins/legacy-workspace bad/review-plugin/skills/review-change/scripts/check.sh", want: ".tessl/plugins/legacy-workspace bad/review-plugin/skills/review-change/scripts/check.sh"},
		{
			name: "adjacent program literals",
			in:   "mount = (\".tessl/plugins/legacy-workspace/review-plugin\"\n         \"/skills/review-change/scripts/check.sh\")",
			want: "mount = (\".tessl/plugins/legacy-workspace/review-plugin\"\n         \"/skills/review-change/scripts/check.sh\")",
		},
		{
			name: "prose between identity slashes",
			in:   ".tessl/plugins/\nKEEP THIS PROSE\n/review-plugin/skills/review-change/scripts/check.sh",
			want: ".tessl/plugins/\nKEEP THIS PROSE\n/review-plugin/skills/review-change/scripts/check.sh",
		},
		{name: "skill root without a trailing separator", in: "skills/review-change", want: "skills/review-change"},
		{name: "unrelated content", in: "docs/check.sh and skills/other/check.sh", want: "docs/check.sh and skills/other/check.sh"},
	}
	for _, testCase := range cases {
		testCase := testCase
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			got := RebasePackageReferences([]byte(testCase.in), reviewChangeReferences())
			if string(got) != testCase.want {
				t.Fatalf("rebased %q = %q, want %q", testCase.in, got, testCase.want)
			}
		})
	}
}

func TestPackageSkillReferencesOrderNestedTreesFirst(t *testing.T) {
	t.Parallel()

	pkg := Package{
		Source: "github:example/nested",
		Manifest: manifest.Manifest{
			Name:   "example/nested",
			Source: manifest.Source{TesslIdentity: "legacy/nested-plugin"},
			Artifacts: manifest.Artifacts{Skills: []manifest.SkillArtifact{
				{ID: "outer", Path: "skills/outer"},
				{ID: "inner", Path: "skills/outer/inner"},
			}},
		},
	}
	references, err := PackageSkillReferences(pkg, ".claude/skills")
	if err != nil {
		t.Fatal(err)
	}
	want := SkillReferences{
		Rebases: []SkillRebase{
			{SourceRoot: "skills/outer/inner", NativeRoot: ".claude/skills/acr__example__nested__inner"},
			{SourceRoot: "skills/outer", NativeRoot: ".claude/skills/acr__example__nested__outer"},
		},
		Identities: []string{"legacy/nested-plugin", "example/nested"},
	}
	if !reflect.DeepEqual(references, want) {
		t.Fatalf("references = %#v, want %#v", references, want)
	}

	content := []byte("skills/outer/inner/run.sh and skills/outer/run.sh and .tessl/plugins/example/nested/skills/outer/run.sh")
	got := string(RebasePackageReferences(content, references))
	wantContent := ".claude/skills/acr__example__nested__inner/run.sh and .claude/skills/acr__example__nested__outer/run.sh" +
		" and .claude/skills/acr__example__nested__outer/run.sh"
	if got != wantContent {
		t.Fatalf("rebased nested trees = %q, want %q", got, wantContent)
	}
}

// TestPackageSkillReferencesWithoutARecordedIdentity covers a package
// published before migration recorded the identity, or renamed away from it:
// its own package-root references still rebase, and a legacy path it can no
// longer prove it owns keeps its bytes.
func TestPackageSkillReferencesWithoutARecordedIdentity(t *testing.T) {
	t.Parallel()

	pkg := Package{
		Source: "github:example/renamed",
		Manifest: manifest.Manifest{
			Name:      "example/renamed",
			Artifacts: manifest.Artifacts{Skills: []manifest.SkillArtifact{{ID: "advocate", Path: "skills/advocate"}}},
		},
	}
	references, err := PackageSkillReferences(pkg, ".claude/skills")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(references.Identities, []string{"example/renamed"}) {
		t.Fatalf("identities = %#v, want the package name alone", references.Identities)
	}
	content := []byte("skills/advocate/run.sh and .tessl/plugins/legacy/advocate-plugin/skills/advocate/run.sh")
	got := string(RebasePackageReferences(content, references))
	want := ".claude/skills/acr__example__renamed__advocate/run.sh and .tessl/plugins/legacy/advocate-plugin/skills/advocate/run.sh"
	if got != want {
		t.Fatalf("rebased = %q, want %q", got, want)
	}
}

// The published blog-writer tone guide places its path at the start of an
// emphasized code span. Hold complete content, including punctuation and
// surrounding prose, for both supported source forms.
func TestRebaseEmphasizedCodeReferences(t *testing.T) {
	t.Parallel()
	const source = "skills/blog-writer/references/ai-anti-patterns.md"
	const native = ".claude/skills/acr__jbaruch__blog-writer__blog-writer/references/ai-anti-patterns.md"
	references := SkillReferences{
		Rebases:    []SkillRebase{{SourceRoot: "skills/blog-writer", NativeRoot: ".claude/skills/acr__jbaruch__blog-writer__blog-writer"}},
		Identities: []string{"jbaruch/blog-writer"},
	}
	for _, form := range []string{source, ".tessl/plugins/jbaruch/blog-writer/" + source} {
		for _, emphasis := range []string{"*", "**", "***", "_", "__", "___"} {
			for _, code := range []string{"`", "``"} {
				in := "## Anti-Patterns: What to Never Do\n\n" + emphasis + code + form + code + " is the list." + emphasis + " It names every pattern, with symptoms,\nexamples, structural variants, and alternatives.\n"
				want := "## Anti-Patterns: What to Never Do\n\n" + emphasis + code + native + code + " is the list." + emphasis + " It names every pattern, with symptoms,\nexamples, structural variants, and alternatives.\n"
				if got := string(RebasePackageReferences([]byte(in), references)); got != want {
					t.Errorf("rebased %q = %q, want %q", in, got, want)
				}
			}
			// Emphasis may surround just the code span, or start after prose
			// and an opening bracket; neither changes the path it names.
			in := "Read (" + emphasis + "`" + form + "`" + emphasis + "), then continue.\n"
			want := "Read (" + emphasis + "`" + native + "`" + emphasis + "), then continue.\n"
			if got := string(RebasePackageReferences([]byte(in), references)); got != want {
				t.Errorf("rebased %q = %q, want %q", in, got, want)
			}
		}
		// The code span still supports commands, escapes and assignment
		// prefixes without changing the shell syntax around the reference.
		in := "**`cat --file=\"" + form + "\"`** and _`HELPER=" + form + "`_ and *`\\" + form + "`*\n"
		want := "**`cat --file=\"" + native + "\"`** and _`HELPER=" + native + "`_ and *`\\" + native + "`*\n"
		if got := string(RebasePackageReferences([]byte(in), references)); got != want {
			t.Errorf("rebased %q = %q, want %q", in, got, want)
		}
		in = "Read—`" + form + "`.\n"
		want = "Read—`" + native + "`.\n"
		if got := string(RebaseMarkdownReferences([]byte(in), references)); got != want {
			t.Errorf("Markdown rebased %q = %q, want %q", in, got, want)
		}
		for _, lookalike := range []string{
			"~~`" + form + "`~~",
			"~`" + form + "`~",
			"##`" + form + "`##",
			"#`" + form + "`#",
			"archive**`" + form + "`**",
			"café__`" + form + "`__",
			"https://example.test/**`" + form + "`**",
			"https://example.test/?next=__`" + form + "`__",
			"\"archive **`" + form + "`**\"",
			"'archive __`" + form + "`__'",
			"\"**`" + form + "`** archive\"",
			"LABEL=\"**`" + form + "`** archive\"",
			"\"archive \\\" **`" + form + "`**\"",
			"\"'archive' **`" + form + "`**\"",
			"\\**`" + form + "`**",
			"*" + form,
			"__" + form,
			"**\"" + form + "\"**",
			"**`vendor/" + form + "`**",
			"**`.tessl/plugins/other/blog-writer/" + source + "`**",
			"**`skills/blog-writer-archive/references/ai-anti-patterns.md`**",
		} {
			in := "Keep " + lookalike + ".\n"
			if got := string(RebasePackageReferences([]byte(in), references)); got != in {
				t.Errorf("changed protected content %q to %q", in, got)
			}
			if got := string(RebaseMarkdownReferences([]byte(in), references)); got != in {
				t.Errorf("Markdown changed protected content %q to %q", in, got)
			}
		}
	}
}

func TestSkillsSHNativeFilename(t *testing.T) {
	const prefix = "acr____skills-sh__"
	const suffix = ".md"
	source := "skills-sh:acme/" + strings.Repeat("r", 240) + "#show-me"
	name, err := NativeArtifactFilename(source, "show-me", suffix)
	want := fmt.Sprintf("%s%x%s", prefix, sha256.Sum256([]byte(source+"\x00show-me")), suffix)
	if name != want || err != nil || len(name) > 255 {
		t.Fatalf("compact name = %q, %v", name, err)
	}
	if _, err := NativeArtifactName("skills-sh:acme/repo", "show-me"); err == nil {
		t.Fatal("unselected skill got a native path")
	}
}

func TestHookSignatureRejectsForeignContent(t *testing.T) {
	owner := OwnerRef{Source: "github:example/pkg", ArtifactID: "start", Kind: ArtifactHook, SourcePath: "hooks/start.sh", Event: manifest.HookSessionStart}
	entry := ConfigEntry{AdapterID: "cursor", Owner: owner}
	const target = ".cursor/hooks/acr__example__pkg__start/start.sh"
	encode := func(command string) []byte {
		t.Helper()
		value, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	command := TranslatedHookCommand(".cursor/hooks/acr-hook.py", "cursor", owner.Event, target, []string{"original"})
	current := encode(command)
	for _, edited := range []string{
		"echo " + target,
		strings.Replace(command, " original", "; echo project", 1),
		strings.Replace(command, " original", " $(project)", 1),
		strings.ReplaceAll(command, target, ".cursor/hooks/acr__example__pkg__start/../project.sh"),
		strings.ReplaceAll(command, target, ".cursor/hooks/acr__example__other__start/start.sh"),
		command + "\necho project",
	} {
		if matched, _ := MatchesHookSignature(entry, current, encode(edited)); matched {
			t.Errorf("adopted edited command %q", edited)
		}
	}
}

func TestHookSignatureRequiresStringArguments(t *testing.T) {
	entry := ConfigEntry{AdapterID: "claude-code", Owner: OwnerRef{Source: "github:example/pkg", ArtifactID: "start", Kind: ArtifactHook, SourcePath: "hooks/start.sh"}}
	const target = ".claude/hooks/acr__example__pkg__start/start.sh"
	const marker = " -I $runtime codex pre-tool-use '"
	for _, arg := range []string{"null", "1", "false", "{}", "[]"} {
		old := []byte(`{"hooks":[{"type":"command","command":"${CLAUDE_PROJECT_DIR}/` + target + `","args":[` + arg + `]}]}`)
		if matched, err := MatchesHookSignature(entry, nil, old); matched || err == nil {
			t.Errorf("Claude accepted %s", arg)
		}
		payload := base64.StdEncoding.EncodeToString([]byte(`["` + target + `",` + arg + `]`))
		if matchesWindowsPayload(marker+"current'", marker+payload+"'", target, ShellJoin("", []string{""})) {
			t.Errorf("Windows accepted %s", arg)
		}
	}
}

func TestHookSignatureStripsOnlyTheRenderedToolMatcher(t *testing.T) {
	const target = ".claude/hooks/acr__example__pkg__guard/guard.sh"
	group := func(matcher string) []byte {
		return []byte(`{` + matcher + `"hooks":[{"type":"command","command":"${CLAUDE_PROJECT_DIR}/` + target + `","args":[]}]}`)
	}
	for _, tc := range []struct {
		event   manifest.HookEvent
		matcher string
		adopt   bool
	}{
		{manifest.HookPreToolUse, `"matcher":"Bash",`, true},
		{manifest.HookPreToolUse, `"matcher":"Shell",`, false},
		{manifest.HookSessionStart, `"matcher":"Bash",`, false},
	} {
		owner := OwnerRef{Source: "github:example/pkg", ArtifactID: "guard", Kind: ArtifactHook, SourcePath: "hooks/guard.sh", Event: tc.event}
		entry := ConfigEntry{AdapterID: "claude-code", Owner: owner}
		if matched, err := MatchesHookSignature(entry, group(""), group(tc.matcher)); matched != tc.adopt || err != nil {
			t.Errorf("%s %s adopted = %t, %v; want %t", tc.event, tc.matcher, matched, err, tc.adopt)
		}
	}
}

// A companion host joining or leaving adds or drops the stand-down prefix.
// Both forms are the same ACR handler, so a lost ledger re-adopts it instead
// of appending a second command.
func TestHookSignatureAdoptsAcrossStandDown(t *testing.T) {
	owner := OwnerRef{Source: "github:example/pkg", ArtifactID: "start", Kind: ArtifactHook, SourcePath: "hooks/start.sh", Event: manifest.HookSessionStart}
	encodeCursor := func(command string) []byte {
		value, err := json.Marshal(map[string]string{"command": command})
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	cursorCommand := TranslatedHookCommand(".cursor/hooks/acr-hook.py", "cursor", owner.Event, ".cursor/hooks/acr__example__pkg__start/start.sh", []string{"original"})
	claudeGroup := func(prefix string) []byte {
		command, err := json.Marshal(prefix + ClaudeHookProjectPrefix + "'.claude/hooks/acr__example__pkg__start/start.sh' 'original'")
		if err != nil {
			t.Fatal(err)
		}
		return []byte(`{"hooks":[{"type":"command","command":` + string(command) + `}]}`)
	}
	both := HookStandDown(OwnerRef{}, []HookHost{{Agent: "grok"}, {Agent: "cursor"}})
	for _, tc := range []struct {
		name              string
		adapter           string
		current, observed []byte
	}{
		{"cursor gains grok", "cursor", encodeCursor(HookStandDown(OwnerRef{}, []HookHost{{Agent: "grok"}}) + cursorCommand), encodeCursor(cursorCommand)},
		{"cursor loses grok", "cursor", encodeCursor(cursorCommand), encodeCursor(HookStandDown(OwnerRef{}, []HookHost{{Agent: "grok"}}) + cursorCommand)},
		{"claude gains companions", "claude-code", claudeGroup(both), claudeGroup("")},
		{"claude loses companions", "claude-code", claudeGroup(""), claudeGroup(both)},
	} {
		entry := ConfigEntry{AdapterID: tc.adapter, Owner: owner}
		if matched, err := MatchesHookSignature(entry, tc.current, tc.observed); !matched || err != nil {
			t.Errorf("%s: adopted = %t, %v", tc.name, matched, err)
		}
	}
	if matched, _ := MatchesHookSignature(ConfigEntry{AdapterID: "cursor", Owner: owner}, encodeCursor(cursorCommand), encodeCursor("exit 0; "+cursorCommand)); matched {
		t.Error("adopted a command with a foreign prefix")
	}
}

// Grok writes no native freshness advisory, so the Claude Code and Cursor
// copies keep running under Grok while package hooks stand down.
func TestHookStandDownKeepsFreshnessUnderGrok(t *testing.T) {
	freshness := OwnerRef{Source: "github:jbaruch/agentic-context-registry", ArtifactID: "freshness-session-start", SourcePath: "internal/freshness/session-start.sh"}
	hosts := []HookHost{{Agent: "grok"}, {Agent: "cursor"}}
	if got := HookStandDown(freshness, hosts); strings.Contains(got, "GROK_HOOK_EVENT") || !strings.Contains(got, "CURSOR_VERSION") {
		t.Fatalf("freshness stand-down = %q", got)
	}
	if got := HookStandDown(OwnerRef{Source: "github:example/pkg", ArtifactID: "guard"}, hosts); !strings.Contains(got, "GROK_HOOK_EVENT") {
		t.Fatalf("package stand-down = %q", got)
	}
}

// A host an --agent subset keeps dispatches only the hooks its kept config
// binds, so a hook added since still runs from the imported copy.
func TestHookStandDownOnlyForBoundHooks(t *testing.T) {
	bound := OwnerRef{Source: "github:example/pkg", ArtifactID: "guard"}
	added := OwnerRef{Source: "github:example/pkg", ArtifactID: "new-guard"}
	hosts := []HookHost{{Agent: "grok", Hooks: []HookKey{{Source: bound.Source, ArtifactID: bound.ArtifactID}}}}
	if got := HookStandDown(bound, hosts); !strings.Contains(got, "GROK_HOOK_EVENT") {
		t.Fatalf("bound hook stand-down = %q", got)
	}
	if got := HookStandDown(added, hosts); got != "" {
		t.Fatalf("added hook stand-down = %q, want none", got)
	}
}
