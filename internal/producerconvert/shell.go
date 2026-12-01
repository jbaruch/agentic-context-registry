package producerconvert

import (
	"bytes"
	"regexp"
	"strings"
)

var shellAssignment = regexp.MustCompile("^" + assignment)

const unresolvedShellContext = "literal Tessl command evidence has an unresolved execution context"
const maxShellDepth = 32

// Offsets in decoded input always refer to the original file. Lexical words
// retain their source form for the few proofs that depend on quoting.
type shellSource struct {
	data    []byte
	offsets []int
}

func (s shellSource) offset(i int) int {
	if s.offsets != nil {
		return s.offsets[i]
	}
	return i
}

func (s shellSource) original(span sourceSpan) sourceSpan {
	return sourceSpan{s.offset(span.start), s.offset(span.end-1) + 1}
}

type shellWordValue struct {
	raw, value string
	offsets    []int
	children   []*shellRegion
	evidence   []shellOccurrence
	literal    bool
	redirect   bool
	descriptor bool
	opaque     bool
}

type shellOccurrence struct {
	at     int
	reason string
}

type shellCommand struct {
	words     []shellWordValue
	function  string
	body      *shellRegion
	uncertain bool
}

type shellRegion struct {
	commands   []shellCommand
	comments   []sourceSpan
	opaque     []shellOccurrence
	uncertain  bool
	incomplete bool
}

type shellLexer struct {
	shellSource
	i int
}

func (s shellSource) scan(complete bool, preserve shellPreserve, report func(int, string)) {
	l := shellLexer{shellSource: s}
	region, _ := l.region(0, 0, false)
	if !complete {
		region.opaque = append(region.opaque, l.rawEvidence(0)...)
	}
	region.refusals(0, shellBindings{}, !complete, complete, preserve, report)
}

func discoverOnly(sourceSpan, bool) {}

func shellCommandRefusals(original, check []byte, span shellSpan, findings map[int]string) {
	body := original[span.start:span.end]
	report := func(at int, reason string) {
		at += span.start
		if reason != unresolvedShellContext || findings[at] == "" {
			findings[at] = reason
		}
	}
	// CRLF is common in copied instructions. Its LF projection may find
	// additional commands, but only the original bytes can prove data roles.
	var projectedFindings map[int]string
	if bytes.Contains(body, []byte("\r\n")) {
		var projected shellSource
		for i, b := range body {
			if b == '\r' && i+1 < len(body) && body[i+1] == '\n' {
				continue
			}
			projected.data = append(projected.data, b)
			projected.offsets = append(projected.offsets, i)
		}
		projectedFindings = make(map[int]string)
		projected.scan(span.complete, discoverOnly, func(at int, reason string) {
			projectedFindings[span.start+at] = reason
		})
	}
	type proof struct {
		sourceSpan
		commandsOnly bool
	}
	var preserved []proof
	preserve := func(span sourceSpan, commandsOnly bool) { preserved = append(preserved, proof{span, commandsOnly}) }
	shellSource{data: body}.scan(span.complete, preserve, report)
	stateReasons := map[string]bool{retiredMetadataDependency: true}
	for _, rule := range statePatterns {
		stateReasons[rule.reason] = true
	}
	// A format proof clears command findings only. Keep decoded state and
	// metadata findings, and leave the format visible to the later raw scan.
	for _, proof := range preserved {
		start, end := span.start+proof.start, span.start+proof.end
		if !proof.commandsOnly {
			mask(check[start:end])
		}
		for at := start; at < end; at++ {
			if actual := findings[at]; actual != "" && (!proof.commandsOnly || !stateReasons[actual]) {
				// A projection can assemble an occurrence across two original
				// words. Proving a role for its first byte cannot clear it.
				if projected := projectedFindings[at]; projected == actual || !stateReasons[projected] && !stateReasons[actual] {
					delete(projectedFindings, at)
				}
				delete(findings, at)
			}
		}
	}
	for at, reason := range projectedFindings {
		if findings[at] == "" || findings[at] == unresolvedShellContext {
			findings[at] = reason
		}
	}
}

