package producerconvert

import (
	"bytes"
	"regexp"
)

type sourceSpan struct{ start, end int }

type shellSpan struct {
	sourceSpan
	complete bool
}

// scanMarkdown locates code in source bytes. Only an explicit root instruction
// paired with a standalone inline command or a closed, single-command shell
// fence supplies enough context to replace an invocation.
func scanMarkdown(data []byte, code, rootInstruction func(sourceSpan), shellCode func(shellSpan)) {
	var fence []byte
	fenceStart := 0
	rootFence, shellFence := false, false
	var htmlEnd []byte
	html := false
	quoted := false
	frontmatter := bytes.HasPrefix(data, []byte("---\n")) || bytes.HasPrefix(data, []byte("---\r\n"))
	var items []int // content columns of the open list items
	indented, blockStart := false, true
	paragraph := false // HTML paragraph state, separate from root-instruction eligibility
	rootLead := false
	offset := 0
	for raw := range bytes.SplitSeq(data, []byte("\n")) {
		continuingParagraph := paragraph
		paragraph = false
		start := offset
		offset += len(raw) + 1
		line := bytes.TrimRight(raw, "\r")
		if frontmatter && start > 0 && bytes.Equal(line, []byte("---")) {
			frontmatter = false
		}
		content := bytes.TrimLeft(line, " \t")
		indent := columns(line[:len(line)-len(content)])
		if html {
			// A raw block cannot lazily continue outside its list item.
			leftItem := len(content) != 0 && indent < listColumn(items)
			if leftItem || htmlEnd == nil && len(content) == 0 || htmlEnd != nil && bytes.Contains(bytes.ToLower(content), htmlEnd) {
				html, blockStart = false, true
			}
			if !leftItem {
				continue
			}
		}
		if fence != nil {
			if indent-listColumn(items) <= 3 && closesFence(content, fence) {
				if shellFence {
					shellCode(shellSpan{sourceSpan{fenceStart, start}, true})
				}
				if rootFence {
					rootInstruction(trimmedSpan(data[fenceStart:start], fenceStart))
				}
				fence, blockStart = nil, true
				continue
			}
			code(sourceSpan{start, start + len(line)})
			continue
		}
		if indented {
			if len(content) == 0 || indent >= listColumn(items)+4 {
				code(sourceSpan{start, start + len(line)})
				continue
			}
			indented = false
		}
		if len(content) == 0 {
			blockStart, quoted = true, false
			continue
		}
		sameItem := indent >= listColumn(items)
		for len(items) > 0 && indent < items[len(items)-1] {
			items = items[:len(items)-1]
		}
		base := listColumn(items)
		if indent-base <= 3 {
			if opened := openFence(content); opened != nil {
				fence = opened
				info := string(bytes.TrimSpace(content[len(opened):]))
				shellFence = !quoted && !frontmatter && (info == "sh" || info == "shell" || info == "bash")
				rootFence = rootLead && base == 0 && shellFence
				fenceStart, rootLead = offset, false
				continue
			}
		}
		rootLead = false
		if blockStart && indent >= base+4 {
			indented, blockStart = true, false
			code(sourceSpan{start, start + len(line)})
			continue
		}
		if thematicBreak(content) {
			blockStart = true
			continue
		}
		if width := listMarker(content); width > 0 {
			items = append(items, indent+width)
			content = content[min(width, len(content)):]
			continuingParagraph = false
		}
		if bytes.HasPrefix(content, []byte(">")) {
			quoted, blockStart = true, true
			continue
		}
		if quoted && !heading(content) {
			// A paragraph may lazily continue a quote without another marker.
			continue
		}
		quoted = false
		if indent-base <= 3 {
			if end, ok := rawHTMLBlock(content, !continuingParagraph); ok {
				htmlEnd = end
				html = end == nil || !bytes.Contains(bytes.ToLower(content), end)
				blockStart = true
				continue
			}
		}
		proseStart := blockStart && !frontmatter && len(items) == 0 && indent == 0
		blockStart = heading(content)
		paragraph = !blockStart && len(content) != 0
		if paragraph && continuingParagraph && sameItem && indent-base <= 3 && (content[0] == '=' || content[0] == '-') {
			// A Setext underline ends a paragraph for HTML block detection.
			paragraph = len(bytes.TrimRight(bytes.TrimLeft(content, string(content[0])), " \t")) != 0
		}
		if proseStart {
			prose := bytes.TrimRight(content, " \t")
			rootLead = rootFenceIntro.Match(prose)
			following, _, _ := bytes.Cut(data[min(offset, len(data)):], []byte("\n"))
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
		inlineCommands(content, start+len(line)-len(content), code)
	}
	if fence != nil && shellFence {
		shellCode(shellSpan{sourceSpan{min(fenceStart, len(data)), len(data)}, false})
	}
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

func columns(prefix []byte) int {
	width := 0
	for _, b := range prefix {
		if b == '\t' {
			width += 4 - width%4
		} else {
			width++
		}
	}
	return width
}

func listColumn(items []int) int {
	if len(items) == 0 {
		return 0
	}
	return items[len(items)-1]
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
	return n >= len(fence) && len(bytes.TrimSpace(content[n:])) == 0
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

// listMarker returns the width of a bullet or ordered marker with its
// following spaces, or zero when the line does not open a list item.
func listMarker(content []byte) int {
	n := 0
	switch content[0] {
	case '-', '+', '*':
		n = 1
	default:
		for n < len(content) && n < 9 && content[n] >= '0' && content[n] <= '9' {
			n++
		}
		if n == 0 || n == len(content) || content[n] != '.' && content[n] != ')' {
			return 0
		}
		n++
	}
	if n == len(content) {
		return n + 1
	}
	if content[n] != ' ' && content[n] != '\t' {
		return 0
	}
	spaces := 0
	for n+spaces < len(content) && spaces < 4 && content[n+spaces] == ' ' {
		spaces++
	}
	return n + max(spaces, 1)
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
