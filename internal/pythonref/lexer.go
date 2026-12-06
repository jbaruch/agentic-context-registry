// Package pythonref proves a small subset of Python source boundaries without executing code.
package pythonref

import (
	"iter"
	"strings"
	"unicode/utf8"
)

type Span struct{ Start, End int }

type Token struct {
	Span
	Body                  Span // nonzero end identifies a quoted token, including an empty string
	Ordinary, Triple      bool
	UnclosedInterpolation bool
	ReplacementRuns       [][]Token // adjacent literals grouped within each replacement expression
}

type Statement struct {
	Indent              string
	Tokens              []Token
	Complete, Continued bool
	Boundary            int // first unproven offset when complete is false
}

// Statements is a lexical proof, not a Python parser. It never
// treats physical lines inside a string or a continued statement as statements.
func Statements(data string, comment func(Span)) iter.Seq[Statement] {
	return func(yield func(Statement) bool) {
		var stmt Statement
		var closers []byte
		finish := func(complete bool, boundary int) bool {
			stmt.Complete = complete
			stmt.Boundary = boundary
			more := complete && len(stmt.Tokens) == 0 || yield(stmt)
			stmt = Statement{}
			return more
		}
		for i := 0; i < len(data); {
			start := i
			switch c := data[i]; c {
			case ' ', '\t', '\f':
				for i < len(data) && strings.ContainsRune(" \t\f", rune(data[i])) {
					i++
				}
				if len(stmt.Tokens) == 0 && !stmt.Continued {
					stmt.Indent = data[start:i]
				}
				continue
			case '#':
				i = LineEnd(data, i)
				comment(Span{start, i})
				continue
			case '\r', '\n':
				i++
				if c == '\r' {
					continue // standalone CR was ruled out by the caller
				}
				if len(closers) == 0 && !finish(true, 0) {
					return
				}
				continue
			case '\\':
				if n := pythonNewlineWidth(data[i+1:]); n != 0 {
					stmt.Continued = true
					i += n + 1
					continue
				}
				finish(false, start)
				return
			case '\'', '"':
				token, next, safe := pythonFixtureString(data, start, start, 0)
				stmt.Tokens = append(stmt.Tokens, token)
				i = next
				if !safe {
					finish(false, start)
					return
				}
				continue
			case '(', '[', '{':
				closers = append(closers, mapPythonCloser(c))
			case ')', ']', '}':
				if len(closers) == 0 || closers[len(closers)-1] != c {
					finish(false, start)
					return
				}
				closers = closers[:len(closers)-1]
			default:
				if pythonWordByte(c) {
					for i < len(data) && pythonWordByte(data[i]) {
						i++
					}
					if i < len(data) && (data[i] == '\'' || data[i] == '"') && pythonStringPrefix(data[start:i]) {
						token, next, safe := pythonFixtureString(data, start, i, 0)
						stmt.Tokens = append(stmt.Tokens, token)
						i = next
						if !safe {
							finish(false, start)
							return
						}
						continue
					}
					stmt.Tokens = append(stmt.Tokens, Token{Span: Span{start, i}})
					continue
				}
			}
			i++
			stmt.Tokens = append(stmt.Tokens, Token{Span: Span{start, i}})
		}
		if len(closers) != 0 {
			finish(false, stmt.Tokens[0].Start)
			return
		}
		finish(true, 0)
	}
}

func LineEnd(data string, start int) int {
	if i := strings.IndexByte(data[start:], '\n'); i >= 0 {
		return start + i
	}
	return len(data)
}

func pythonNewlineWidth(data string) int {
	if strings.HasPrefix(data, "\r\n") {
		return 2
	}
	if strings.HasPrefix(data, "\n") {
		return 1
	}
	return 0
}

func mapPythonCloser(open byte) byte {
	switch open {
	case '(':
		return ')'
	case '[':
		return ']'
	default:
		return '}'
	}
}

func pythonWordByte(c byte) bool {
	return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= utf8.RuneSelf
}

func pythonStringPrefix(prefix string) bool {
	switch strings.ToLower(prefix) {
	case "r", "u", "b", "br", "rb", "f", "fr", "rf", "t", "tr", "rt":
		return true
	}
	return false
}

