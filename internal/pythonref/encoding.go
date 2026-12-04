package pythonref

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf8"
)

var pythonEncodingCookie = regexp.MustCompile(`^[ \t\f]*#.*?coding[:=][ \t]*([-_.A-Za-z0-9]+)`)
var pythonShebang = regexp.MustCompile(`^[ \t]*(?:/bin/|/usr/bin/|/usr/local/bin/|/usr/bin/env[ \t]+)python(?:3(?:\.[0-9]+)?)?[ \t]*$`)

const BOM = "\xef\xbb\xbf"

func SupportedInterpreter(raw []byte) bool {
	line, _ := pythonPhysicalLine(bytes.TrimPrefix(raw, []byte(BOM)))
	interpreter, hasShebang := bytes.CutPrefix(line, []byte("#!"))
	// Require a direct Python invocation, without interpreter or env options.
	return !hasShebang || pythonShebang.Match(interpreter)
}

type Encoding struct {
	Span
	Name string
}

// Python recognizes LF, CRLF and bare CR as physical line endings.
func pythonPhysicalLine(data []byte) (line []byte, width int) {
	end := bytes.IndexAny(data, "\r\n")
	if end < 0 {
		return data, len(data)
	}
	width = end + 1
	if bytes.HasPrefix(data[end:], []byte("\r\n")) {
		width++
	}
	return data[:end], width
}

func ActiveEncoding(raw []byte) Encoding {
	offset := len(raw) - len(bytes.TrimPrefix(raw, []byte(BOM)))
	for i := 0; i < 2 && offset < len(raw); i++ {
		line, width := pythonPhysicalLine(raw[offset:])
		// The first declaration wins. A second-line declaration is active
		// only when the first line was blank or a comment without a cookie.
		if match := pythonEncodingCookie.FindSubmatch(line); match != nil {
			return Encoding{Span{offset, offset + width}, strings.ToLower(string(match[1]))}
		}
		text := bytes.TrimLeft(line, " \t\f")
		if len(text) != 0 && text[0] != '#' {
			break
		}
		offset += width
	}
	return Encoding{}
}

// SupportsDocstrings checks the ASCII-compatible source forms that can prove
// a byte-for-byte path splice. Bare CR and NUL cannot use the shared lexer.
func SupportsDocstrings(raw []byte) bool {
	if !utf8.Valid(raw) || bytes.ContainsRune(raw, 0) || !SupportedInterpreter(raw) {
		return false
	}
	for i, b := range raw {
		if b == '\r' && (i+1 == len(raw) || raw[i+1] != '\n') {
			return false
		}
	}
	switch ActiveEncoding(raw).Name {
	case "", "utf-8", "utf8", "utf_8":
		return true
	case "ascii":
		return strings.IndexFunc(string(raw), func(r rune) bool { return r >= utf8.RuneSelf }) < 0
	}
	return false
}
