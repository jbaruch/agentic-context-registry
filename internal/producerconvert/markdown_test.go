package producerconvert

import (
	"slices"
	"strings"
	"testing"

	"github.com/yuin/goldmark/v2/ast"

	"github.com/jbaruch/agentic-context-registry/internal/packageref"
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

func TestMarkdownURLCandidateSourceRange(t *testing.T) {
	const code = "`rules/context.md`"
	for _, tc := range []struct {
		name, prefix string
		opaque       bool
	}{
		{"invalid authority with www suffix", "https://bad^host_www.example.test/", false},
		{"invalid authority with scheme suffix", "https://bad^host+git://example.test/", false},
		{"malformed scheme with www suffix", "1https://bad^host_www.example.test/", false},
		{"www URL with scheme in query", "www.example.test/?next=https://bad^host/", true},
		{"Unicode authority and query", "prefix=https://bücher.example/?file=skills/check/data.txt&other=", true},
		{"invalid Unicode authority", "prefix=https://bücher^.example/", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := "Résumé: " + tc.prefix + code + "!"
			start := strings.Index(body, code)
			end := start + len(code)
			kind := packageref.MarkdownCode
			if tc.opaque {
				kind = packageref.MarkdownOpaque
				start = len("Résumé: ")
				if strings.HasPrefix(tc.prefix, "prefix=") {
					start += len("prefix=")
				}
				end = len(body)
			}
			ranges := markdownFileRanges([]byte(body))
			if len(ranges) != 1 || ranges[0].Kind != kind || ranges[0].Start != start || ranges[0].End != end {
				t.Fatalf("ranges = %+v, want kind %v at [%d,%d)", ranges, kind, start, end)
			}
		})
	}
}

