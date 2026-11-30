package producerconvert

import (
	"bytes"
	"regexp"
)

// markdownCode returns the literal code a Markdown instruction asks a reader to
// run: fenced code blocks, indented code blocks and inline code spans holding a
// command with arguments. In stamped history, keep even single-name spans
// unless their context establishes an inert mention. List items are followed far enough to
// keep their continuation paragraphs out of the indented form; block quotes and
// raw HTML are not interpreted.
func markdownCode(data []byte, released bool) []byte {
	// Mask non-code while retaining source offsets for diagnostics.
	code := bytes.Clone(data)
	blankText(code)
	var fence []byte
	var htmlEnd []byte
	quoted := false
	var items []int // content columns of the open list items
	indented, blockStart := false, true
	offset, inlineStart := 0, -1
	flushInline := func(end int) {
		if inlineStart >= 0 {
			projectInlineCode(data[inlineStart:end], code[inlineStart:end], released)
			inlineStart = -1
		}
	}
	for _, raw := range bytes.Split(data, []byte("\n")) {
		start := offset
		projected := code[start : start+len(raw)]
		offset += len(raw) + 1
		line := bytes.TrimRight(raw, "\r")
		content := bytes.TrimLeft(line, " \t")
		indent := columns(line[:len(line)-len(content)])
		if htmlEnd != nil {
			if len(content) == 0 || bytes.Contains(bytes.ToLower(content), htmlEnd) {
				htmlEnd, blockStart = nil, true
			}
			continue
		}
		if fence != nil {
			if indent-listColumn(items) <= 3 && closesFence(content, fence) {
				fence, blockStart = nil, true
				continue
			}
			copy(projected, line)
			continue
		}
		if indented {
			if len(content) == 0 || indent >= listColumn(items)+4 {
				copy(projected, line)
				continue
			}
			indented = false
		}
		if len(content) == 0 {
			flushInline(start)
			blockStart, quoted = true, false
			continue
		}
		for len(items) > 0 && indent < items[len(items)-1] {
			items = items[:len(items)-1]
		}
		base := listColumn(items)
		if indent-base <= 3 {
			if opened := openFence(content); opened != nil {
				flushInline(start)
				fence = opened
				continue
			}
		}
		if blockStart && indent >= base+4 {
			flushInline(start)
			indented, blockStart = true, false
			copy(projected, line)
			continue
		}
		if thematicBreak(content) {
			flushInline(start)
			blockStart = true
			continue
		}
		if width := listMarker(content); width > 0 {
			flushInline(start)
			items = append(items, indent+width)
			content = content[min(width, len(content)):]
			if opened := openFence(content); opened != nil {
				fence = opened
				continue
			}
		}
		if bytes.HasPrefix(content, []byte(">")) {
			flushInline(start)
			quoted, blockStart = true, true
			continue
		}
		if quoted && !heading(content) {
			// A paragraph may lazily continue a quote without another marker.
			continue
		}
		quoted = false
		if end := rawHTMLEnd(content); end != nil {
			flushInline(start)
			if !bytes.Contains(bytes.ToLower(content), end) {
				htmlEnd = end
			}
			blockStart = true
			continue
		}
		blockStart = heading(content)
		if blockStart {
			flushInline(start)
		}
		if inlineStart < 0 {
			inlineStart = start + len(line) - len(content)
		}
		if blockStart {
			flushInline(start + len(line))
		}
	}
	flushInline(len(data))
	return code
}

func blankText(data []byte) {
	for i, b := range data {
		if b != '\n' {
			data[i] = ' '
		}
	}
}

var rawHTMLTag = regexp.MustCompile(`^</?([A-Za-z][A-Za-z0-9-]*)(?:[\t />]|$)`)

func rawHTMLEnd(content []byte) []byte {
	for _, delimiters := range [][2]string{{"<!--", "-->"}, {"<?", "?>"}, {"<![CDATA[", "]]>"}, {"<!", ">"}} {
		if bytes.HasPrefix(content, []byte(delimiters[0])) {
			return []byte(delimiters[1])
		}
	}
	if match := rawHTMLTag.FindSubmatch(content); match != nil {
		if bytes.HasPrefix(content, []byte("</")) || bytes.HasSuffix(content, []byte("/>")) {
			return []byte(">")
		}
		return append(append([]byte("</"), bytes.ToLower(match[1])...), '>')
	}
	return nil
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

// A release stamp does not make runnable code historical. Recognize only
// bounded prose roles for inert references, not verbs that introduce commands.
// An unrecognized span goes through the ordinary operation and owned-path
// checks instead of being silently preserved.
var historicalList = regexp.MustCompile("(?is)^Used `[^`]+`(?:,\\s*(?:and\\s+)?(?:`[^`]+`|[^\\s,`]+))+ in earlier releases\\.$")
var historicalRoles = []struct {
	before, after *regexp.Regexp
	namesOnly     bool
}{
	{regexp.MustCompile(`(?i)\b(?:limit|under the [\d,]+)\s+$`), regexp.MustCompile(`(?i)^\s+(?:recommended changed|recommends)\.`), false},
	{regexp.MustCompile(`(?i)\bfiles\s+$`), regexp.MustCompile(`(?i)^\s+regenerates\s*\(`), false},
	{regexp.MustCompile(`(?i)\b(?:previously used|with the plugin-mount path)\s+$`), regexp.MustCompile(`^\.`), true},
	{regexp.MustCompile(`(?i)\bonly\s+$`), regexp.MustCompile(`(?i)^\s+stays committed[.;]`), true},
	{regexp.MustCompile(`(?i)\bsecret is scoped to\s+$`), regexp.MustCompile(`(?i)^\s+rather than\s+`), true},
	{regexp.MustCompile(`(?i)^migrate the manifest from the legacy\s+$`), regexp.MustCompile(`(?i)^\s+to the \w+ plugin form \(`), true},
	{regexp.MustCompile(`(?i)^migrate the manifest from the legacy [^\n]+ plugin form \($`), regexp.MustCompile(`^\)\.`), true},
}

func projectInlineCode(line, projected []byte, released bool) {
	inertList := released && historicalList.Match(bytes.TrimSpace(line))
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
		span := bytes.TrimSpace(line[start:end])
		arguments := bytes.ContainsAny(span, " \t\r\n")
		inert := inertList
		if released && !inert {
			for _, role := range historicalRoles {
				if (!role.namesOnly || !arguments) && role.before.Match(line[:i]) && role.after.Match(line[end+n:]) {
					inert = true
					break
				}
			}
		}
		if released && !inert || !released && arguments {
			copy(projected[i:end+n], line[i:end+n])
			if released {
				// The closing delimiter is not part of a bare command.
				blankText(projected[end : end+n])
			}
			// CommonMark renders a line ending inside a code span as a space.
			// Leave byte offsets unchanged so diagnostics can use the source.
			for j := start; j < end; j++ {
				if projected[j] == '\r' || projected[j] == '\n' {
					projected[j] = ' '
				}
			}
		}
		i = end + n
	}
}
