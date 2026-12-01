package producerconvert

import (
	"bytes"
	"math"
	"regexp"
	"slices"
)

type sourceSpan struct{ start, end int }

type shellSpan struct {
	sourceSpan
	complete bool
}

type markdownLeaf uint8

const (
	markdownNone markdownLeaf = iota
	markdownParagraph
	markdownIndented
	markdownFence
	markdownHTML
)

type markdownPrefix struct {
	indent int  // relative continuation width, or zero for a block quote
	empty  bool // a list marker with no child yet
}

// scanMarkdown locates code in source bytes. Only an explicit root instruction
// paired with a standalone inline command or a closed, single-command shell
// fence supplies enough context to replace an invocation.
func scanMarkdown(data []byte, code, rootInstruction func(sourceSpan), shellCode func(shellSpan)) {
	var prefixes []markdownPrefix
	leaf := markdownNone
	var delimiter []byte // fence run or raw HTML end delimiter
	fenceStart := 0
	rootFence, shellFence := false, false
	finishFence := func(end int, complete bool) {
		if shellFence {
			shellCode(shellSpan{sourceSpan{fenceStart, end}, complete})
		}
		if complete && rootFence {
			rootInstruction(trimmedSpan(data[fenceStart:end], fenceStart))
		}
	}
	frontmatter := bytes.HasPrefix(data, []byte("---\n")) || bytes.HasPrefix(data, []byte("---\r\n"))
	rootLead := false
	offset := 0
	for raw := range bytes.SplitSeq(data, []byte("\n")) {
		start := offset
		if start == len(data) {
			break // SplitSeq also yields an empty segment after a final newline.
		}
		offset = min(start+len(raw)+1, len(data))
		line := bytes.TrimSuffix(raw, []byte("\r"))
		lineSpan := sourceSpan{start, start + len(line)}
		if frontmatter && start > 0 && bytes.Equal(line, []byte("---")) {
			frontmatter = false
		}
		lead := rootLead
		if lead && len(bytes.TrimLeft(line, " \t")) != 0 {
			rootLead = false
		}

		cursor, matched := matchMarkdownPrefixes(line, prefixes)
		content := cursor.spaces(math.MaxInt)
		indent := content.column - cursor.column
		if matched == len(prefixes) {
			switch leaf {
			case markdownFence:
				if indent < 4 && closesFence(content.rest, delimiter) {
					finishFence(start, true)
					leaf = markdownNone
				} else if !quotedMarkdown(prefixes) {
					code(lineSpan)
				}
				continue
			case markdownHTML:
				if delimiter != nil || len(content.rest) != 0 {
					if endsRawHTML(content.rest, delimiter) {
						leaf = markdownNone
					}
					continue
				}
			case markdownIndented:
				if len(content.rest) == 0 || indent >= 4 {
					if !quotedMarkdown(prefixes) {
						code(lineSpan)
					}
					continue
				}
			}
		} else if leaf == markdownFence {
			finishFence(start, false)
		}

		// Classify in the surviving parent. Only prose may keep an unmatched
		// prefix alive. A sibling item does not interrupt the old paragraph,
		// and an accepted prefix starts a fresh child block.
		paragraph := leaf == markdownParagraph && matched == len(prefixes)
		lazy := leaf == markdownParagraph && matched < len(prefixes)
		leaf = markdownNone
		var inline []byte
		rootProse := false
		for len(content.rest) != 0 {
			text := content.rest
			if indent < 4 {
				if paragraph && setextUnderline(text) || thematicBreak(text) {
					break
				}
				next, quote := content.quote()
				var prefix markdownPrefix
				list := false
				if !quote {
					next, list = listItem(content, paragraph)
					if list {
						prefix = markdownPrefix{indent: next.column - cursor.column, empty: len(bytes.TrimLeft(next.rest, " \t")) == 0}
					}
				}
				if quote || list {
					prefixes = append(prefixes[:matched], prefix)
					matched++
					paragraph, lazy = false, false
					cursor = next
					content = cursor.spaces(math.MaxInt)
					indent = content.column - cursor.column
					continue
				}
				if opened := openFence(text); opened != nil {
					leaf, delimiter, fenceStart = markdownFence, opened, offset
					info := string(bytes.TrimSpace(text[len(opened):]))
					shellFence = !quotedMarkdown(prefixes[:matched]) && !frontmatter && (info == "sh" || info == "shell" || info == "bash")
					rootFence = lead && matched == 0 && shellFence
					break
				}
				if end, ok := rawHTMLBlock(text, !paragraph); ok {
					if !endsRawHTML(text, end) {
						leaf, delimiter = markdownHTML, end
					}
					break
				}
				if heading(text) {
					inline = text
					break
				}
			} else if !paragraph && !lazy {
				leaf = markdownIndented
				if !quotedMarkdown(prefixes[:matched]) {
					code(lineSpan)
				}
				break
			}

			leaf, inline = markdownParagraph, text
			if lazy {
				matched = len(prefixes)
			}
			rootProse = !paragraph && !lazy && matched == 0 && indent == 0 && !frontmatter
			break
		}
		prefixes = prefixes[:matched]
		if rootProse {
			prose := bytes.TrimRight(inline, " \t")
			rootLead = rootFenceIntro.Match(prose)
			following, _, _ := bytes.Cut(data[offset:], []byte("\n"))
			if len(bytes.TrimSpace(following)) == 0 || heading(following) {
				if indexes := rootInlineInstruction.FindSubmatchIndex(prose); indexes != nil {
					for i := 2; i < len(indexes); i += 2 {
						if indexes[i] >= 0 {
							rootInstruction(sourceSpan{start + indexes[i], start + indexes[i+1]})
						}
					}
				}
			}
		}
		if inline != nil && !quotedMarkdown(prefixes) {
			inlineCommands(inline, lineSpan.end-len(inline), code)
		}
	}
	if leaf == markdownFence {
		finishFence(len(data), false)
	}
}

