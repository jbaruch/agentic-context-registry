package producerconvert

import (
	"bytes"
	"cmp"
	"regexp"
	"slices"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	"github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/text"
	"github.com/yuin/goldmark/v2/util"
)

type sourceSpan struct{ start, end int }
type shellSpan struct {
	sourceSpan
	complete bool
}

type markdownFence struct {
	marker int
	body   shellSpan
}

// A fenced AST node alone does not distinguish an authored closer from EOF
// or a container exit. Track the original body bytes as Goldmark parses.
type fenceObserver struct {
	parser.BlockParser
	fences map[ast.Node]markdownFence
}

func (o fenceObserver) Open(parent ast.Node, r text.Reader, pc parser.Context) (ast.Node, parser.State) {
	_, seg := r.Position()
	node, state := o.BlockParser.Open(parent, r, pc)
	if node != nil {
		marker := seg.Start + pc.BlockOffset() - seg.Padding
		o.fences[node] = markdownFence{marker, shellSpan{sourceSpan{seg.Stop, seg.Stop}, false}}
	}
	return node, state
}

func (o fenceObserver) Continue(node ast.Node, r text.Reader, pc parser.Context) parser.State {
	_, seg := r.Position()
	state := o.BlockParser.Continue(node, r, pc)
	f := o.fences[node]
	if state&parser.Close != 0 {
		if bytes.ContainsRune(fenceLineContent(r.Source()[seg.Start:seg.Stop]), '\r') {
			// Goldmark treats CR as blank even outside a physical CRLF.
			// Its reader is already at EOL, and the fence context is still open.
			state = parser.Continue | parser.NoChildren
		} else {
			f.body.complete = true
		}
	}
	if state&parser.Continue != 0 {
		f.body.end = seg.Stop
	}
	o.fences[node] = f
	return state
}

func (o fenceObserver) Close(node ast.Node, r text.Reader, pc parser.Context) {
	o.BlockParser.Close(node, r, pc)
	f := o.fences[node]
	_, seg := r.Position()
	data := r.Source()
	// A list item can consume the last unterminated blank line before the
	// fence sees it. Recover that source suffix without granting completion.
	if !f.body.complete && seg.Start == len(data) && seg.Stop == len(data) &&
		f.body.end < len(data) && len(bytes.Trim(data[f.body.end:], " \t")) == 0 {
		f.body.end = len(data)
		o.fences[node] = f
	}
}

type markdownHTML struct{ parser.BlockParser }

func (p markdownHTML) Open(parent ast.Node, r text.Reader, pc parser.Context) (ast.Node, parser.State) {
	line, seg := r.PeekLine()
	tag, endTag := bytes.CutPrefix(fenceLineContent(line[pc.BlockOffset():]), []byte("</"))
	// Goldmark v2.1.16 accepts an invalid space between </ and the tag name.
	if endTag && bytes.HasPrefix(tag, []byte(" ")) {
		return nil, parser.NoChildren
	}
	lineNumber, _ := r.Position()
	node, state := p.BlockParser.Open(parent, r, pc)
	if html, ok := node.(*ast.HTMLBlock); ok && endTag {
		var invalid bool
		switch html.HTMLBlockKind {
		case ast.HTMLBlockKind6:
			// A CR later on the line does not undo a valid name boundary.
			delimiter := bytes.IndexAny(tag, " \t>/\r")
			invalid = delimiter >= 0 && tag[delimiter] == '\r'
		case ast.HTMLBlockKind7:
			// Generic end tags cannot self-close or rely on raw CR as space.
			invalid = bytes.ContainsRune(tag, '\r') || bytes.HasSuffix(bytes.TrimRight(tag, " \t"), []byte("/>"))
		}
		if invalid {
			r.SetPosition(lineNumber, seg)
			return nil, parser.NoChildren
		}
	}
	return node, state
}

func (p markdownHTML) Continue(node ast.Node, r text.Reader, pc parser.Context) parser.State {
	line, seg := r.PeekLine()
	state := p.BlockParser.Continue(node, r, pc)
	html := node.(*ast.HTMLBlock)
	if state&parser.Close != 0 && (html.HTMLBlockKind == ast.HTMLBlockKind6 || html.HTMLBlockKind == ast.HTMLBlockKind7) &&
		bytes.ContainsRune(fenceLineContent(line), '\r') {
		// Goldmark's blank-line exit has not consumed this HTML payload.
		html.Value.AppendSegment(seg)
		r.AdvanceToEOL()
		return parser.Continue | parser.NoChildren
	}
	return state
}

