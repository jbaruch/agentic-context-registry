package packageref

import (
	"bytes"
	"cmp"
	"net/netip"
	"regexp"
	"slices"
	"unicode"
	"unicode/utf8"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	gfm "github.com/yuin/goldmark/v2/extension/ast"
	"github.com/yuin/goldmark/v2/parser"
	"github.com/yuin/goldmark/v2/text"
	"github.com/yuin/goldmark/v2/util"
)

type sourceSpan struct{ start, end int }

// MarkdownFence records the physical opener and body, including whether a
// closing delimiter (rather than EOF or a container exit) ended the fence.
type MarkdownFence struct {
	Marker, Start, End int
	Complete           bool
}

// MarkdownInline retains the source of a parsed code span.
// Goldmark's table transform can replace a span's source indices with an
// owned string. Capture the delimiter range and content before that happens.
type MarkdownInline struct {
	Start, End int
	Content    text.Value
	node       *ast.CodeSpan
}

type inlineObserver struct {
	parser.InlineParser
	spans map[*ast.CodeSpan]MarkdownInline
}

func (o inlineObserver) Parse(parent ast.Node, r text.Reader, pc parser.Context) ast.Node {
	_, start := r.Position()
	n := o.InlineParser.Parse(parent, r, pc)
	if span, ok := n.(*ast.CodeSpan); ok {
		_, end := r.Position()
		o.spans[span] = MarkdownInline{start.Start, end.Start, span.Value, span}
	}
	return n
}

// Decode the copyable text and its source locations together. A folded
// line ending maps to its LF, even when a container prefix follows it.
func (s MarkdownInline) Logical(source []byte) (data []byte, offsets []int) {
	for _, part := range s.Content.Indices() {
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
			data = append(data, b)
			offsets = append(offsets, i)
		}
	}
	if v := data; len(v) > 1 && v[0] == ' ' && v[len(v)-1] == ' ' && len(bytes.Trim(v, " ")) != 0 {
		data = v[1 : len(v)-1]
		offsets = offsets[1 : len(v)-1]
	}
	return data, offsets
}

// A fenced AST node alone does not distinguish an authored closer from EOF
// or a container exit. Track the original body bytes as Goldmark parses.
type fenceObserver struct {
	parser.BlockParser
	fences map[ast.Node]MarkdownFence
}

func (o fenceObserver) Open(parent ast.Node, r text.Reader, pc parser.Context) (ast.Node, parser.State) {
	_, seg := r.Position()
	node, state := o.BlockParser.Open(parent, r, pc)
	if node != nil {
		marker := seg.Start + pc.BlockOffset() - seg.Padding
		o.fences[node] = MarkdownFence{Marker: marker, Start: seg.Stop, End: seg.Stop}
	}
	return node, state
}