func pythonFixtureString(data string, start, quote, depth int) (Token, int, bool) {
	delimiter := data[quote : quote+1]
	if strings.HasPrefix(data[quote:], strings.Repeat(delimiter, 3)) {
		delimiter = strings.Repeat(delimiter, 3)
	}
	bodyStart := quote + len(delimiter)
	token := Token{Ordinary: start == quote, Triple: len(delimiter) == 3}
	interpolated := strings.ContainsAny(data[start:quote], "fFtT")
	incomplete := func(i int) (Token, int, bool) {
		token.Span = Span{start, i}
		token.Body = Span{bodyStart, i}
		token.UnclosedInterpolation = interpolated
		return token, i, false
	}
	for i := bodyStart; i < len(data); {
		if strings.HasPrefix(data[i:], delimiter) {
			end := i + len(delimiter)
			token.Span, token.Body = Span{start, end}, Span{bodyStart, i}
			return token, end, true
		}
		switch data[i] {
		case '\\':
			i++
			if interpolated && i < len(data) && (data[i] == '{' || data[i] == '}') {
				continue // a backslash does not escape interpolation braces
			}
			if n := pythonNewlineWidth(data[i:]); n != 0 {
				i += n
				continue
			}
		case '{', '}':
			if interpolated {
				if i+1 < len(data) && data[i+1] == data[i] {
					i += 2
					continue
				}
				if data[i] == '{' {
					if next, runs, ok := pythonInterpolationEnd(data, i+1, delimiter, depth+1); ok {
						token.ReplacementRuns = append(token.ReplacementRuns, runs...)
						i = next
						continue
					}
				}
				return incomplete(i)
			}
		case '\r', '\n':
			if !token.Triple {
				return incomplete(i)
			}
		}
		i++
	}
	return incomplete(len(data))
}

// Find the closing brace without evaluating the field. Quotes and delimiters
// in the expression belong to the field, not the enclosing f- or t-string.
func pythonInterpolationEnd(data string, start int, delimiter string, depth int) (int, [][]Token, bool) {
	if depth > 32 {
		return start, nil, false
	}
	var closers []byte
	var runs [][]Token
	var run []Token
	finishRun := func() {
		if len(run) != 0 {
			runs = append(runs, run)
			run = nil
		}
	}
	format := false
	for i := start; i < len(data); {
		c := data[i]
		if format {
			switch {
			case c == '}':
				return i + 1, runs, true
			case c == '{':
				next, nested, ok := pythonInterpolationEnd(data, i+1, delimiter, depth+1)
				if !ok {
					return i, nil, false
				}
				runs = append(runs, nested...)
				i = next
				continue
			case c == '\\', strings.HasPrefix(data[i:], delimiter),
				len(delimiter) == 1 && (c == '\r' || c == '\n'):
				return i, nil, false // cannot distinguish this format text from the outer literal
			}
			i++
			continue
		}
		switch c {
		case ' ', '\t', '\f', '\r', '\n':
			i++
			continue
		case '#':
			i = LineEnd(data, i)
			continue
		case '\\':
			n := pythonNewlineWidth(data[i+1:])
			if n == 0 {
				return i, nil, false
			}
			i += n + 1
			continue
		case '(', '[', '{':
			closers = append(closers, mapPythonCloser(c))
		case ')', ']', '}':
			if len(closers) == 0 && c == '}' {
				finishRun()
				return i + 1, runs, true
			}
			if len(closers) == 0 || closers[len(closers)-1] != c {
				return i, nil, false
			}
			closers = closers[:len(closers)-1]
		case ':':
			format = len(closers) == 0
		default:
			word := i
			for i < len(data) && pythonWordByte(data[i]) {
				i++
			}
			if i < len(data) && (data[i] == '\'' || data[i] == '"') {
				if i != word && !pythonStringPrefix(data[word:i]) {
					return i, nil, false
				}
				token, next, ok := pythonFixtureString(data, word, i, depth)
				if !ok {
					return i, nil, false
				}
				run = append(run, token)
				i = next
				continue
			}
			if i != word {
				finishRun()
				continue
			}
		}
		finishRun() // operators and delimiters break adjacency
		i++
	}
	return len(data), nil, false
}