// Only delimited lexical regions can grant proofs. Unsupported grammar keeps
// the unparsed remainder as evidence, not as comments or data arguments.
func (l *shellLexer) region(stop byte, depth int, block bool) (*shellRegion, bool) {
	r := &shellRegion{}
	var cmd shellCommand
	start := l.i
	head := false
	redirect := false
	pending := func() bool {
		return redirect || !head && len(cmd.words) != 0 && cmd.words[0].raw == "!"
	}
	finish := func() {
		if len(cmd.words) != 0 || cmd.body != nil || redirect {
			r.commands = append(r.commands, cmd)
		}
		cmd, head, redirect = shellCommand{}, false, false
		start = l.i
	}
	fail := func(at int) (*shellRegion, bool) {
		cmd.uncertain = true
		finish()
		r.opaque = l.rawEvidence(at)
		r.uncertain = stop != 0
		r.incomplete = true
		l.i = len(l.data)
		return r, false
	}
	for l.i < len(l.data) {
		if bytes.HasPrefix(l.data[l.i:], []byte("\\\n")) {
			l.i += 2
			continue
		}
		b := l.data[l.i]
		if stop != 0 && b == stop && (!block || len(cmd.words) == 0 && !redirect && shellWordEnd(l.data[l.i+1:])) {
			if pending() {
				return fail(start)
			}
			finish()
			l.i++
			return r, true
		}
		switch b {
		case 0:
			return fail(start)
		case ' ', '\t':
			l.i++
		case '#':
			at := l.i
			for l.i < len(l.data) && l.data[l.i] != '\n' {
				l.i++
			}
			r.comments = append(r.comments, l.original(sourceSpan{at, l.i}))
		case '\n', ';':
			if pending() || b == ';' && len(cmd.words) == 0 && cmd.body == nil {
				return fail(start)
			}
			l.i++
			finish()
		case '(':
			// A plain name() { list; } defines a local binding. Its body
			// is not run here. All other compound forms are opaque.
			tail := bytes.TrimLeft(l.data[l.i+1:], " \t")
			if depth >= maxShellDepth || redirect || len(cmd.words) != 1 || cmd.words[0].redirect ||
				!shellAssignment.MatchString(cmd.words[0].raw+"=") || strings.ContainsRune(cmd.words[0].raw, '=') ||
				len(tail) == 0 || tail[0] != ')' {
				return fail(start)
			}
			tail = bytes.TrimLeft(tail[1:], " \t\n")
			if len(tail) == 0 || tail[0] != '{' || !shellWordEnd(tail[1:]) {
				return fail(start)
			}
			l.i = len(l.data) - len(tail) + 1
			body, ok := l.region('}', depth+1, true)
			tail = bytes.TrimLeft(l.data[l.i:], " \t")
			if !ok || len(body.commands) == 0 || len(tail) != 0 && tail[0] != '\n' && tail[0] != ';' {
				return fail(start)
			}
			cmd.function, cmd.body = cmd.words[0].value, body
		case ')', '&', '|':
			return fail(start)
		case '<', '>':
			if redirect || bytes.HasPrefix(l.data[l.i:], []byte("<<")) || l.i+1 < len(l.data) && l.data[l.i+1] == '(' {
				return fail(start)
			}
			if n := len(cmd.words); n != 0 {
				w := &cmd.words[n-1]
				w.descriptor = !w.redirect && decimal(w.raw) && l.i > 0 && !strings.ContainsRune(" \t\n", rune(l.data[l.i-1]))
			}
			l.i++
			if l.i < len(l.data) && (l.data[l.i] == '&' || l.data[l.i] == b && b == '>' ||
				b == '>' && l.data[l.i] == '|' || b == '<' && l.data[l.i] == '>') {
				l.i++
			}
			redirect = true
		default:
			wordStop := stop
			if block {
				wordStop = 0
			}
			w, ok := l.word(depth, wordStop)
			w.evidence = shellWordEvidence(w.value, w.offsets)
			w.redirect = redirect
			cmd.words = append(cmd.words, w)
			redirect = false
			if !ok {
				return fail(start)
			}
			if !head && !w.redirect {
				switch w.raw {
				case "!":
					if len(cmd.words) != 1 {
						return fail(start)
					}
				case "if", "then", "elif", "else", "fi", "while", "until", "for", "select", "do", "done", "case", "in", "esac", "function", "time", "coproc", "{", "}", "[[", "]]":
					return fail(start)
				default:
					head = !shellAssignment.MatchString(w.raw)
				}
			}
		}
	}
	if stop != 0 || pending() {
		return fail(start)
	}
	finish()
	return r, true
}

func shellWordEnd(tail []byte) bool {
	return len(tail) == 0 || strings.ContainsRune(" \t\n;&|()<>", rune(tail[0]))
}