func (o fenceObserver) Continue(node ast.Node, r text.Reader, pc parser.Context) parser.State {
	_, seg := r.Position()
	state := o.BlockParser.Continue(node, r, pc)
	f := o.fences[node]
	if state&parser.Close != 0 {
		f.Complete = true
	}
	if state&parser.Continue != 0 {
		f.End = seg.Stop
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
	if !f.Complete && seg.Start == len(data) && seg.Stop == len(data) &&
		f.End < len(data) && len(bytes.Trim(data[f.End:], " \t")) == 0 {
		f.End = len(data)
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
	if observe != nil {
		observe(p)
	}
}

const markdownEmailDomainLabel = `[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?`

// Only linkify the leading host text. GFM otherwise consumes Markdown
// delimiters in the URL suffix before the inline parsers see them.
var (
	markdownLinkifyURL = regexp.MustCompile(`^(?:https?|ftp)://[A-Za-z0-9][A-Za-z0-9.-]*`)
	markdownLinkifyWWW = regexp.MustCompile(`^www\.[A-Za-z0-9][A-Za-z0-9.-]*`)
	// Use Goldmark's email local-part characters except backticks, which
	// must remain visible to the code-span parser.
	markdownLinkifyEmail = regexp.MustCompile(`^[A-Za-z0-9.!#$%&'*+/=?^_{|}~-]{1,64}@` +
		markdownEmailDomainLabel + `(?:\.` + markdownEmailDomainLabel + `)*`)
)

// Record www. attempts before Goldmark validates them. Match the pinned
// Linkify triggers and label check without consuming any input.
type markdownWWWObserver []int

func (*markdownWWWObserver) Trigger() []byte { return []byte{' ', '*', '_', '~', '('} }

func (o *markdownWWWObserver) Parse(_ ast.Node, r text.Reader, pc parser.Context) ast.Node {
	line, segment := r.PeekLine()
	if len(line) == 0 || pc.IsInLinkLabel() {
		return nil
	}
	skip := 0
	switch line[0] {
	case ' ', '*', '_', '~', '(':
		skip = 1
	}
	if bytes.HasPrefix(line[skip:], []byte("www.")) {
		*o = append(*o, segment.Start+skip-segment.Padding)
	}
	return nil
}

// ParseMarkdown parses instruction structure with the shared source mapping.
func ParseMarkdown(data []byte, observe func(*ast.Paragraph)) (ast.Node, map[*ast.CodeSpan]MarkdownInline, map[ast.Node]MarkdownFence) {
	return parseMarkdown(data, observe, nil)
}

func parseMarkdown(data []byte, observe paragraphObserver, www *markdownWWWObserver) (ast.Node, map[*ast.CodeSpan]MarkdownInline, map[ast.Node]MarkdownFence) {
	fences := make(map[ast.Node]MarkdownFence)
	spans := make(map[*ast.CodeSpan]MarkdownInline)
	inlineParsers := []util.PrioritizedValue[parser.InlineParser]{
		util.Prioritized[parser.InlineParser](inlineObserver{parser.NewCodeSpanParser(), spans}, 100),
		util.Prioritized(parser.NewLinkParser(), 200),
		util.Prioritized(parser.NewAutoLinkParser(), 300),
		util.Prioritized(parser.NewRawHTMLParser(), 400),
		util.Prioritized(parser.NewEmphasisParser(), 500),
	}
	linkify := []extension.LinkifyParserOption{extension.WithURLRegexp(markdownLinkifyURL), extension.WithWWWRegexp(markdownLinkifyWWW)}
	if www != nil {
		inlineParsers = append(inlineParsers, util.Prioritized[parser.InlineParser](www, 998)) // Linkify runs at 999.
		linkify = append(linkify, extension.WithEmailRegexp(markdownLinkifyEmail))
	}
	// Use the pinned CommonMark parser order with exactly one fence parser
	// and one HTML parser, so a declined invalid tag is not retried.
	md := parser.New(parser.WithDefaultParsers(false), parser.WithExtensions(
		extension.NewLinkifyParser(linkify...),
		extension.NewTableParser(), extension.NewStrikethroughParser(), extension.NewTaskListItemParser(),
	),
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
		parser.WithInlineParsers(inlineParsers...),
		// Capture standalone root wording before paragraph transformations.
		parser.WithParagraphTransformers(
			util.Prioritized[parser.ParagraphTransformer](observe, 50),
			util.Prioritized(parser.LinkReferenceParagraphTransformer, 100),
		))
	return md.Parse(markdownParserView(data)), spans, fences
}

// MarkdownFileRanges uses the same parser as instruction checks, but code in
// quotes and visible labels has the same path eligibility as ordinary prose.
func MarkdownFileRanges(data []byte) []MarkdownRange {
	var www markdownWWWObserver
	doc, spans, _ := parseMarkdown(data, nil, &www)
	var ranges []MarkdownRange
	run := sourceSpan{start: -1}
	var code []MarkdownInline
	anchor := func(start, end int) {
		if run.start < 0 {
			run.start = start
		}
		run.end = max(run.end, end)
	}
	flush := func() {
		if run.start >= 0 {
			// The observer visits source in order. Ignore attempts outside
			// the final prose and code runs.
			for len(www) > 0 && www[0] < run.start {
				www = www[1:]
			}
			ranges = appendMarkdownRunRanges(ranges, data, run, code, www)
		}
		run, code = sourceSpan{start: -1}, code[:0]
	}
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		// Do not read across parser-owned boundaries. Inside a run, use
		// original bytes across text splits and inline formatting.
		if _, block := n.(ast.BlockNode); block || n.Kind() == ast.KindLink || n.Kind() == ast.KindImage {
			flush()
		}
		if !entering {
			return ast.WalkContinue, nil
		}
		var destination text.Index
		var attached bool
		switch n := n.(type) {
		case *ast.Text:
			if prose := n.Value.Index(); !prose.IsEmpty() {
				anchor(prose.Start, prose.Stop)
			}
		case *ast.AutoLink:
			link := n.Text.Index()
			if link.IsEmpty() {
				break
			}
			if data[link.Start] == '<' {
				flush()
				break
			}
			anchor(link.Start, link.Stop)
		case *ast.RawHTML:
			flush()
		case *ast.CodeSpan:
			span := spans[n]
			anchor(span.Start, span.End)
			code = append(code, span)
		case *ast.Link:
			if n.Reference == nil {
				destination = n.Destination.Index()
				attached = markdownLinkAttached(data, ranges, n.Pos())
			}
		case *ast.Image:
			if n.Reference == nil {
				destination = n.Destination.Index()
				attached = markdownLinkAttached(data, ranges, n.Pos())
			}
		case *ast.LinkReferenceDefinition:
			destination = n.Destination.Index()
		}
		if !destination.IsEmpty() {
			ranges = append(ranges, MarkdownRange{Start: destination.Start, End: destination.Stop, Kind: MarkdownDestination, attached: attached})
		}
		return ast.WalkContinue, nil
	})
	slices.SortFunc(ranges, func(a, b MarkdownRange) int { return cmp.Compare(a.Start, b.Start) })
	return ranges
}

