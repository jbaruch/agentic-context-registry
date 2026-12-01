package producerconvert

import (
	"slices"
	"strings"
	"testing"
)

func TestScanMarkdownHTMLBoundaries(t *testing.T) {
	const fence = "~~~sh\nmarker\n~~~\n"
	const nestedFence = "  ~~~sh\n  marker\n  ~~~\n"
	for _, tc := range []struct {
		name, body string
		visible    bool
	}{
		{"inline tag pair", "<span>Note</span>\n" + fence, true},
		{"standalone tag in paragraph", "Note\n<span>\n" + fence, true},
		{"standalone tag outside paragraph", "Note\n\n<span>\n" + fence, false},
		{"standalone tag after Setext heading", "Note\n====\n<span>\n" + fence, false},
		{"standalone closing tag", "</span >\n" + fence, false},
		{"standalone tag with attributes", "<note-label data-name='a > b' hidden />\t\n" + fence, false},
		{"incomplete generic tag", "<span role='note'\n" + fence, true},
		{"malformed generic tag", "<span / >\n" + fence, true},
		{"named block interrupts paragraph", "Note\n<DIV></DIV>\n" + fence, false},
		{"named closing tag", "Note\n</div>\n" + fence, false},
		{"named block ends at blank line", "<div></div>\n" + fence + "\n" + fence, true},
		{"comment ignores blank line", "Note\n<!--\n\n" + fence, false},
		{"comment ends at terminator", "<!--\n\n" + fence + "-->\n" + fence, true},
		{"raw text closes on opener line", "<PRE>Note</pRe>\n" + fence, true},
		{"declaration ignores blank line", "Note\n<!DOCTYPE sample\n\n" + fence, false},
		{"declaration ends at bracket", "<!DOCTYPE sample\n\n" + fence + ">\n" + fence, true},
		{"not a declaration", "<!3>\n" + fence, true},
		{"list tag at start of item", "- Note\n- <span>\n" + nestedFence, false},
		{"list tag after empty marker", "-\n  <span>\n" + nestedFence, false},
		{"list tag in paragraph", "- Note\n  <span>\n" + nestedFence, true},
		{"too indented to open named block", "Note\n    <div>\n" + fence, true},
		{"named block ends at list exit", "- <div>\n" + nestedFence + fence, true},
		{"delimited block ends at list exit", "- <!--\n\n" + nestedFence + fence, true},
		{"nested HTML ends at enclosing item", "- Note\n  - <div>\n    ~~~sh\n    marker\n    ~~~\n" + nestedFence, true},
		{"quoted code stays excluded", "> <span>\n> ~~~sh\n> marker\n> ~~~\n", false},
		{"CRLF and multibyte prefix", "<span>Résumé</span>\r\n" + strings.ReplaceAll(fence, "\n", "\r\n"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var code, root []sourceSpan
			var shell []shellSpan
			scanMarkdown([]byte(tc.body), func(span sourceSpan) { code = append(code, span) },
				func(span sourceSpan) { root = append(root, span) }, func(span shellSpan) { shell = append(shell, span) })
			var wantCode []sourceSpan
			var wantShell []shellSpan
			if tc.visible {
				marker := strings.LastIndex(tc.body, "marker")
				start := strings.LastIndexByte(tc.body[:marker], '\n') + 1
				end := marker + len("marker")
				wantCode = []sourceSpan{{start, end}}
				wantShell = []shellSpan{{sourceSpan{start, end + strings.IndexByte(tc.body[end:], '\n') + 1}, true}}
			}
			if !slices.Equal(code, wantCode) || !slices.Equal(shell, wantShell) || len(root) != 0 {
				t.Fatalf("code spans %v, shell spans %v, root spans %v; want %v, %v, no root spans", code, shell, root, wantCode, wantShell)
			}
		})
	}
}

func TestScanMarkdownHTMLPreservesInstructionSpans(t *testing.T) {
	const intro = "From the root of the checkout containing this file:"
	const fence = "~~~sh\r\nmarker\r\n~~~\r\n"
	const body = "<span>Résumé `marker text`</span>\r\n" + intro + "\r\n" + fence +
		"\r\n<!-- Note -->\r\n" + intro + "\r\n" + fence
	var code, root []sourceSpan
	var shell []shellSpan
	scanMarkdown([]byte(body), func(span sourceSpan) { code = append(code, span) },
		func(span sourceSpan) { root = append(root, span) }, func(span shellSpan) { shell = append(shell, span) })
	inline := strings.Index(body, "marker text")
	first := strings.Index(body, "marker\r\n")
	last := strings.LastIndex(body, "marker\r\n")
	wantCode := []sourceSpan{{inline, inline + len("marker text")}, {first, first + len("marker")}, {last, last + len("marker")}}
	wantShell := []shellSpan{{sourceSpan{first, first + len("marker\r\n")}, true}, {sourceSpan{last, last + len("marker\r\n")}, true}}
	wantRoot := []sourceSpan{{last, last + len("marker")}}
	if !slices.Equal(code, wantCode) || !slices.Equal(shell, wantShell) || !slices.Equal(root, wantRoot) {
		t.Fatalf("code spans %v, shell spans %v, root spans %v; want %v, %v, %v", code, shell, root, wantCode, wantShell, wantRoot)
	}
}