func TestScanMarkdownHTMLBoundaries(t *testing.T) {
	const fence = "~~~sh\nmarker\n~~~\n"
	const nestedFence = "  ~~~sh\n  marker\n  ~~~\n"
	const orderedFence = "   ~~~sh\n   marker\n   ~~~\n"
	const tabbedFence = "\t~~~sh\n\tmarker\n\t~~~\n"
	const crlfFence = "~~~sh\r\nmarqué marker\r\n~~~\r\n"
	for _, tc := range []struct {
		name, body string
		visible    bool
	}{
		{"inline tag pair", "<span>Note</span>\n" + fence, true},
		{"standalone tag in paragraph", "Note\n<span>\n" + fence, true},
		{"standalone tag outside paragraph", "Note\n\n<span>\n" + fence, false},
		{"standalone tag after Setext heading", "Note\n====\n<span>\n" + fence, false},
		{"standalone closing tag", "</span >\n" + fence, false},
		{"standalone self-closing start tag", "<span/>\n" + fence, false},
		{"malformed closing tag", "</ span>\n" + fence, true},
		{"self-closing generic end tag", "</span/>\n" + fence, true},
		{"spaced self-closing generic end tag", "</span />\t\r\n" + fence, true},
		{"hyphenated self-closing generic end tag", "</note-label/>\n" + fence, true},
		{"generic closing tag with CR before angle", "</span\r>\r\n" + crlfFence, true},
		{"generic closing tag with trailing CR", "</note-label>\r \r\n" + crlfFence, true},
		{"generic closing tag with physical CRLF", "</span \t>\t\r\n" + crlfFence, false},
		{"standalone tag with attributes", "<note-label data-name='a > b' hidden />\t\n" + fence, false},
		{"incomplete generic tag", "<span role='note'\n" + fence, true},
		{"malformed generic tag", "<span / >\n" + fence, true},
		{"named block interrupts paragraph", "Note\n<DIV></DIV>\n" + fence, false},
		{"named start tag keeps its CR delimiter", "<div\r>\r\n" + crlfFence, false},
		{"generic start tag keeps its CR delimiter", "<span\r>\r\n" + crlfFence, false},
		{"named closing tag", "Note\n</div>\n" + fence, false},
		{"named block with self-closing end tag", "Note\n</div/>\n" + fence, false},
		{"named block with spaced self-closing end tag", "Note\n</div />\n" + fence, false},
		{"malformed named closing tag", "Note\n</ div>\n" + fence, true},
		{"named closing tag with CR as delimiter", "</DiV\r>\r\n" + crlfFence, true},
		{"named closing tag with CR before physical CRLF", "</div\r\r\n" + crlfFence, true},
		{"named closing tag with physical CRLF as delimiter", "</div\r\n" + crlfFence, false},
		{"named closing tag with CR after angle", "</div>\r \r\n" + crlfFence, false},
		{"named closing tag with CR after self-closing delimiter", "</div/>\r \r\n" + crlfFence, false},
		{"named closing tag with CR after space", "</div \r>\r\n" + crlfFence, false},
		{"named closing tag with CR after tab", "</div\t\r>\r\n" + crlfFence, false},
		{"named block ends at blank line", "<div></div>\n" + fence + "\n" + fence, true},
		{"named block keeps CR payload", "<div>\r\n\r \r\n" + crlfFence, false},
		{"generic block keeps CR payload", "<span>\r\n\r \r\n" + crlfFence, false},
		{"named block ends at tab and CRLF", "<div>\r\n\t\r\n" + crlfFence, true},
		{"generic block ends at tab and CRLF", "<span>\r\n\t\r\n" + crlfFence, true},
		{"comment ignores blank line", "Note\n<!--\n\n" + fence, false},
		{"comment ends at terminator", "<!--\n\n" + fence + "-->\n" + fence, true},
		{"raw text closes on opener line", "<PRE>Note</pRe>\n" + fence, true},
		{"declaration ignores blank line", "Note\n<!DOCTYPE sample\n\n" + fence, false},
		{"declaration ends at bracket", "<!DOCTYPE sample\n\n" + fence + ">\n" + fence, true},
		{"not a declaration", "<!3>\n" + fence, true},
		{"list tag at start of item", "- Note\n- <span>\n" + nestedFence, false},
		{"list tag after empty marker", "-\n  <span>\n" + nestedFence, false},
		{"list tag in paragraph", "- Note\n  <span>\n" + nestedFence, true},
		{"list item with malformed closing tag", "- </ span>\n" + nestedFence, true},
		{"list item with malformed named closing tag", "- </ div>\n" + nestedFence, true},
		{"too indented to open named block", "Note\n    <div>\n" + fence, true},
		{"named block ends at list exit", "- <div>\n" + nestedFence + fence, true},
		{"delimited block ends at list exit", "- <!--\n\n" + nestedFence + fence, true},
		{"nested HTML ends at enclosing item", "- Note\n  - <div>\n    ~~~sh\n    marker\n    ~~~\n" + nestedFence, true},
		{"four-column thematic text", "Note\n    ***\n<span>\n" + fence, true},
		{"three-column thematic break", "Note\n   ***\n<span>\n" + fence, false},
		{"tab-indented thematic text", "Note\n\t***\n<span>\n" + fence, true},
		{"ordered start at 2 continues paragraph", "Note\n2. <span>\n" + orderedFence, true},
		{"ordered start at 1 interrupts paragraph", "Note\n1. <span>\n" + orderedFence, false},
		{"numeric start at 1 with leading zero", "Note\n01. <span>\n    ~~~sh\n    marker\n    ~~~\n", false},
		{"ordered sibling at 2", "1. Note\n2. <span>\n" + orderedFence, false},
		{"fresh ordered start at 2", "Note\n\n2. <span>\n" + orderedFence, false},
		{"empty item does not interrupt paragraph", "Note\n+\t\n<span>\n" + fence, true},
		{"Setext underline is not an item", "- Note\n  -\n  <span>\n" + nestedFence, false},
		{"thematic break is not an item", "Note\n* * *\n<span>\n" + fence, false},
		{"thematic first child is not a paragraph", "- ***\n  <span>\n" + nestedFence, false},
		{"declined block restores partial tab", "- ***\n\t</span/>\n" + tabbedFence, true},
		{"declined CR closing tag restores partial tab", "- ***\r\n\t</span\r>\r\n" + strings.ReplaceAll(tabbedFence, "\n", "\r\n"), true},
		{"tab padding after item marker", "-\tNote\n\t<span>\n" + tabbedFence, true},
		{"list continuation consumes part of tab", "- Note\n\t<span>\n" + tabbedFence, true},
		{"quote HTML ends at quote exit", "> <!--\n> marker\n" + fence, true},
		{"quote paragraph continues lazily until fence", "> Note\nIndented? `marker text`\n" + fence, true},
		{"lazy quote with standalone inline tag", "> Note\r\n<span>\r\n" + strings.ReplaceAll(fence, "\n", "\r\n"), true},
		{"lazy list quote with standalone inline tag", "- > Résumé\n  <span>\n" + nestedFence, true},
		{"named tag ends lazy quote", "> Note\n<div>\n" + fence, false},
		{"blank line ends lazy quote", "> Note\n\n<span>\n" + fence, false},
		{"named tag ends lazy list quote", "- > Note\n  <div>\n" + nestedFence, false},
		{"blank line ends lazy list quote", "- > Note\n\n  <span>\n" + nestedFence, false},
		{"quoted code stays excluded", "> <span>\n> ~~~sh\n> marker\n> ~~~\n", false},
		{"CRLF and multibyte prefix", "<span>Résumé</span>\r\n" + strings.ReplaceAll(fence, "\n", "\r\n"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, root, shell := markdownSpans(tc.body)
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
	code, root, shell := markdownSpans(body)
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

func TestScanMarkdownFenceOwnership(t *testing.T) {
	const intro = "From the root of the checkout containing this file:\r\n"
	for _, tc := range []struct {
		name, opener, body, next string
		closed, root             bool
	}{
		{"root closes after blank lines", intro + "\r\n~~~sh\r\n", "  marqué  \r\n", "~~~~\t\r\n", true, true},
		{"root fence reaches EOF", intro + "~~~sh\r\n", "marqué\r\n", "", false, false},
		{"root opener ends at EOF", intro + "~~~sh", "", "", false, false},
		{"empty fence without a closer", "~~~sh\r\n", "", "", false, false},
		{"empty fence with an authored closer", "~~~sh\r\n", "", "~~~", true, false},
		{"root content ends without a line terminator", intro + "~~~sh\r\n", "marqué", "", false, false},
		{"closer must use the same marker and sufficient width", intro + "~~~~sh\n", "marqué\n```\n~~~\n", "", false, false},
		{"closer must use Markdown whitespace", intro + "~~~sh\n", "marqué\n~~~\u00a0\n", "", false, false},
		{"closer must fit child indentation", "- ~~~sh\n", "  marqué\n      ~~~\n", "", false, false},
		{"nested tabs and an authored closer", "- - ~~~sh\r\n", "\tmarqué\r\n", "\t~~~\r\n", true, false},
		{"nested blank content retains prefixes", "- ~~~sh\r\n", "  marqué\r\n \t\r\n", "  ~~~\r\n", true, false},
		{"quote exit opens a fence in the parent item", "- > ~~~sh\r\n  > marker\r\n  ~~~sh\r\n", "  marqué\r\n", "  ~~~", true, false},
		{"list exit cannot close fence", "- ~~~sh\r\n", "  marqué\r\n", "~~~\r\n", false, false},
		{"sibling reclassifies after implicit end", "- ~~~sh\n", "  marqué\n", "- Note `marker text`\n", false, false},
		{"brief root prelude does not apply to a list fence", intro + "- ~~~sh\n", "  marqué\n", "  ~~~\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := tc.opener + tc.body + tc.next
			code, root, shell := markdownSpans(body)
			start := len(tc.opener)
			wantShell := []shellSpan{{sourceSpan{start, start + len(tc.body)}, tc.closed}}
			var wantCode, wantRoot []sourceSpan
			for left := tc.body; len(left) != 0; {
				raw, rest, _ := strings.Cut(left, "\n")
				at := len(tc.opener) + len(tc.body) - len(left)
				wantCode = append(wantCode, sourceSpan{at, at + len(strings.TrimSuffix(raw, "\r"))})
				left = rest
			}
			if at := strings.Index(body, "marker text"); at >= 0 {
				wantCode = append(wantCode, sourceSpan{at, at + len("marker text")})
			}
			if tc.root {
				at := strings.Index(body, "marqué")
				wantRoot = []sourceSpan{{at, at + len("marqué")}}
			}
			if !slices.Equal(code, wantCode) || !slices.Equal(shell, wantShell) || !slices.Equal(root, wantRoot) {
				t.Fatalf("code spans %v, shell spans %v, root spans %v; want %v, %v, %v", code, shell, root, wantCode, wantShell, wantRoot)
			}
		})
	}
}

func TestScanMarkdownFencePhysicalSpans(t *testing.T) {
	const rootFence = "From the root of the checkout containing this file:\r\n~~~sh\r\nmarker\r\n"
	for _, tc := range []struct {
		name, data string
		code, root []sourceSpan
		shell      shellSpan
	}{
		{"embedded CR does not close", rootFence + "~~~\r \r\n", []sourceSpan{{60, 66}, {68, 73}}, nil, shellSpan{sourceSpan{60, 75}, false}},
		{"later tabbed CRLF closer", rootFence + "~~~\r\r\n~~~\t\r\n", []sourceSpan{{60, 66}, {68, 72}}, []sourceSpan{{60, 72}}, shellSpan{sourceSpan{60, 74}, true}},
		{"fence body retains CR at both edges", "From the root of the checkout containing this file:\r\n~~~sh\r\n \t\r\n \rmarker\r \r\n\t\r\n~~~", []sourceSpan{{60, 62}, {64, 74}, {76, 77}}, []sourceSpan{{65, 73}}, shellSpan{sourceSpan{60, 79}, true}},
		{"bare CR at EOF is payload", "~~~sh\nmarker\n~~~\r", []sourceSpan{{6, 12}, {13, 17}}, nil, shellSpan{sourceSpan{6, 17}, false}},
		{"malformed closer before list exit", "- ~~~sh\r\n  marker\r\n  ~~~\r \r\n- Note `marker text`\r\n", []sourceSpan{{9, 17}, {19, 26}, {36, 47}}, nil, shellSpan{sourceSpan{9, 28}, false}},
		{"tab at list EOF", "- ~~~sh\r\n  printf marker\r\n\t", []sourceSpan{{9, 24}, {26, 27}}, nil, shellSpan{sourceSpan{9, 27}, false}},
		{"spaces at list EOF", "- ~~~sh\r\n  printf marker\r\n  ", []sourceSpan{{9, 24}, {26, 28}}, nil, shellSpan{sourceSpan{9, 28}, false}},
		{"tab at nested list EOF", "- - ~~~sh\r\n\tmarqué\r\n\t", []sourceSpan{{11, 19}, {21, 22}}, nil, shellSpan{sourceSpan{11, 22}, false}},
		{"blank suffix after real closer stays outside", "- ~~~sh\n  marker\n  ~~~\n\t", []sourceSpan{{8, 16}}, nil, shellSpan{sourceSpan{8, 17}, true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, root, shell := markdownSpans(tc.data)
			if !slices.Equal(code, tc.code) || !slices.Equal(root, tc.root) || !slices.Equal(shell, []shellSpan{tc.shell}) {
				t.Fatalf("got code %v, root %v, shell %v; want %v, %v, %v", code, root, shell, tc.code, tc.root, tc.shell)
			}
		})
	}
}

func TestMarkdownFenceSourceMapping(t *testing.T) {
	const body = "- ~~~sh\r\n\ta\r\n\tb\r"
	source := []byte(body)
	var count int
	scanMarkdown(source, func(markdownInline, shellSource, bool) {}, func(sourceSpan) {}, func(sourceSpan) {}, func(span shellSpan, logical shellSource) {
		count++
		wantSpan := shellSpan{sourceSpan{9, len(body)}, false}
		wantOffsets := []int{10, 10, 10, 12, 14, 14, 14, 15, 16}
		if span != wantSpan || string(logical.data) != "  a\n  b\r\n" || !slices.Equal(logical.offsets, wantOffsets) {
			t.Fatalf("got span %v, logical %q, offsets %v; want span %v, logical %q, offsets %v", span, logical.data, logical.offsets, wantSpan, "  a\n  b\r\n", wantOffsets)
		}
	}, nil)
	if count != 1 || string(source) != body {
		t.Fatalf("got %d shell fences and source %q; want one fence and unchanged source %q", count, source, body)
	}
}

func TestScanMarkdownPhysicalLineBoundaries(t *testing.T) {
	const lint = "From the root of the checkout containing this file:\r\n~~~sh\r\ntessl plugin lint .\r\n~~~"
	const direct = "<span>\r\n~~~sh\r\nprintf '%s' 'tessl label'\r\n~~~"
	const nested = "  ~~~sh\r\n  printf '%s' 'München example: tessl plugin lint .'\r\n  ~~~\r\n"
	for _, tc := range []struct {
		name, body string
		code, root []sourceSpan
		shell      []shellSpan
	}{
		{"payload keeps root intro in paragraph", "Example\r\n\r \r\n" + lint, []sourceSpan{{73, 92}}, nil, []shellSpan{{sourceSpan{73, 94}, true}}},
		{"blank makes root intro standalone", "Example\r\n \r\n" + lint, []sourceSpan{{72, 91}}, []sourceSpan{{72, 91}}, []shellSpan{{sourceSpan{72, 93}, true}}},
		{"payload keeps generic tag in paragraph", "Example\r\n\r \r\n" + direct, []sourceSpan{{28, 53}}, nil, []shellSpan{{sourceSpan{28, 55}, true}}},
		{"blank lets generic tag open HTML", "Example\r\n \r\n" + direct, nil, nil, nil},
		{"payload retains list HTML", "- <div>\r\n  \r \t\r\n" + nested, nil, nil, nil},
		{"blank ends list HTML", "- <div>\r\n  \t\r\n" + nested, []sourceSpan{{23, 76}}, nil, []shellSpan{{sourceSpan{23, 78}, true}}},
		{"indented metadata retains bare CR at EOF", "    marker\r", []sourceSpan{{0, 11}}, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, root, shell := markdownSpans(tc.body)
			if !slices.Equal(code, tc.code) || !slices.Equal(root, tc.root) || !slices.Equal(shell, tc.shell) {
				t.Fatalf("got code %v, root %v, shell %v; want %v, %v, %v", code, root, shell, tc.code, tc.root, tc.shell)
			}
		})
	}
}

func TestScanMarkdownRootAndQuoteExclusions(t *testing.T) {
	const inline = "Run `marker text` from the root of the checkout containing this file.\n"
	for _, tc := range []struct {
		name, body string
		code, root bool
	}{
		{"standalone before ATX heading", "Résumé\n\n" + inline + "# Notes\n", true, true},
		{"not standalone before an indented ATX heading", inline + " # Notes\n", true, false},
		{"not standalone before a payload CR line", inline + "\r \r\n", true, false},
		{"not standalone before a hash with payload CR", inline + "#\r<span>\r\n", true, false},
		{"payload before a tag does not create a heading", "#\r<span>\r\n" + inline, true, false},
		{"space before a tag creates a heading", "# <span>\r\n" + inline, true, true},
		{"not standalone with bare CR at EOF", strings.TrimSuffix(inline, "\n") + "\r", true, false},
		{"indented intro lacks root authority", " " + inline, true, false},
		{"not standalone before a new quote", inline + "> Note\n", true, false},
		{"ordinary lazy continuation", "> - Note\n" + inline, false, false},
		{"nested quote fence and indented code", "- > ~~~sh\n  > marker\n  > ~~~\n  >     marker\n", false, false},
		{"blank line leaves a childless item", "2.\n\n     ~~~sh\n     marker\n     ~~~\n", true, false},
		{"frontmatter inline and fence", "---\n" + inline + "\n~~~sh\nmarker\n~~~\n---\n", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, root, shell := markdownSpans(tc.body)
			if (len(code) != 0) != tc.code || (len(root) != 0) != tc.root || len(shell) != 0 {
				t.Fatalf("code spans %v, root spans %v, shell spans %v; want code=%v, root=%v, no shell", code, root, shell, tc.code, tc.root)
			}
			if tc.root {
				at := strings.Index(tc.body, "marker text")
				want := []sourceSpan{{at, at + len("marker text")}}
				if !slices.Equal(root, want) || !slices.Equal(code, want) {
					t.Fatalf("code spans %v, root spans %v; want %v", code, root, want)
				}
			}
		})
	}
}

func TestScanMarkdownRawFenceInfo(t *testing.T) {
	const intro = "From the root of the checkout containing this file:\n"
	for _, tc := range []struct {
		info  string
		shell bool
	}{
		{"sh", true}, {"  shell\t", true}, {"bash", true},
		{"s&#104;", false}, {"sh title", false}, {"SH", false}, {"", false}, {"sh\r", false}, {"\rsh", false},
	} {
		t.Run(tc.info, func(t *testing.T) {
			open := intro + "~~~" + tc.info + "\r\n"
			marker := sourceSpan{len(open), len(open) + len("marqué")}
			code, root, shell := markdownSpans(open + "marqué\r\n~~~")
			var wantRoot []sourceSpan
			var wantShell []shellSpan
			if tc.shell {
				wantRoot = []sourceSpan{marker}
				wantShell = []shellSpan{{sourceSpan{marker.start, marker.end + 2}, true}}
			}
			if !slices.Equal(code, []sourceSpan{marker}) || !slices.Equal(root, wantRoot) || !slices.Equal(shell, wantShell) {
				t.Fatalf("code %v, root %v, shell %v; want %v, %v, %v", code, root, shell, []sourceSpan{marker}, wantRoot, wantShell)
			}
		})
	}
}

func TestScanMarkdownProjectsRawParagraphEvidence(t *testing.T) {
	const body = "# Heading `heading command`\r\n" +
		"Setext `setext command`\r\n====\r\n\r\n" +
		"[ref]: /fixture \"Raw `reference command`\"\r\n\r\n" +
		"| Heading |\r\n| --- |\r\n| Cell | `discarded cell` |\r\n\r\n" +
		"    indented command\r\n" +
		"~~~text\r\n  fenced command\r\n~~~"
	code, root, shell := markdownSpans(body)
	var wantCode []sourceSpan
	for _, raw := range []string{"heading command", "setext command", "reference command", "discarded cell", "    indented command", "  fenced command"} {
		at := strings.Index(body, raw)
		wantCode = append(wantCode, sourceSpan{at, at + len(raw)})
	}
	if !slices.Equal(code, wantCode) || len(root) != 0 || len(shell) != 0 {
		t.Fatalf("code %v, root %v, shell %v; want %v, no root or shell spans", code, root, shell, wantCode)
	}
}

func markdownSpans(body string) (code, root []sourceSpan, shell []shellSpan) {
	scanMarkdown([]byte(body), func(markdownInline, shellSource, bool) {}, func(span sourceSpan) { code = append(code, span) },
		func(span sourceSpan) { root = append(root, span) }, func(span shellSpan, _ shellSource) { shell = append(shell, span) }, nil)
	return code, root, shell
}

// TestMarkdownCodeSpanInertRewrite exercises the compound-path resolution path
// through markdownFileRanges + RewriteMarkdownFiles with inert fixtures: no
// filesystem state, no conversion pipeline. It covers the cases the issue
// acceptance requires and the cases the fix in this commit addresses.
func TestMarkdownCodeSpanInertRewrite(t *testing.T) {
	const rule = "rules/context.md"
	const mapped = "plugins/demo/rules/context.md"
	const installed = ".tessl/plugins/old/demo/" + rule
	const identityPath = "plugins/demo/skills/check/data.txt"
	const spaceFile = "skills/check/present file.txt"
	const mappedSpace = "plugins/demo/skills/check/present file.txt"

	// files covers skill-file identity checks inside the partial-scan path.
	files := map[string]string{
		identityPath: identityPath,
	}
	// declared maps every spelling the converter populates for inline code.
	declared := map[string]string{
		rule:         mapped,
		mapped:       "", // ambiguous: two sources resolve here
		installed:    mapped,
		identityPath: identityPath, // maps to itself — identity
		spaceFile:    mappedSpace,
	}
	roots := []string{"rules/", "skills/check/", ".tessl/plugins/old/demo/", "plugins/demo/"}

	for _, tc := range []struct {
		name    string
		body    string // full Markdown line; %q in wantErr is the reference
		want    string // expected output; empty means error expected
		wantErr string // substring present in error message
	}{
		// Exact declared path that moves: rewrite only the interior.
		{"exact-move", "Read `" + rule + "`.\n",
			"Read `" + mapped + "`.\n", ""},
		// Exact declared path that is an identity: preserve byte for byte.
		{"identity", "Read `" + identityPath + "`.\n",
			"Read `" + identityPath + "`.\n", ""},
		// Ambiguous path: refuse before any write.
		{"ambiguous", "Read `" + mapped + "`.\n",
			"", "has multiple declared file destinations"},
		// Missing owned path without spaces: refuse with token reference.
		{"missing-token", "Read `rules/missing.md`.\n",
			"", `"rules/missing.md"`},
		// Installed alias path: rewrite to canonical.
		{"installed-alias", "Read `" + installed + "`.\n",
			"Read `" + mapped + "`.\n", ""},
		// Space-bearing declared path: exact lookup succeeds, rewrite interior.
		{"space-exact", "Read `` " + spaceFile + " ``.\n",
			"Read `` " + mappedSpace + " ``.\n", ""},
		// Space-bearing missing path starting at position 0: report full interior.
		{"missing-space-leading", "Read `` skills/check/missing file.txt ``.\n",
			"", `"skills/check/missing file.txt"`},
		// Command followed by missing spaced operand: report the token, not interior.
		{"command-missing-operand", "Read `cat skills/check/missing file.txt`.\n",
			"", `"skills/check/missing"`},
		// Path with suffix that breaks the exact match: compound refusal.
		{"path-suffix-compound", "Read `" + rule + "#entry`.\n",
			"", "does not occupy the entire Markdown code span"},
		// Command with a moving path as operand: compound refusal.
		{"command-moving-operand", "Read `cat " + rule + "`.\n",
			"", "does not occupy the entire Markdown code span"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			content := []byte(tc.body)
			ranges := markdownFileRanges(content)
			got, err := packageref.RewriteMarkdownFiles(content, files, roots, ranges, declared)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got=%q err=%v; want error containing %q", got, err, tc.wantErr)
				}
				return
			}
			if err != nil || string(got) != tc.want {
				t.Fatalf("got=%q err=%v; want %q", got, err, tc.want)
			}
		})
	}
}