const markdownReferenceSpace = " \t\r\n\v\f"

type markdownURLState uint8

const (
	markdownURLUnclaimed markdownURLState = iota
	markdownURLAccepted
	markdownURLRejected
)

func appendMarkdownRunRanges(ranges []MarkdownRange, data []byte, run sourceSpan, code []MarkdownInline, www []int) []MarkdownRange {
	start := run.start
	ownership := markdownURLUnclaimed
	// Only prose can claim a token, and neither an accepted nor a rejected
	// attempt can be displaced by a suffix of the same token.
	prose := func(end int) {
		for start < end {
			stop := end
			if space := bytes.IndexAny(data[start:end], markdownReferenceSpace); space >= 0 {
				stop = start + space
			}
			for len(www) > 0 && www[0] < start {
				www = www[1:]
			}
			if ownership == markdownURLAccepted {
				ranges[len(ranges)-1].End = stop
			} else if ownership == markdownURLUnclaimed && start < stop {
				wwwStart := stop
				if len(www) > 0 {
					wwwStart = min(www[0], stop)
				}
				var seed int
				seed, ownership = markdownURLAttempt(data[start:stop], wwwStart-start)
				if ownership == markdownURLAccepted {
					ranges = append(ranges, MarkdownRange{Start: start + seed, End: stop, Kind: MarkdownOpaque})
				}
			}
			start = stop
			if stop < end {
				start++
				ownership = markdownURLUnclaimed
			}
		}
	}
	for _, span := range code {
		prose(span.Start)
		if ownership == markdownURLAccepted {
			ranges[len(ranges)-1].End = span.End
		} else {
			decoded, offsets := span.Logical(data)
			// A parser boundary (e.g. a label or cell) or a rejected URL
			// attempt leaves actual Markdown code visible. Otherwise do
			// not rebase an opener attached to the preceding word.
			attached := ownership != markdownURLRejected && markdownWordBefore(data[run.start:span.Start])
			// Literal tilde and hash prefixes never introduce the first
			// operand, even when the parser owns the surrounding markup.
			if span.Start > 0 && (data[span.Start-1] == '~' || data[span.Start-1] == '#') {
				attached = true
			}
			r := MarkdownRange{Start: span.Start, End: span.End, Kind: MarkdownCode, Decoded: decoded, Offsets: offsets, attached: attached}
			for parent := span.node.Parent(); parent != nil; parent = parent.Parent() {
				if parent.Kind() == gfm.KindTableCell {
					r.TableCell = true
					break
				}
			}
			ranges = append(ranges, r)
		}
		// Raw whitespace ends ownership for later openers without splitting
		// this code span.
		if ownership != markdownURLUnclaimed && bytes.ContainsAny(data[span.Start:span.End], markdownReferenceSpace) {
			ownership = markdownURLUnclaimed
		}
		start = span.End
	}
	prose(run.end)
	return ranges
}

func markdownWordBefore(prefix []byte) bool {
	// Emphasis between a word and the delimiter does not create a boundary.
	// Ordinary punctuation such as an em dash does.
	plain := bytes.TrimRight(prefix, "*_")
	if len(plain) < len(prefix) && bytes.HasSuffix(plain, []byte{'\\'}) {
		return true // Escaped emphasis is literal, not a boundary.
	}
	r, _ := utf8.DecodeLastRune(plain)
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r)
}

func markdownLinkAttached(data []byte, ranges []MarkdownRange, opener int) bool {
	if len(ranges) != 0 {
		prior := ranges[len(ranges)-1]
		if prior.Kind == MarkdownOpaque && prior.End == opener {
			return true // The label starts inside a recognized bare URL.
		}
	}
	return markdownWordBefore(data[:opener])
}