type paragraphObserver func(*ast.Paragraph)

func (observe paragraphObserver) Transform(p *ast.Paragraph, _ text.Reader, _ parser.Context) {
	observe(p)
}

// scanMarkdown projects parser-owned blocks back to the original bytes. Only
// raw, explicit root instructions may grant authority to replace an invocation.
func scanMarkdown(data []byte, code, rootInstruction func(sourceSpan), shellCode func(shellSpan)) {
	var metadata, instructions []sourceSpan
	frontmatterEnd := markdownFrontmatterEnd(data)
	intros := make(map[int]bool)
	emitCode := func(s sourceSpan) { metadata = append(metadata, s) }
	observe := paragraphObserver(func(p *ast.Paragraph) {
		if quotedMarkdown(p) {
			return
		}
		for i, seg := range p.Source() {
			line, next := markdownLine(data, seg.Start)
			inlineCommands(data[line.start:line.end], line.start, emitCode)
			if i != 0 || p.Parent().Kind() != ast.KindDocument || seg.Start != line.start || line.start < frontmatterEnd {
				continue
			}
			prose := bytes.TrimRight(data[line.start:line.end], " \t")
			if rootFenceIntro.Match(prose) {
				intros[line.start] = true
			}
			following, _, _ := bytes.Cut(data[next:], []byte("\n"))
			if len(bytes.TrimSpace(following)) == 0 || rawATXHeading(following) {
				if match := rootInlineInstruction.FindSubmatchIndex(prose); match != nil {
					for i := 2; i < len(match); i += 2 {
						if match[i] >= 0 {
							instructions = append(instructions, sourceSpan{line.start + match[i], line.start + match[i+1]})
						}
					}
				}
			}
		}
	})

	fences := make(map[ast.Node]markdownFence)
	// Use the pinned CommonMark parser order with exactly one fence parser
	// and one HTML parser, so a declined invalid tag is not retried.
	md := parser.New(parser.WithDefaultParsers(false), parser.WithExtensions(extension.NewGFMParser()),
		parser.WithBlockParsers(
			util.Prioritized(parser.NewSetextHeadingParser(), 100),
			util.Prioritized(parser.NewThematicBreakParser(), 200),
			util.Prioritized(parser.NewListParser(), 300),
			util.Prioritized(parser.NewListItemParser(), 400),
			util.Prioritized(parser.NewCodeBlockParser(), 500),
			util.Prioritized(parser.NewATXHeadingParser(), 600),
			util.Prioritized[parser.BlockParser](fenceObserver{parser.NewFencedCodeBlockParser(), fences}, 700),
			util.Prioritized(parser.NewBlockquoteParser(), 800),
			util.Prioritized[parser.BlockParser](markdownHTML{parser.NewHTMLBlockParser()}, 900),
			util.Prioritized(parser.NewParagraphParser(), 1000),
		),
		parser.WithInlineParsers(
			util.Prioritized(parser.NewCodeSpanParser(), 100),
			util.Prioritized(parser.NewLinkParser(), 200),
			util.Prioritized(parser.NewAutoLinkParser(), 300),
			util.Prioritized(parser.NewRawHTMLParser(), 400),
			util.Prioritized(parser.NewEmphasisParser(), 500),
		),
		// Capture raw lines before a link definition or GFM table consumes them.
		parser.WithParagraphTransformers(
			util.Prioritized[parser.ParagraphTransformer](observe, 50),
			util.Prioritized(parser.LinkReferenceParagraphTransformer, 100),
		))
	doc := md.Parse(data)
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.Blockquote:
			return ast.WalkSkipChildren, nil
		case *ast.Heading:
			if n.HeadingKind == ast.HeadingKindATX {
				line, _ := markdownLine(data, n.Pos())
				inlineCommands(data[line.start:line.end], line.start, emitCode)
			}
			// Setext heading lines were observed as a paragraph.
		case *ast.CodeBlock:
			if f, ok := fences[n]; ok {
				at := f.body.start
				for raw := range bytes.SplitAfterSeq(data[at:f.body.end], []byte("\n")) {
					if len(raw) != 0 {
						emitCode(sourceSpan{at, at + len(fenceLineContent(raw))})
						at += len(raw)
					}
				}
				if f.marker >= frontmatterEnd {
					opener, _ := markdownLine(data, f.marker)
					info := bytes.TrimSpace(bytes.TrimLeft(data[f.marker:opener.end], string(data[f.marker])))
					switch string(info) {
					case "sh", "shell", "bash":
						shellCode(f.body)
						if f.body.complete && n.Parent().Kind() == ast.KindDocument && followsRootIntro(data, opener.start, intros) {
							instructions = append(instructions, trimmedSpan(data[f.body.start:f.body.end], f.body.start))
						}
					}
				}
			} else {
				for _, seg := range n.Value.Segments() {
					line, _ := markdownLine(data, seg.Stop-1)
					emitCode(line)
				}
			}
		}
		return ast.WalkContinue, nil
	})
	byStart := func(a, b sourceSpan) int { return cmp.Compare(a.start, b.start) }
	slices.SortFunc(metadata, byStart)
	for _, s := range metadata {
		code(s)
	}
	slices.SortFunc(instructions, byStart)
	for _, s := range instructions {
		rootInstruction(s)
	}
}