func quotedMarkdown(prefixes []markdownPrefix) bool {
	return slices.ContainsFunc(prefixes, func(p markdownPrefix) bool { return p.indent == 0 })
}

// Tabs count toward indentation at four-column stops. A prefix can consume
// only part of a tab, but the projected spans always use the original bytes.
type markdownCursor struct {
	rest            []byte
	column, padding int
}

func (c markdownCursor) spaces(width int) markdownCursor {
	for width > 0 {
		if c.padding == 0 {
			if len(c.rest) == 0 {
				break
			}
			switch c.rest[0] {
			case ' ':
				c.padding = 1
			case '\t':
				c.padding = 4 - c.column%4
			default:
				return c
			}
			c.rest = c.rest[1:]
		}
		n := min(width, c.padding)
		width -= n
		c.column += n
		c.padding -= n
	}
	return c
}

func (c markdownCursor) quote() (markdownCursor, bool) {
	if len(c.rest) == 0 || c.rest[0] != '>' || c.padding != 0 {
		return c, false
	}
	c.rest, c.column = c.rest[1:], c.column+1
	return c.spaces(1), true
}

func matchMarkdownPrefixes(line []byte, prefixes []markdownPrefix) (markdownCursor, int) {
	cursor := markdownCursor{rest: line}
	for i, p := range prefixes {
		if p.indent == 0 {
			if next, ok := cursor.spaces(3).quote(); ok {
				cursor = next
				continue
			}
			return cursor, i
		}
		next := cursor.spaces(p.indent)
		if next.column-cursor.column < p.indent && (len(next.rest) != 0 || p.empty) {
			return cursor, i
		}
		if p.empty && len(bytes.TrimLeft(next.rest, " \t")) != 0 {
			prefixes[i].empty = false
		}
		cursor = next
	}
	return cursor, len(prefixes)
}

const checkoutRoot = "the root of the checkout containing this file"

var rootFenceIntro = regexp.MustCompile(`(?i)^(?:(?:from|at) ` + checkoutRoot + `(?:, run)?|run(?: this command| the following command)? from ` + checkoutRoot + `):$`)
var rootInlineInstruction = regexp.MustCompile("(?i)^(?:(?:from|at) " + checkoutRoot + ", run `([^`]+)`|run `([^`]+)` from " + checkoutRoot + ")(?: to validate the (?:package|plugin))?\\.?$")

func trimmedSpan(body []byte, offset int) sourceSpan {
	left := bytes.TrimLeft(body, " \t\r\n")
	start := offset + len(body) - len(left)
	return sourceSpan{start, start + len(bytes.TrimRight(left, " \t\r\n"))}
}

const htmlTagName = `[A-Za-z][A-Za-z0-9-]*`

var rawHTMLTag = regexp.MustCompile(`^</?(` + htmlTagName + `)([\t >]|/>|$)`)
var standaloneHTMLTag = regexp.MustCompile(`^<(?:/` + htmlTagName + `[ \t]*|` + htmlTagName +
	`(?:[ \t]+[A-Za-z_:][A-Za-z0-9_.:-]*(?:[ \t]*=[ \t]*(?:"[^"]*"|'[^']*'|[^ \t"'=<>\x60]+))?)*[ \t]*/?)>[ \t]*$`)

