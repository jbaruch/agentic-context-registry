package producerconvert

import (
	"bytes"
	"iter"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

var pythonName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var pythonEncodingCookie = regexp.MustCompile(`^[ \t\f]*#.*?coding[:=][ \t]*([-_.A-Za-z0-9]+)`)
var pythonEmbeddedAssignment = regexp.MustCompile(`^[ \t]*[A-Za-z_][A-Za-z0-9_]*[ \t]*=[ \t]*("[^"\\\r\n]*"|'[^'\\\r\n]*')[ \t]*\r?(#|$)`)

type pythonToken struct {
	sourceSpan
	body                  sourceSpan // nonzero end identifies a quoted token, including an empty string
	ordinary, triple      bool
	unclosedInterpolation bool
	replacementRuns       [][]pythonToken // adjacent literals grouped within each replacement expression
}

type pythonStatement struct {
	indent              string
	tokens              []pythonToken
	complete, continued bool
	boundary            int // first unproven offset when complete is false
}

// pythonFixtureStatements is a lexical proof, not a Python parser. It never
// treats physical lines inside a string or a continued statement as statements.
func pythonFixtureStatements(data string) iter.Seq[pythonStatement] {
	return func(yield func(pythonStatement) bool) {
		var stmt pythonStatement
		var closers []byte
		finish := func(complete bool, boundary int) bool {
			stmt.complete = complete
			stmt.boundary = boundary
			more := complete && len(stmt.tokens) == 0 || yield(stmt)
			stmt = pythonStatement{}
			return more
		}
		for i := 0; i < len(data); {
			start := i
			switch c := data[i]; c {
			case ' ', '\t', '\f':
				for i < len(data) && strings.ContainsRune(" \t\f", rune(data[i])) {
					i++
				}
				if len(stmt.tokens) == 0 && !stmt.continued {
					stmt.indent = data[start:i]
				}
				continue
			case '#':
				i = pythonLineEnd(data, i)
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
					stmt.continued = true
					i += n + 1
					continue
				}
				finish(false, start)
				return
			case '\'', '"':
				token, next, safe := pythonFixtureString(data, start, start, 0)
				stmt.tokens = append(stmt.tokens, token)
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
						stmt.tokens = append(stmt.tokens, token)
						i = next
						if !safe {
							finish(false, start)
							return
						}
						continue
					}
					stmt.tokens = append(stmt.tokens, pythonToken{sourceSpan: sourceSpan{start, i}})
					continue
				}
			}
			i++
			stmt.tokens = append(stmt.tokens, pythonToken{sourceSpan: sourceSpan{start, i}})
		}
		if len(closers) != 0 {
			finish(false, stmt.tokens[0].start)
			return
		}
		finish(true, 0)
	}
}

func pythonLineEnd(data string, start int) int {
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

func pythonFixtureString(data string, start, quote, depth int) (pythonToken, int, bool) {
	delimiter := data[quote : quote+1]
	if strings.HasPrefix(data[quote:], strings.Repeat(delimiter, 3)) {
		delimiter = strings.Repeat(delimiter, 3)
	}
	bodyStart := quote + len(delimiter)
	token := pythonToken{ordinary: start == quote, triple: len(delimiter) == 3}
	interpolated := strings.ContainsAny(data[start:quote], "fFtT")
	incomplete := func(i int) (pythonToken, int, bool) {
		token.sourceSpan = sourceSpan{start, i}
		token.body = sourceSpan{bodyStart, i}
		token.unclosedInterpolation = interpolated
		return token, i, false
	}
	for i := bodyStart; i < len(data); {
		if strings.HasPrefix(data[i:], delimiter) {
			end := i + len(delimiter)
			token.sourceSpan, token.body = sourceSpan{start, end}, sourceSpan{bodyStart, i}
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
						token.replacementRuns = append(token.replacementRuns, runs...)
						i = next
						continue
					}
				}
				return incomplete(i)
			}
		case '\r', '\n':
			if !token.triple {
				return incomplete(i)
			}
		}
		i++
	}
	return incomplete(len(data))
}

