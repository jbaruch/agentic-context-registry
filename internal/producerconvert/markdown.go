package producerconvert

import (
	"bytes"
	"cmp"
	"regexp"
	"slices"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	gfm "github.com/yuin/goldmark/v2/extension/ast"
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

// Goldmark's table transform can replace a span's source indices with an
// owned string. Capture the delimiter range and content before that happens.
type markdownInline struct {
	sourceSpan
	content text.Value
	node    *ast.CodeSpan
}

type inlineObserver struct {
	parser.InlineParser
	spans map[*ast.CodeSpan]markdownInline
}

func (o inlineObserver) Parse(parent ast.Node, r text.Reader, pc parser.Context) ast.Node {
	_, start := r.Position()
	n := o.InlineParser.Parse(parent, r, pc)
	if span, ok := n.(*ast.CodeSpan); ok {
		_, end := r.Position()
		o.spans[span] = markdownInline{sourceSpan{start.Start, end.Start}, span.Value, span}
	}
	return n
}

// Decode the copyable text and its source locations together. A folded
// line ending maps to its LF, even when a container prefix follows it.
func (s markdownInline) logical(source []byte) shellSource {
	var logical shellSource
	for _, part := range s.content.Indices() {
		for i := part.Start; i < part.Stop; i++ {
			b := source[i]
			switch {
			case b == '\r' && i+1 < part.Stop && source[i+1] == '\n':
				continue
			case b == '\n':
				b = ' '
			case b == '\\' && s.node.Value.IsOwned() && i+1 < part.Stop && source[i+1] == '|':
				// GFM removed this escape when it replaced the cell value.
				continue
			}
			logical.data = append(logical.data, b)
			logical.offsets = append(logical.offsets, i)
		}
	}
	if v := logical.data; len(v) > 1 && v[0] == ' ' && v[len(v)-1] == ' ' && len(bytes.Trim(v, " ")) != 0 {
		logical.data = v[1 : len(v)-1]
		logical.offsets = logical.offsets[1 : len(v)-1]
	}
	return logical
}

// Map the copyable fence body to the source, folding only physical CRLF.
// Parser padding and virtual newlines keep their source anchors.
func fenceContent(source []byte, lines text.Lines) shellSource {
	var body shellSource
	for _, line := range lines.Segments() {
		for range line.Padding {
			body.data = append(body.data, ' ')
			body.offsets = append(body.offsets, line.Start)
		}
		for i := line.Start; i < line.Stop; i++ {
			b := source[i]
			if b == '\r' && i+1 < line.Stop && source[i+1] == '\n' {
				continue
			}
			body.data = append(body.data, b)
			body.offsets = append(body.offsets, i)
		}
		if line.ForceNewline && line.Len() > 0 && (line.Start == line.Stop || source[line.Stop-1] != '\n') {
			body.data = append(body.data, '\n')
			body.offsets = append(body.offsets, line.Stop)
		}
	}
	return body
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
		f.body.complete = true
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
	lineNumber, seg := r.Position()
	line, _ := r.PeekLine()
	// The parser view preserves the original bytes from the first '<'.
	tag, endTag := bytes.CutPrefix(physicalLineContent(line[pc.BlockOffset():]), []byte("</"))
	// Goldmark v2.1.16 accepts an invalid space between </ and the tag name.
	if endTag && bytes.HasPrefix(tag, []byte(" ")) {
		return nil, parser.NoChildren
	}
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

type paragraphObserver func(*ast.Paragraph)

func (observe paragraphObserver) Transform(p *ast.Paragraph, _ text.Reader, _ parser.Context) {
	observe(p)
}

// scanMarkdown projects parser-owned blocks back to the original bytes. Only
// raw, explicit root instructions may grant authority to replace an invocation.
func scanMarkdown(data []byte, inline func(markdownInline, shellSource, bool), code, rootInstruction func(sourceSpan), shellCode func(shellSpan, shellSource)) {
	var metadata, instructions []sourceSpan
	inlineRoots := make(map[sourceSpan]bool)
	frontmatterEnd := markdownFrontmatterEnd(data)
	intros := make(map[int]bool)
	emitCode := func(s sourceSpan) { metadata = append(metadata, s) }
	observe := paragraphObserver(func(p *ast.Paragraph) {
		if p.Parent().Kind() != ast.KindDocument || len(p.Source()) == 0 {
			return
		}
		start := p.Source()[0].Start
		line, next := markdownLine(data, start)
		if start != line.start || start < frontmatterEnd {
			return
		}
		prose := bytes.TrimRight(data[line.start:line.end], " \t")
		if rootFenceIntro.Match(prose) {
			intros[line.start] = true
		}
		standalone := next == len(data)
		if !standalone {
			following, _ := markdownLine(data, next)
			raw := data[following.start:following.end]
			standalone = len(bytes.Trim(raw, " \t")) == 0 || rawATXHeading(raw)
		}
		if standalone {
			if match := rootInlineInstruction.FindSubmatchIndex(prose); match != nil {
				for i := 2; i < len(match); i += 2 {
					if match[i] >= 0 {
						inlineRoots[sourceSpan{line.start + match[i] - 1, line.start + match[i+1] + 1}] = true
					}
				}
			}
		}
	})

	fences := make(map[ast.Node]markdownFence)
	spans := make(map[*ast.CodeSpan]markdownInline)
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
			util.Prioritized[parser.InlineParser](inlineObserver{parser.NewCodeSpanParser(), spans}, 100),
			util.Prioritized(parser.NewLinkParser(), 200),
			util.Prioritized(parser.NewAutoLinkParser(), 300),
			util.Prioritized(parser.NewRawHTMLParser(), 400),
			util.Prioritized(parser.NewEmphasisParser(), 500),
		),
		// Capture standalone root wording before paragraph transformations.
		parser.WithParagraphTransformers(
			util.Prioritized[parser.ParagraphTransformer](observe, 50),
			util.Prioritized(parser.LinkReferenceParagraphTransformer, 100),
		))
	view := markdownParserView(data)
	doc := md.Parse(view)
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.CodeSpan:
			span := spans[n]
			root := inlineRoots[span.sourceSpan] && n.Parent().Kind() == ast.KindParagraph
			logical := span.logical(data)
			checkMetadata := root || !quotedMarkdown(n) && bytes.ContainsAny(bytes.TrimSpace(logical.data), " \t")
			inline(span, logical, checkMetadata && !hasMarkdownAncestor(n, ast.KindImage))
			parts := span.content.Indices()
			if checkMetadata {
				for _, part := range parts {
					emitCode(sourceSpan{part.Start, part.Stop})
				}
			}
			if root && len(parts) == 1 && parts[0].Start == span.start+1 && parts[0].Stop == span.end-1 {
				instructions = append(instructions, sourceSpan{parts[0].Start, parts[0].Stop})
			}
		case *ast.LinkReferenceDefinition:
			// Reference titles and discarded table cells historically receive
			// directory-component checks only. Neither is a runnable span.
			if !quotedMarkdown(n) {
				for _, part := range n.Title.Indices() {
					inlineCommands(data[part.Start:part.Stop], part.Start, emitCode)
				}
			}
		case *gfm.TableRow:
			if cell := n.LastChild(); cell != nil && !quotedMarkdown(n) {
				if parts := cell.(ast.BlockNode).Source(); len(parts) != 0 {
					start := parts[len(parts)-1].Stop
					line, _ := markdownLine(data, n.Pos())
					if start < line.end {
						inlineCommands(data[start:line.end], start, emitCode)
					}
				}
			}
		case *ast.CodeBlock:
			if quotedMarkdown(n) {
				break
			}
			if f, ok := fences[n]; ok {
				for at := f.body.start; at < f.body.end; {
					line, next := markdownLine(data, at)
					emitCode(line)
					at = next
				}
				if f.marker >= frontmatterEnd {
					opener, _ := markdownLine(data, f.marker)
					info := bytes.Trim(bytes.TrimLeft(data[f.marker:opener.end], string(data[f.marker])), " \t")
					switch string(info) {
					case "sh", "shell", "bash":
						shellCode(f.body, fenceContent(data, n.Value))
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
	return hasMarkdownAncestor(n, ast.KindBlockquote)
}

func hasMarkdownAncestor(n ast.Node, kind ast.NodeKind) bool {
	for n = n.Parent(); n != nil; n = n.Parent() {
		if n.Kind() == kind {
			return true
		}
	}
	return false
}

// A CR without a following LF is part of the payload.
func physicalLineContent(line []byte) []byte {
	if content, ok := bytes.CutSuffix(line, []byte("\n")); ok {
		return bytes.TrimSuffix(content, []byte("\r"))
	}
	return line
}

// markdownLine returns the whole physical line, without its line ending, and
// the next line's offset. Container prefixes and tabs stay in the source.
func markdownLine(data []byte, at int) (sourceSpan, int) {
	start := bytes.LastIndexByte(data[:at], '\n') + 1
	next := len(data)
	if lf := bytes.IndexByte(data[at:], '\n'); lf >= 0 {
		next = at + lf + 1
	}
	return sourceSpan{start, start + len(physicalLineContent(data[start:next]))}, next
}

// Goldmark treats CR as whitespace even when it is payload. Keep its tag
// parsing unchanged: Markdown prefixes cannot consume '<', and a line with
// '<' cannot be blank or a fence closer. Source spans still use the raw bytes.
func markdownParserView(data []byte) []byte {
	view := data
	cloned := false
	for at := 0; at < len(data); {
		line, next := markdownLine(data, at)
		for i := line.start; i < line.end && data[i] != '<'; i++ {
			if data[i] == '\r' {
				if !cloned {
					view = bytes.Clone(data)
					cloned = true
				}
				view[i] = '\x01'
			}
		}
		at = next
	}
	return view
}

func markdownFrontmatterEnd(data []byte) int {
	first, at := markdownLine(data, 0)
	if at == first.end || !bytes.Equal(data[first.start:first.end], []byte("---")) {
		return 0
	}
	for at < len(data) {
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
	start, end := 0, len(body)
	for start < end {
		line, next := markdownLine(body, start)
		if left := bytes.TrimLeft(body[start:line.end], " \t"); len(left) != 0 {
			start = line.end - len(left)
			break
		}
		start = next
	}
	for end > start {
		line, _ := markdownLine(body, end-1)
		from := max(start, line.start)
		if right := bytes.TrimRight(body[from:line.end], " \t"); len(right) != 0 {
			end = from + len(right)
			break
		}
		end = line.start
	}
	return sourceSpan{offset + start, offset + end}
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
