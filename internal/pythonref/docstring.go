package pythonref

import (
	"bytes"
	"iter"
	"regexp"
	"strings"
)

var pythonName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// Only a physical, undecorated top-level def with simple positional names
// opens a docstring slot. The suite proof consumes it on entry, independently
// of the function scope inherited by nested statements for fixture handling.
func (s Statement) plainDocstringHeader(data string) bool {
	t := s.Tokens
	word := func(i int) string { return data[t[i].Start:t[i].End] }
	if s.Indent != "" || s.Continued || len(t) < 5 || word(0) != "def" ||
		!plainPythonName(word(1)) || word(2) != "(" || word(len(t)-2) != ")" || word(len(t)-1) != ":" ||
		strings.ContainsAny(data[t[0].Start:t[len(t)-1].End], "\r\n") {
		return false
	}
	seen := make(map[string]bool)
	for i := 3; i < len(t)-2; i++ {
		name := word(i)
		if (i-3)%2 == 1 {
			if name != "," {
				return false
			}
		} else {
			if !plainPythonName(name) || seen[name] {
				return false
			}
			seen[name] = true
		}
	}
	return true
}

func plainPythonName(name string) bool {
	switch name {
	case "False", "None", "True", "__debug__", "and", "as", "assert", "async", "await", "break",
		"class", "continue", "def", "del", "elif", "else", "except", "finally", "for", "from",
		"global", "if", "import", "in", "is", "lambda", "nonlocal", "not", "or", "pass", "raise",
		"return", "try", "while", "with", "yield":
		return false
	}
	return pythonName.MatchString(name)
}

// DocstringBodies finds the first direct statement after a plain function
// header. A real statement consumes the slot even if it is not a literal.
func DocstringBodies(raw []byte) []Span {
	if !SupportsDocstrings(raw) {
		return nil
	}
	data := string(bytes.TrimPrefix(raw, []byte(BOM)))
	base := len(raw) - len(data)
	var bodies []Span
	indents := []int{0}
	pending, block, afterDecorator := false, false, false
	for stmt := range Statements(data, func(Span) {}) {
		if !stmt.Complete || strings.ContainsAny(stmt.Indent, "\t\f") {
			return nil
		}
		t := stmt.Tokens
		first := t[0]
		prevIndent := indents[len(indents)-1]
		width := len(stmt.Indent)
		if block != (width > prevIndent) {
			return nil // an unexpected indent or a header with no body
		}
		if block {
			indents = append(indents, width)
		} else {
			for width < indents[len(indents)-1] {
				indents = indents[:len(indents)-1]
			}
			if width != indents[len(indents)-1] {
				return nil
			}
		}
		if pending && block && !stmt.Continued && len(t) == 1 && first.Ordinary && first.Triple &&
			!strings.ContainsAny(data[first.Body.Start:first.Body.End], "\\\t") {
			// Escape decoding and column-dependent tab expansion can make a
			// raw path edit change more than the path in the observed __doc__.
			bodies = append(bodies, Span{base + first.Body.Start, base + first.Body.End})
		}
		last := t[len(t)-1]
		block = data[last.Start:last.End] == ":"
		pending = stmt.plainDocstringHeader(data) && !afterDecorator
		afterDecorator = stmt.Indent == "" && data[first.Start:first.End] == "@"
	}
	if block {
		return nil
	}
	return bodies
}

// DocstringWords yields contiguous raw words with whitespace on both sides.
// Literal delimiters, punctuation and escapes do not delimit paths here.
func DocstringWords(data string, body Span) iter.Seq[Span] {
	return func(yield func(Span) bool) {
		for i := body.Start; i < body.End; {
			tail := strings.TrimLeft(data[i:body.End], DocstringSpace)
			if tail == "" {
				return
			}
			start := body.End - len(tail)
			i = body.End
			if n := strings.IndexAny(tail, DocstringSpace); n >= 0 {
				i = start + n
			}
			if start > body.Start && i < body.End && !yield(Span{start, i}) {
				return
			}
		}
	}
}

const DocstringSpace = " \t\r\n"