// Named and delimited blocks can interrupt a paragraph. Other tags must stand
// alone outside a paragraph. A nil end delimiter means the block ends at a
// blank line, not at a closing tag (GFM 4.6).
func rawHTMLBlock(content []byte, allowStandaloneTag bool) ([]byte, bool) {
	if len(content) == 0 || content[0] != '<' {
		return nil, false
	}
	for _, delimiters := range [][2]string{{"<!--", "-->"}, {"<?", "?>"}, {"<![CDATA[", "]]>"}} {
		if bytes.HasPrefix(content, []byte(delimiters[0])) {
			return []byte(delimiters[1]), true
		}
	}
	if len(content) > 2 && content[1] == '!' && (content[2] >= 'A' && content[2] <= 'Z' || content[2] >= 'a' && content[2] <= 'z') {
		return []byte(">"), true
	}
	if match := rawHTMLTag.FindSubmatch(content); match != nil {
		switch tag := string(bytes.ToLower(match[1])); tag {
		case "pre", "script", "style", "textarea":
			if content[1] != '/' {
				if bytes.Equal(match[2], []byte("/>")) {
					return nil, false
				}
				return []byte("</" + tag + ">"), true
			}
		case "address", "article", "aside", "base", "basefont", "blockquote", "body", "caption", "center", "col", "colgroup",
			"dd", "details", "dialog", "dir", "div", "dl", "dt", "fieldset", "figcaption", "figure", "footer", "form", "frame", "frameset",
			"h1", "h2", "h3", "h4", "h5", "h6", "head", "header", "hr", "html", "iframe", "legend", "li", "link", "main", "menu", "menuitem",
			"nav", "noframes", "ol", "optgroup", "option", "p", "param", "section", "source", "summary", "table", "tbody", "td", "tfoot", "th",
			"thead", "title", "tr", "track", "ul":
			return nil, true
		}
		return nil, allowStandaloneTag && standaloneHTMLTag.Match(content)
	}
	return nil, false
}

func endsRawHTML(content, end []byte) bool {
	return end != nil && bytes.Contains(bytes.ToLower(content), end)
}

func openFence(content []byte) []byte {
	if len(content) < 3 || content[0] != '`' && content[0] != '~' {
		return nil
	}
	n := 0
	for n < len(content) && content[n] == content[0] {
		n++
	}
	if n < 3 || content[0] == '`' && bytes.IndexByte(content[n:], '`') >= 0 {
		return nil
	}
	return content[:n]
}

func closesFence(content, fence []byte) bool {
	n := 0
	for n < len(content) && content[n] == fence[0] {
		n++
	}
	return n >= len(fence) && len(bytes.Trim(content[n:], " \t")) == 0
}

func thematicBreak(content []byte) bool {
	marker := content[0]
	if marker != '-' && marker != '*' && marker != '_' {
		return false
	}
	count := 0
	for _, b := range content {
		switch b {
		case marker:
			count++
		case ' ', '\t':
		default:
			return false
		}
	}
	return count >= 3
}

func heading(content []byte) bool {
	n := 0
	for n < len(content) && content[n] == '#' {
		n++
	}
	return n >= 1 && n <= 6 && (n == len(content) || content[n] == ' ' || content[n] == '\t')
}

func setextUnderline(content []byte) bool {
	return (content[0] == '=' || content[0] == '-') &&
		len(bytes.TrimRight(bytes.TrimLeft(content, string(content[0])), " \t")) == 0
}

func listItem(c markdownCursor, paragraph bool) (markdownCursor, bool) {
	text := c.rest
	n := 0
	switch text[0] {
	case '-', '+', '*':
		n = 1
	default:
		for n < len(text) && n < 9 && text[n] >= '0' && text[n] <= '9' {
			n++
		}
		if n == 0 || n == len(text) || text[n] != '.' && text[n] != ')' ||
			paragraph && !bytes.Equal(bytes.TrimLeft(text[:n], "0"), []byte("1")) {
			return c, false
		}
		n++
	}
	if n < len(text) && text[n] != ' ' && text[n] != '\t' {
		return c, false
	}
	c.rest, c.column = text[n:], c.column+n
	blank := len(bytes.TrimLeft(c.rest, " \t")) == 0
	if blank && paragraph {
		return c, false
	}
	next := c.spaces(5)
	if blank || next.column-c.column == 5 {
		// Empty items and items starting with indented code use one column
		// of padding, regardless of the total whitespace after the marker.
		next = c.spaces(1)
		next.column = c.column + 1
	}
	return next, true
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
