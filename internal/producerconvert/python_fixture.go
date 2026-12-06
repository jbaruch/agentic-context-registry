package producerconvert

import (
	"bytes"
	"iter"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/pythonref"
)

var pythonName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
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

func pythonFixtureStatements(data string, comment func(sourceSpan)) iter.Seq[pythonStatement] {
	return func(yield func(pythonStatement) bool) {
		for stmt := range pythonref.Statements(data, func(span pythonref.Span) {
			comment(sourceSpan{span.Start, span.End})
		}) {
			if !yield(pythonStatement{stmt.Indent, fixtureTokens(stmt.Tokens), stmt.Complete, stmt.Continued, stmt.Boundary}) {
				return
			}
		}
	}
}

func fixtureTokens(tokens []pythonref.Token) []pythonToken {
	out := make([]pythonToken, 0, len(tokens))
	for _, t := range tokens {
		token := pythonToken{
			sourceSpan: sourceSpan{t.Start, t.End}, body: sourceSpan{t.Body.Start, t.Body.End},
			ordinary: t.Ordinary, triple: t.Triple, unclosedInterpolation: t.UnclosedInterpolation,
		}
		for _, run := range t.ReplacementRuns {
			token.replacementRuns = append(token.replacementRuns, fixtureTokens(run))
		}
		out = append(out, token)
	}
	return out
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

type pythonEncoding struct {
	sourceSpan
	name string
}

func activePythonEncoding(raw []byte) pythonEncoding {
	cookie := pythonref.ActiveEncoding(raw)
	return pythonEncoding{sourceSpan{cookie.Start, cookie.End}, cookie.Name}
}

// Only shipped test fixtures may use the existing executable operand rules.
// Other shipped Python files can authorize descriptive edits, not assignments.
func (r directoryReferences) pythonDirectories(raw []byte, exact, inlineFiles map[string]string, fixture, docstrings bool, cookie pythonEncoding) (edits []operandEdit, quoted []pythonQuotedSpan, controls []sourceSpan, problem *sourceProblem, covered bool) {
	if at := standaloneCR(raw); at >= 0 {
		return nil, nil, nil, directoryProblem(pythonUnknownBoundary, sourceSpan{at, at + 1}), false
	}
	if at := bytes.IndexByte(raw, 0); at >= 0 {
		return nil, nil, nil, directoryProblem(pythonUnknownBoundary, sourceSpan{at, at + 1}), false
	}
	if !utf8.Valid(raw) {
		return nil, nil, nil, directoryProblem("cannot check Python fixture with non-UTF-8 source", sourceSpan{0, 0}), false
	}
	switch cookie.name {
	case "", "utf-8", "utf8", "utf_8", "ascii":
	default:
		return nil, nil, nil, directoryProblem("cannot check Python fixture with an unsupported source encoding", cookie.sourceSpan), false
	}
	data := string(bytes.TrimPrefix(raw, []byte(pythonref.BOM)))
	base := len(raw) - len(data)
	leading := true
	var proof pythonSuiteProof
	var docs pythonDocstrings
	if docstrings {
		docs.candidates = pythonref.DocstringBodies(raw)
	}
	var comments []sourceSpan
	for stmt := range pythonFixtureStatements(data, func(span sourceSpan) {
		switch {
		case span.start == 0 && strings.HasPrefix(data, "#!"):
		case span.start+base >= cookie.start && span.start+base < cookie.end:
		default:
			comments = append(comments, span)
		}
	}) {
		t := stmt.tokens
		if !stmt.complete {
			reason := pythonUnknownBoundary
			if len(t) != 0 && t[len(t)-1].unclosedInterpolation {
				reason = "cannot prove the end of a Python interpolated string to check the remaining fixture"
			}
			at := base + stmt.boundary
			problem = addDirectoryProblem(problem, reason, sourceSpan{at, min(at+1, len(raw))})
			return nil, nil, nil, problem, false
		}
		if len(docs.candidates) != 0 {
			docs.observe(stmt, data)
		}
		if !fixture {
			continue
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
				mount.end = min(mount.end, base+pythonref.LineEnd(data, mount.start-base))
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
	docEdits, controls, problem := r.pythonDocstringDirectories(data, base, docs, inlineFiles, problem)
	edits = append(edits, docEdits...)
	for _, comment := range comments {
		edits, problem = r.pythonCommentDirectories(data, base, comment, inlineFiles, edits, problem)
	}
	slices.SortFunc(edits, func(a, b operandEdit) int { return a.span.start - b.span.start })
	return edits, quoted, controls, problem, true
}

// Inspect whole whitespace-delimited words. A paired quote or backtick may
// delimit one path, but a multiword quoted fragment is not a path operand.
// No escapes, fragments, or neighboring words contribute to a lookup.
func (r directoryReferences) pythonCommentDirectories(data string, base int, comment sourceSpan, inlineFiles map[string]string, edits []operandEdit, problem *sourceProblem) ([]operandEdit, *sourceProblem) {
	const spaces = " \t\f\r"
	const kind = "Python comment operand"
	for i := comment.start + 1; i < comment.end; {
		tail := strings.TrimLeft(data[i:comment.end], spaces)
		start := comment.end - len(tail)
		if tail == "" {
			break
		}
		end := comment.end
		if n := strings.IndexAny(tail, spaces); n >= 0 {
			end = start + n
		}
		first, last := start, end
		if quote := tail[0]; quote == '\'' || quote == '"' || quote == '`' {
			width := 1
			if quote == '`' {
				width = len(tail) - len(strings.TrimLeft(tail, "`"))
			}
			close := pythonCommentQuoteEnd(tail, width)
			if close < 0 {
				break
			}
			first, last = start+width, start+close
			end = comment.end
			if n := strings.IndexAny(data[last+width:comment.end], spaces); n >= 0 {
				end = last + width + n
			}
			if strings.Trim(data[last+width:end], ".,;:") != "" {
				i = end
				continue
			}
		}
		i = end
		value := strings.TrimSuffix(data[first:last], "/")
		if !literalDirectory(value) {
			continue
		}
		relative, reason := r.descriptiveSkillDirectory(value, inlineFiles, kind)
		span := sourceSpan{base + first, base + last}
		if reason != "" {
			problem = addDirectoryProblem(problem, reason, span)
		} else if relative != "" {
			target := path.Join(r.selected, relative)
			if !literalDirectory(target) {
				problem = addDirectoryProblem(problem, kind+" cannot be represented as a supported static path", span)
				continue
			}
			edits = append(edits, operandEdit{span: span, value: target + "/", skillRoot: target, comment: true})
		}
	}
	return edits, problem
}

func pythonCommentQuoteEnd(word string, width int) int {
	quote := word[0]
	for i := width; i < len(word); i++ {
		if quote != '`' && word[i] == '\\' {
			i++
		} else if word[i] == quote {
			if quote != '`' {
				return i
			}
			run := len(word[i:]) - len(strings.TrimLeft(word[i:], "`"))
			if run == width {
				return i
			}
			i += run - 1
		}
	}
	return -1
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
	relative, skillRoot, reason := r.resolve(strings.TrimSuffix(local, "/"), literalDirectory)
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
