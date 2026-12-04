package packageref

import (
	"slices"
	"strings"
	"testing"

	"github.com/yuin/goldmark/v2/ast"
)

func TestMarkdownFileParserEmailAutolinks(t *testing.T) {
	const bare = "reviewer.team+check@example.test"
	const angle = "docs@example.test"
	data := []byte("Contact " + bare + ", or <" + angle + ">.")
	var www markdownWWWObserver
	doc, _, _ := parseMarkdown(data, nil, &www)
	var links []string
	_ = ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if link, ok := node.(*ast.AutoLink); entering && ok {
			links = append(links, link.Destination.Value(data))
		}
		return ast.WalkContinue, nil
	})
	if want := []string{"mailto:" + bare, "mailto:" + angle}; !slices.Equal(links, want) {
		t.Fatalf("email autolinks = %q, want %q", links, want)
	}
}

func TestRebaseMarkdownOperandBoundaries(t *testing.T) {
	const sourceRoot = "skills/check"
	const nativeRoot = ".codex/skills/native-check"
	const suffix = "/a`b.txt"
	refs := SkillReferences{
		Rebases:    []SkillRebase{{SourceRoot: sourceRoot, NativeRoot: nativeRoot}},
		Identities: []string{"legacy/check"},
	}
	for _, tc := range []struct {
		name, shape string
		rebase      bool
	}{
		{"destination with fragment and title", "Read [*file*](PATH#details \"Title\").", true},
		{"tight angle destination", "Read [file](<PATH#details>).", true},
		{"reference definition", "[file]: <PATH#details> \"Title\"", true},
		{"code after a link", "Read [site](https://example.test/)—``PATH``.", true},
		{"code after an autolink", "Read <https://example.test/>``PATH``.", true},
		{"multiline padding", "Read ``\r\nPATH ``.", true},
		{"code after rejected URL", "Read https://bad^host/(name``PATH``@example.test).", true},
		{"opaque URL", "Read https://example.test/(name`` PATH ``@example.test).", false},
		{"URL contains link-like text", "Read https://example.test/[file](PATH).", false},
		{"code attached to a word", "Read prefix``PATH``.", false},
		{"code after escaped emphasis", "Read \\**``PATH``**.", false},
		{"padded code attached to a word", "Read préfixe`` PATH ``.", false},
		{"separate argument after an attached opener", "Read prefix``cat PATH``.", true},
		{"later file after an attached file", "Read prefix`` " + sourceRoot + suffix + "\tPATH ``.", true},
		{"quoted file attached to a word", "Read prefix`` \"PATH\" ``.", false},
		{"later file after an attached quoted file", "Read prefix`` \"" + sourceRoot + suffix + "\"\t\"PATH\" ``.", true},
		{"later file after a quoted space in an attached argument", "Read prefix`` \"label " + sourceRoot + suffix + "\"\tPATH ``.", true},
		{"link attached to a word", "Read préfixe[file]( <PATH#details>).", false},
		{"foreign link", "Read [file](<.tessl/plugins/foreign/check/PATH#details>).", false},
		{"checkout-relative link", "Read [file](<./PATH#details>).", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := strings.Replace(tc.shape, "PATH", sourceRoot+suffix, 1)
			want := in
			if tc.rebase {
				want = strings.Replace(tc.shape, "PATH", nativeRoot+suffix, 1)
			}
			if got := RebaseMarkdownReferences([]byte(in), refs); string(got) != want {
				t.Fatalf("rebase %q = %q, want %q", in, got, want)
			}
		})
	}
}