func (l *shellLexer) word(depth int, stop byte) (shellWordValue, bool) {
	start := l.i
	w := shellWordValue{literal: true}
	var value strings.Builder
	var quote byte
	appendByte := func(b byte, i int) {
		value.WriteByte(b)
		w.offsets = append(w.offsets, l.offset(i))
	}
	var valid = true
	for l.i < len(l.data) {
		i, b := l.i, l.data[l.i]
		if quote == 0 && (stop != 0 && b == stop || shellWordEnd(l.data[i:])) {
			break
		}
		l.i++
		switch {
		case b == 0:
			valid = false
		case quote != 0 && b == quote:
			quote = 0
			continue
		case quote == 0 && (b == '\'' || b == '"'):
			quote = b
			continue
		case b == '\\' && quote != '\'':
			if bytes.HasPrefix(l.data[i:], []byte("\\\n")) {
				l.i = i + 2
				continue
			}
			if l.i == len(l.data) {
				valid = false
			} else if next := l.data[l.i]; quote == 0 || strings.ContainsRune("$`\"\\", rune(next)) {
				i, b = l.i, next
				l.i++
			}
		case quote != '\'' && (b == '`' || b == '$' && l.i < len(l.data) && strings.ContainsRune("({", rune(l.data[l.i]))):
			if depth >= maxShellDepth {
				valid = false
				break
			}
			end := b
			if b == '$' {
				end = ')'
				if l.data[l.i] == '{' {
					end = '}'
				}
				l.i++
			}
			arithmetic := end == ')' && l.i < len(l.data) && l.data[l.i] == '('
			childStart := l.i
			child, ok := l.region(end, depth+1, false)
			legacyEscapes := end == '`' && bytes.ContainsRune(l.data[childStart:l.i], '\\')
			if end == '}' || arithmetic || legacyEscapes {
				// These bodies cannot establish simple-command roles from
				// this lexical view alone.
				child.uncertain = true
				w.opaque = true
				child.opaque = append(child.opaque, l.rawEvidenceSpan(i, l.i)...)
			}
			w.children = append(w.children, child)
			w.literal = false
			appendByte(0, i) // a child must not join adjacent literal segments
			valid = valid && ok
			continue
		case quote != '\'' && b == '$':
			w.literal = false
			w.opaque = w.opaque || l.i < len(l.data) && l.data[l.i] == '['
			if l.i < len(l.data) && (l.data[l.i] == '\'' || l.data[l.i] == '"') {
				valid = false // dialect-dependent quoting/decoding
			}
		case quote == 0 && strings.ContainsRune("*?[{~", rune(b)):
			w.literal = false
		}
		appendByte(b, i)
	}
	w.raw, w.value = string(l.data[start:l.i]), value.String()
	w.literal = w.literal && quote == 0 && valid
	return w, quote == 0 && valid
}

func (l *shellLexer) rawEvidence(start int) []shellOccurrence {
	return l.rawEvidenceSpan(start, len(l.data))
}

func (l *shellLexer) rawEvidenceSpan(start, end int) []shellOccurrence {
	var offsets []int
	for i := start; i < end; i++ {
		offsets = append(offsets, l.offset(i))
	}
	out := shellWordEvidence(string(l.data[start:end]), offsets)
	// Raw text retains visible evidence when quoting is ambiguous. A
	// bounded word pass also retains statically recoverable spellings.
	fallback := shellLexer{shellSource: shellSource{data: l.data[start:end], offsets: offsets}}
	for fallback.i < len(fallback.data) {
		at := fallback.i
		word, _ := fallback.word(maxShellDepth, 0)
		out = append(out, shellWordEvidence(word.value, word.offsets)...)
		word.stateEvidence(func(at int, reason string) { out = append(out, shellOccurrence{at, reason}) })
		if fallback.i == at {
			fallback.i++
		}
	}
	for i := range out {
		out[i].reason = literalShellReason(out[i].reason)
	}
	return out
}

func decimal(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

var tesslWord = regexp.MustCompile("(?i)tessl")

func shellWordEvidence(value string, offsets []int) []shellOccurrence {
	var out []shellOccurrence
	for _, match := range tesslWord.FindAllStringIndex(value, -1) {
		start, end := match[0], match[1]
		if (start == 0 || value[:start] == "-S" || strings.ContainsRune(" \t\r\n/'\";|&()<>=,[{`\x00", rune(value[start-1]))) &&
			(end == len(value) || strings.ContainsRune(" \t\r\n'\";|&()<>,]}`\x00", rune(value[end]))) {
			out = append(out, shellOccurrence{offsets[start], commandReason([]byte(value[start:]))})
		}
	}
	return out
}

func literalShellReason(reason string) string {
	if reason == unknownInvocation || reason == customInvocation || reason == unresolvedOperation {
		return unresolvedShellContext
	}
	return reason
}

func shellBasename(word string) string { return word[strings.LastIndexByte(word, '/')+1:] }