// Find the closing brace without evaluating the field. Quotes and delimiters
// in the expression belong to the field, not the enclosing f- or t-string.
func pythonInterpolationEnd(data string, start int, delimiter string, depth int) (int, [][]pythonToken, bool) {
	if depth > 32 {
		return start, nil, false
	}
	var closers []byte
	var runs [][]pythonToken
	var run []pythonToken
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
			i = pythonLineEnd(data, i)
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

type pythonSuiteKind uint8

const (
	pythonNoSuite pythonSuiteKind = iota
	pythonBlock
	pythonFunction
	pythonClass
)

func (s pythonStatement) suite(data string) pythonSuiteKind {
	t := s.tokens
	word := func(i int) string { return data[t[i].start:t[i].end] }
	if !s.complete || len(t) < 2 || word(len(t)-1) != ":" {
		return pythonNoSuite
	}
	if word(0) == "async" {
		t = t[1:]
	}
	switch word(0) {
	case "def":
		if len(t) >= 5 && pythonName.MatchString(word(1)) && word(2) == "(" {
			return pythonFunction
		}
	case "class":
		if len(t) >= 3 && pythonName.MatchString(word(1)) {
			return pythonClass
		}
	case "if", "elif", "else", "for", "while", "try", "except", "finally", "with", "match", "case":
		return pythonBlock
	}
	return pythonNoSuite
}

type pythonSuite struct {
	indent   string
	function *pythonFunctionScope
	proven   bool
}

type pythonSuiteProof struct {
	suites  []pythonSuite
	pending pythonSuiteKind
	lost    bool
}

// Indentation is used only to authorize edits. An unrecognized header can
// have a lexically visible body, but neither that body nor its nested suites
// inherit edit authority. A dedent to a known level can restore scope proof.
// Once the stack itself is unproven, only a physical top-level start resets it.
func (p *pythonSuiteProof) enter(stmt pythonStatement, data string) pythonSuite {
	if p.lost {
		if !stmt.complete || len(stmt.tokens) == 0 || stmt.indent != "" {
			return pythonSuite{}
		}
		start := stmt.tokens[0].start
		if start != 0 && data[start-1] != '\n' {
			return pythonSuite{}
		}
		*p = pythonSuiteProof{}
	}
	if len(p.suites) == 0 {
		p.suites = append(p.suites, pythonSuite{proven: true})
	}
	depth := len(p.suites)
	for len(p.suites) > 1 && !strings.HasPrefix(stmt.indent, p.suites[len(p.suites)-1].indent) {
		p.suites = p.suites[:len(p.suites)-1]
	}
	scope := p.suites[len(p.suites)-1]
	sameIndent := stmt.indent == scope.indent
	dedented := depth != len(p.suites)
	ambiguousIndent := strings.ContainsRune(stmt.indent, '\f') ||
		strings.ContainsRune(stmt.indent, ' ') && strings.ContainsRune(stmt.indent, '\t')
	missingBody := p.pending != pythonNoSuite && (sameIndent || dedented)
	if ambiguousIndent || missingBody || dedented && !sameIndent {
		p.lost = true // cannot prove which suite owns this indentation
		return pythonSuite{}
	}
	if !sameIndent {
		scope.indent = stmt.indent
		scope.proven = scope.proven && p.pending != pythonNoSuite
		switch p.pending {
		case pythonFunction:
			scope.function = &pythonFunctionScope{}
		case pythonClass:
			scope.function = nil
		}
		p.suites = append(p.suites, scope)
	}
	p.pending = stmt.suite(data)
	return scope
}

type pythonFunctionScope struct {
	external        map[string]bool
	unknownExternal bool
}

func (f *pythonFunctionScope) noteExternalNames(data string, tokens []pythonToken) {
	// A declaration can also occur in an inline suite or after a semicolon.
	declaration := false
	for _, token := range tokens {
		word := data[token.start:token.end]
		switch word {
		case "global", "nonlocal":
			declaration = true
		case ";":
			declaration = false
		case ",":
		default:
			if !declaration {
				continue
			}
			if !pythonName.MatchString(word) {
				// Python normalizes identifiers. A non-ASCII declaration
				// may name an ASCII assignment target after normalization.
				f.unknownExternal = true
				continue
			}
			if f.external == nil {
				f.external = make(map[string]bool)
			}
			f.external[word] = true
		}
	}
}

type pythonQuotedSpan struct {
	sourceSpan
	literal      sourceSpan // only a whole, ordinary body in a proven scope permits exact-file fallback
	triple       bool
	replacements []sourceSpan // inner quoted tokens are opaque to exact-file fallback
}

const pythonUnknownBoundary = "cannot prove Python lexical boundaries to check the remaining fixture"

// The leading top-level literal block remains supported. New edits need a
// complete assignment in a proven function suite, but inspection does not.
func (r directoryReferences) fixtureDirectories(raw []byte, exact map[string]string) (edits []operandEdit, quoted []pythonQuotedSpan, problem *sourceProblem, covered bool) {
	if at := standaloneCR(raw); at >= 0 {
		return nil, nil, directoryProblem(pythonUnknownBoundary, sourceSpan{at, at + 1}), false
	}
	if at := bytes.IndexByte(raw, 0); at >= 0 {
		return nil, nil, directoryProblem(pythonUnknownBoundary, sourceSpan{at, at + 1}), false
	}
	if !utf8.Valid(raw) {
		return nil, nil, directoryProblem("cannot check Python fixture with non-UTF-8 source", sourceSpan{0, 0}), false
	}
	data := string(bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf")))
	base := len(raw) - len(data)
	offset := base
	for i, line := range strings.SplitN(data, "\n", 3) {
		if match := pythonEncodingCookie.FindStringSubmatch(line); len(match) != 0 {
			switch strings.ToLower(match[1]) {
			case "utf-8", "utf8", "utf_8", "ascii":
			default:
				span := sourceSpan{offset, offset + len(line)}
				return nil, nil, directoryProblem("cannot check Python fixture with an unsupported source encoding", span), false
			}
		}
		text := strings.TrimLeft(strings.TrimSuffix(line, "\r"), " \t\f")
		if i == 1 || text != "" && text[0] != '#' {
			break // a coding cookie can only follow a blank or comment first line
		}
		offset += len(line) + 1
	}
	leading := true
	var proof pythonSuiteProof
	for stmt := range pythonFixtureStatements(data) {
		t := stmt.tokens
		if !stmt.complete {
			reason := pythonUnknownBoundary
			if len(t) != 0 && t[len(t)-1].unclosedInterpolation {
				reason = "cannot prove the end of a Python interpolated string to check the remaining fixture"
			}
			at := base + stmt.boundary
			problem = addDirectoryProblem(problem, reason, sourceSpan{at, min(at+1, len(raw))})
			return nil, nil, problem, false
		}
		scope := proof.enter(stmt, data)
		for _, token := range t {
			if token.body.end == 0 {
				continue
			}
			span := pythonQuotedSpan{sourceSpan: sourceSpan{base + token.start, base + token.end}, triple: token.triple}
			if scope.proven && token.ordinary && !token.triple &&
				!strings.ContainsAny(data[token.body.start:token.body.end], "\\\r\n") {
				span.literal = sourceSpan{base + token.body.start, base + token.body.end}
			}
			for _, run := range token.replacementRuns {
				for _, inner := range run {
					span.replacements = append(span.replacements, sourceSpan{base + inner.start, base + inner.end})
				}
			}
			if mount, found := pythonReplacementMount(data, base, token); found {
				mount.end = min(mount.end, base+pythonLineEnd(data, mount.start-base))
				problem = addDirectoryProblem(problem, "unsupported Tessl fixture mount in a Python replacement field", mount)
			}
			quoted = append(quoted, span)
			if token.triple {
				problem = pythonEmbeddedMount(data, base, token, problem)
			}
		}
		leading = leading && scope.proven && scope.indent == ""
		if scope.function != nil {
			scope.function.noteExternalNames(data, t)
		}
		name := data[t[0].start:t[0].end]
		inFunction := scope.proven && scope.function != nil && !scope.function.unknownExternal && !scope.function.external[name]
		if len(t) < 3 || !pythonName.MatchString(name) || data[t[1].start:t[1].end] != "=" ||
			data[t[2].start:t[2].end] == "=" {
			if span, found := pythonUnsupportedMount(data, base, t, scope.proven); found {
				problem = addDirectoryProblem(problem, "Tessl fixture mount is not a complete supported quoted assignment", span)
			}
			leading = false
			continue
		}
		rhs := t[2:]
		single := !stmt.continued && len(rhs) == 1 && rhs[0].ordinary && !rhs[0].triple &&
			!strings.ContainsAny(data[rhs[0].start:rhs[0].end], "\r\n")
		if single && (leading || inFunction) {
			token := rhs[0]
			value := data[token.body.start:token.body.end]
			span := sourceSpan{base + token.body.start, base + token.body.end}
			if strings.ContainsRune(value, '\\') {
				decoded, ok := decodePythonString(value)
				if namesLegacyMount(value) || ok && namesLegacyMount(decoded) {
					problem = addDirectoryProblem(problem, "escaped Tessl fixture mount requires review before rewriting", span)
				}
			} else if namesLegacyMount(value) && exact[value] == "" {
				if edit, reason := r.fixtureDirectoryEdit(value, span); reason != "" {
					problem = addDirectoryProblem(problem, reason, span)
				} else {
					edits = append(edits, edit)
				}
			}
			continue
		}
		if !stmt.continued && inFunction && len(rhs) >= 4 &&
			data[rhs[0].start:rhs[0].end] == "(" && data[rhs[len(rhs)-1].start:rhs[len(rhs)-1].end] == ")" {
			if edit, span, reason, handled := r.fixtureConcatenation(data, base, rhs[1:len(rhs)-1], exact); handled {
				if reason != "" {
					problem = addDirectoryProblem(problem, reason, span)
				} else if edit.value != "" {
					edits = append(edits, edit)
				}
				continue
			}
		}
		if span, found := pythonUnsupportedMount(data, base, rhs, scope.proven && !leading && scope.function == nil); found {
			problem = addDirectoryProblem(problem, "Tessl fixture mount is not a complete supported quoted assignment", span)
		}
		leading = false
	}
	return edits, quoted, problem, true
}

func pythonReplacementMount(data string, base int, token pythonToken) (sourceSpan, bool) {
	for _, run := range token.replacementRuns {
		if len(run) > 1 {
			if span, found := pythonUnsupportedMount(data, base, run, true); found {
				return span, true // a split match starts at the first token in the run
			}
		}
		for _, inner := range run {
			value := data[inner.body.start:inner.body.end]
			decoded, ok := decodePythonString(value)
			if namesLegacyMount(value) || ok && namesLegacyMount(decoded) {
				return sourceSpan{base + inner.start, base + inner.end}, true
			}
			if span, found := pythonReplacementMount(data, base, inner); found {
				return span, true
			}
		}
	}
	return sourceSpan{}, false
}

// Assignment-like examples inside a multiline string do not authorize an
// exact-file rewrite either. Diagnose their actual physical source line.
func pythonEmbeddedMount(data string, base int, token pythonToken, problem *sourceProblem) *sourceProblem {
	offset := token.body.start
	for line := range strings.SplitSeq(data[token.body.start:token.body.end], "\n") {
		match := pythonEmbeddedAssignment.FindStringSubmatchIndex(line)
		if match != nil && namesLegacyMount(line[match[2]+1:match[3]-1]) {
			span := sourceSpan{base + offset + match[2], base + offset + match[3]}
			problem = addDirectoryProblem(problem, "owned reference in a multiline Python string is not a fixture assignment", span)
		}
		offset += len(line) + 1
	}
	return problem
}

func (r directoryReferences) fixtureDirectoryEdit(value string, span sourceSpan) (operandEdit, string) {
	local := strings.TrimPrefix(value, "./")
	relative, skillRoot, reason := r.resolve(strings.TrimSuffix(local, "/"))
	if reason != "" {
		return operandEdit{}, reason
	}
	if _, published := slices.BinarySearch(r.published, skillRoot+"/SKILL.md"); !published {
		return operandEdit{}, "Tessl fixture directory has no published skill entrypoint"
	}
	target := path.Join(r.selected, relative)
	if !literalDirectory(target) {
		return operandEdit{}, "fixture destination cannot be represented as a supported static path"
	}
	if relative == skillRoot || strings.HasSuffix(local, "/") {
		target += "/"
	}
	return operandEdit{span: span, value: target, skillRoot: path.Join(r.selected, skillRoot)}, ""
}

func (r directoryReferences) fixtureConcatenation(data string, base int, tokens []pythonToken, exact map[string]string) (operandEdit, sourceSpan, string, bool) {
	var joined strings.Builder
	for i, token := range tokens {
		if !token.ordinary || token.triple || strings.ContainsAny(data[token.body.start:token.body.end], "\\\r\n") {
			return operandEdit{}, sourceSpan{}, "", false
		}
		if i > 0 && strings.Trim(data[tokens[i-1].end:token.start], " \t\r\n") != "" {
			return operandEdit{}, sourceSpan{}, "", false // would discard a comment or continuation
		}
		joined.WriteString(data[token.body.start:token.body.end])
	}
	local := strings.TrimPrefix(joined.String(), "./")
	if !namesLegacyMount(local) {
		return operandEdit{}, sourceSpan{}, "", true
	}
	first, last := tokens[0], tokens[len(tokens)-1]
	span := sourceSpan{base + first.start, base + first.end}
	relative, owned := strings.CutPrefix(local, r.installed)
	if !owned {
		if local == strings.TrimSuffix(r.installed, "/") {
			return operandEdit{}, span, "Tessl package-wide installation root has no single skill destination", true
		}
		return operandEdit{}, span, "Tessl mount operand does not name the selected package's exact installation path", true
	}
	target := exact[local]
	if _, published := slices.BinarySearch(r.published, relative); target == "" || !published ||
		!literalDirectory(target) || target != path.Join(r.selected, relative) {
		return operandEdit{}, span, "Tessl fixture concatenation does not identify an exact published skill file", true
	}
	skillRoot := ""
	for _, skill := range r.skills {
		if strings.HasPrefix(relative, skill.Path+"/") {
			if skillRoot != "" {
				return operandEdit{}, span, "Tessl fixture file has more than one declared skill owner", true
			}
			skillRoot = skill.Path
		}
	}
	if state, retained := r.retained[target]; skillRoot == "" || !retained || state.Directory || state.Link != "" {
		return operandEdit{}, span, "Tessl fixture concatenation does not identify an exact published skill file", true
	}
	if _, published := slices.BinarySearch(r.published, skillRoot+"/SKILL.md"); !published {
		return operandEdit{}, span, "Tessl fixture file has no published skill entrypoint", true
	}
	return operandEdit{
		span:      sourceSpan{base + first.body.start, base + last.end},
		value:     target + data[first.start:first.start+1],
		skillRoot: path.Join(r.selected, skillRoot),
	}, span, "", true
}

// Look at adjacent quoted tokens for refusal only. This includes unsupported
// prefixes and numeric escapes, without evaluating computed expressions.
func pythonUnsupportedMount(data string, base int, tokens []pythonToken, splitOnly bool) (sourceSpan, bool) {
	var joined strings.Builder
	var first sourceSpan
	count := 0
	namesMount := func() bool {
		return count > 1 && namesLegacyMount(joined.String())
	}
	for _, token := range tokens {
		if token.body.end == 0 {
			if namesMount() {
				return first, true
			}
			joined.Reset()
			count = 0
			continue
		}
		if count == 0 {
			first = sourceSpan{base + token.start, base + token.end}
		}
		value := data[token.body.start:token.body.end]
		decoded, ok := decodePythonString(value)
		if !splitOnly && !token.triple && (namesLegacyMount(value) || ok && namesLegacyMount(decoded)) {
			return sourceSpan{base + token.start, base + token.end}, true
		}
		if ok {
			value = decoded
		}
		joined.WriteString(value)
		count++
	}
	return first, namesMount()
}