// The first candidate owns the token even when its authority is rejected.
// Check only the authority: the path can contain Markdown and backticks.
// www is the offset of the first observed www. attempt, or len(raw) if absent.
func markdownURLAttempt(raw []byte, www int) (int, markdownURLState) {
	const separator = "://"
	letter := func(b byte) bool { return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' }
	for start := 0; start < len(raw) && start <= www; {
		end := start
		for end < len(raw) {
			b := raw[end]
			if !letter(b) && !(b >= '0' && b <= '9') && b != '+' && b != '-' && b != '.' {
				break
			}
			end++
		}
		if end > start && bytes.HasPrefix(raw[end:], []byte(separator)) {
			if letter(raw[start]) && markdownURLAuthority(raw[end+len(separator):], bytes.EqualFold(raw[start:end], []byte("file"))) {
				return start, markdownURLAccepted
			}
			return start, markdownURLRejected
		}
		start = end + 1
	}
	if www == len(raw) {
		return 0, markdownURLUnclaimed
	}
	if parser.ScanDomain(raw[www:]) > len("www.") && markdownURLAuthority(raw[www:], false) {
		return www, markdownURLAccepted
	}
	return www, markdownURLRejected
}

const uriEscape = `%[0-9A-Fa-f]{2}`

// RFC 3987 ucschar, allowed in internationalized registered names and userinfo.
const iriUCSChar = `\x{A0}-\x{D7FF}\x{F900}-\x{FDCF}\x{FDF0}-\x{FFEF}` +
	`\x{10000}-\x{1FFFD}\x{20000}-\x{2FFFD}\x{30000}-\x{3FFFD}\x{40000}-\x{4FFFD}` +
	`\x{50000}-\x{5FFFD}\x{60000}-\x{6FFFD}\x{70000}-\x{7FFFD}\x{80000}-\x{8FFFD}` +
	`\x{90000}-\x{9FFFD}\x{A0000}-\x{AFFFD}\x{B0000}-\x{BFFFD}\x{C0000}-\x{CFFFD}` +
	`\x{D0000}-\x{DFFFD}\x{E1000}-\x{EFFFD}`

var (
	// RFC 3986 authority allows userinfo and port. A bracketed host is
	// checked separately so a stray bracket or bare IPv6 cannot pass.
	uriAuthority = regexp.MustCompile(`^(?:(?:[-A-Za-z0-9._~!$&'()*+,;=:` + iriUCSChar + `]|` + uriEscape + `)*@)?` +
		`(?:(?:[-A-Za-z0-9._~!$&'()*+,;=` + iriUCSChar + `]|` + uriEscape + `)+|\[([^\[\]]+)\])(?::[0-9]*)?$`)
	uriIPvFuture = regexp.MustCompile(`^[Vv][0-9A-Fa-f]+\.[A-Za-z0-9._~!$&'()*+,;=:-]+$`)
	uriZoneID    = regexp.MustCompile(`^(?:[A-Za-z0-9._~-]|` + uriEscape + `)+$`)
)

func markdownURLAuthority(raw []byte, localFile bool) bool {
	end := bytes.IndexAny(raw, "/?#")
	if end == 0 {
		return localFile && raw[0] == '/'
	}
	if end < 0 {
		end = len(raw)
	}
	m := uriAuthority.FindSubmatch(raw[:end])
	if m == nil || len(m[1]) == 0 {
		return m != nil
	}
	if uriIPvFuture.Match(m[1]) {
		return true
	}
	addr, zone, scoped := bytes.Cut(m[1], []byte("%25"))
	ip, err := netip.ParseAddr(string(addr))
	return err == nil && ip.Is6() && ip.Zone() == "" && (!scoped || uriZoneID.Match(zone))
}

// A CR without a following LF is part of the payload.
func physicalLineContent(line []byte) []byte {
	if content, ok := bytes.CutSuffix(line, []byte("\n")); ok {
		return bytes.TrimSuffix(content, []byte("\r"))
	}
	return line
}

// MarkdownLine returns the whole physical line, without its line ending, and
// the next line's offset. Container prefixes and tabs stay in the source.
func MarkdownLine(data []byte, at int) (start, end, next int) {
	start = bytes.LastIndexByte(data[:at], '\n') + 1
	next = len(data)
	if lf := bytes.IndexByte(data[at:], '\n'); lf >= 0 {
		next = at + lf + 1
	}
	return start, start + len(physicalLineContent(data[start:next])), next
}

// Goldmark treats CR as whitespace even when it is payload. Keep its tag
// parsing unchanged: Markdown prefixes cannot consume '<', and a line with
// '<' cannot be blank or a fence closer. Source spans still use the raw bytes.
func markdownParserView(data []byte) []byte {
	view := data
	cloned := false
	for at := 0; at < len(data); {
		start, end, next := MarkdownLine(data, at)
		for i := start; i < end && data[i] != '<'; i++ {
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