func TestMarkdownInlineSourceMapping(t *testing.T) {
	for _, tc := range []struct {
		name, body, span, logical string
		content, mapped           []string
		quoted, runnable          bool
	}{
		{"visible link label", "See [`` mémo path ``](</`hidden path`>).", "`` mémo path ``", "mémo path",
			[]string{" mémo path "}, []string{"mémo path"}, false, true},
		{"closer on separate quoted line", "> `cat\n> operand\n> `\n", "`cat\n> operand\n> `", "cat operand ",
			[]string{"cat\n", "operand\n"}, []string{"cat\n", "operand\n"}, true, false},
		{"CRLF inside list", "- Try `cat\r\n  operand`.", "`cat\r\n  operand`", "cat operand",
			[]string{"cat\r\n", "operand"}, []string{"cat", "\n", "operand"}, false, true},
		{"CRLF at both delimiters", "Try `\r\ncat operand\r\n`.", "`\r\ncat operand\r\n`", "cat operand",
			[]string{"\r\n", "cat operand\r\n"}, []string{"cat operand"}, false, true},
		{"image label", "See ![`cat operand`](image).", "`cat operand`", "cat operand",
			[]string{"cat operand"}, []string{"cat operand"}, false, false},
		{"escaped pipe in table", "| Tool |\n| --- |\n| ` read a\\|b ` |", "` read a\\|b `", "read a|b",
			[]string{" read a\\|b "}, []string{"read a", "|b"}, false, true},
		{"payload CR", "Run `cat a\rb`.", "`cat a\rb`", "cat a\rb",
			[]string{"cat a\rb"}, []string{"cat a\rb"}, false, true},
		{"single name", "The `name`.", "`name`", "name", []string{"name"}, []string{"name"}, false, false},
		{"unmatched opener", "Use `cat operand", "", "", nil, nil, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var count int
			scanMarkdown([]byte(tc.body), func(span markdownInline, logical shellSource, runnable bool) {
				count++
				start := strings.Index(tc.body, tc.span)
				want := sourceSpan{start, start + len(tc.span)}
				var content []string
				for _, part := range span.content.Indices() {
					content = append(content, tc.body[part.Start:part.Stop])
				}
				if span.sourceSpan != want || !slices.Equal(content, tc.content) || string(logical.data) != tc.logical ||
					runnable != tc.runnable || quotedMarkdown(span.node) != tc.quoted {
					t.Fatalf("span %v content %q logical %q runnable %v quoted %v", span.sourceSpan, content, logical.data, runnable, quotedMarkdown(span.node))
				}
				var offsets []int
				for _, raw := range tc.mapped {
					i := strings.Index(tc.body[start:want.end], raw)
					if i < 0 {
						t.Fatalf("missing source slice %q", raw)
					}
					start += i
					for range len(raw) {
						offsets = append(offsets, start)
						start++
					}
				}
				if !slices.Equal(logical.offsets, offsets) {
					t.Fatalf("logical byte offsets %v, want %v", logical.offsets, offsets)
				}
			}, func(sourceSpan) {}, func(sourceSpan) {}, func(shellSpan, shellSource) {}, nil)
			if (tc.span == "" && count != 0) || (tc.span != "" && count != 1) {
				t.Fatalf("visited %d spans", count)
			}
		})
	}
}