func quotedMarkdown(n ast.Node) bool {
	for n = n.Parent(); n != nil; n = n.Parent() {
		if n.Kind() == ast.KindBlockquote {
			return true
		}
	}
	return false
}

// A CR without a following LF is part of the fence payload.
func fenceLineContent(line []byte) []byte {
	if content, ok := bytes.CutSuffix(line, []byte("\n")); ok {
		return bytes.TrimSuffix(content, []byte("\r"))
	}
	return line
}

// markdownLine returns the whole physical line, without its line ending, and
// the next line's offset. Container prefixes and tabs stay in the source.
func markdownLine(data []byte, at int) (sourceSpan, int) {
	start := bytes.LastIndexByte(data[:at], '\n') + 1
	end, next := len(data), len(data)
	if lf := bytes.IndexByte(data[at:], '\n'); lf >= 0 {
		end = at + lf
		next = end + 1
	}
	if end > start && data[end-1] == '\r' {
		end--
	}
	return sourceSpan{start, end}, next
}

func markdownFrontmatterEnd(data []byte) int {
	if !bytes.HasPrefix(data, []byte("---\n")) && !bytes.HasPrefix(data, []byte("---\r\n")) {
		return 0
	}
	for at := bytes.IndexByte(data, '\n') + 1; at < len(data); {
		line, next := markdownLine(data, at)
		if bytes.Equal(data[line.start:line.end], []byte("---")) {
			return next
		}
		at = next
	}
	return len(data)
}

func followsRootIntro(data []byte, opener int, intros map[int]bool) bool {
	for at := opener; at > 0; {
		line, _ := markdownLine(data, at-1)
		if len(bytes.Trim(data[line.start:line.end], " \t")) != 0 {
			return intros[line.start]
		}
		at = line.start
	}
	return false
}

const checkoutRoot = "the root of the checkout containing this file"

var rootFenceIntro = regexp.MustCompile(`(?i)^(?:(?:from|at) ` + checkoutRoot + `(?:, run)?|run(?: this command| the following command)? from ` + checkoutRoot + `):$`)
var rootInlineInstruction = regexp.MustCompile("(?i)^(?:(?:from|at) " + checkoutRoot + ", run `([^`]+)`|run `([^`]+)` from " + checkoutRoot + ")(?: to validate the (?:package|plugin))?\\.?$")

func trimmedSpan(body []byte, offset int) sourceSpan {
	left := bytes.TrimLeft(body, " \t\r\n")
	start := offset + len(body) - len(left)
	return sourceSpan{start, start + len(bytes.TrimRight(left, " \t\r\n"))}
}

// The adjacency check is intentionally about the raw next line, not whether
// a nested or indented heading was recognized by the parser.
func rawATXHeading(line []byte) bool {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	return n >= 1 && n <= 6 && (n == len(line) || line[n] == ' ' || line[n] == '\t')
}

// A code span is an operation when it holds more than one word. A lone path or
// name is a mention that stays with the prose around it.
func inlineCommands(line []byte, offset int, code func(sourceSpan)) {
	for i := 0; i < len(line); {
		if line[i] != '`' {
			i++
			continue
		}
		n := 0
		for i+n < len(line) && line[i+n] == '`' {
			n++
		}
		start, end := i+n, -1
		for j := start; j < len(line) && end < 0; {
			if line[j] != '`' {
				j++
				continue
			}
			m := 0
			for j+m < len(line) && line[j+m] == '`' {
				m++
			}
			if m == n {
				end = j
			}
			j += m
		}
		if end < 0 {
			i = start
			continue
		}
		if span := bytes.TrimSpace(line[start:end]); bytes.ContainsAny(span, " \t") {
			code(sourceSpan{offset + start, offset + end})
		}
		i = end + n
	}
}
