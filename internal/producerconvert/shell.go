package producerconvert

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
)

var shellAssignment = regexp.MustCompile("^" + assignment)

type shellToken struct {
	sourceSpan
	value    string
	offsets  []int // one source byte offset per byte of value
	literal  bool
	assigned bool // assignment prefix was unquoted in the source
}

const unresolvedShellContext = "literal Tessl command evidence has an unresolved execution context"

// Start with evidence in every word. A recognized data role can clear only its
// own literal bytes, not expansions, sibling words or later commands.
func shellCommandRefusals(data []byte, findings map[int]string) {
	scanShell(data, true, func(at int, reason string) { findings[at] = reason })
}

func scanShell(data []byte, codeProof bool, report func(int, string)) {
	var words []shellToken
	var redirect, hasRedirect, opaque bool
	finish := func() {
		if opaque {
			shellEvidence(words, report)
		} else {
			shellRoles(words, hasRedirect, codeProof, report)
		}
		words, redirect, hasRedirect = words[:0], false, false
	}
	for i := 0; i < len(data); {
		if n := shellContinuation(data[i:]); n > 0 {
			i += n
			continue
		}
		switch data[i] {
		case ' ', '\t', '\r':
			i++
		case '\n', ';', '&', '|', '(', ')', '\x60':
			finish()
			i++
		case '<', '>':
			// No role proofs inside an unparsed here-document or after it.
			opaque = opaque || bytes.HasPrefix(data[i:], []byte("<<"))
			redirect, hasRedirect = true, true
			i++
			for i < len(data) && strings.ContainsRune("<>&|", rune(data[i])) {
				i++
			}
		case '#':
			if !opaque {
				end := bytes.IndexByte(data[i:], '\n')
				if end < 0 {
					i = len(data)
				} else {
					i += end
				}
				continue
			}
			fallthrough
		default:
			word := readShellWord(data, i)
			i = word.end
			switch {
			case redirect && !opaque:
				if !word.literal {
					shellEvidence([]shellToken{word}, report)
				}
			case !opaque && i < len(data) && (data[i] == '<' || data[i] == '>') &&
				decimal(word.value) && continuations.Replace(string(data[word.start:i])) == word.value:
				// Adjacent unquoted digits are a descriptor, not a word.
			default:
				words = append(words, word)
			}
			redirect = false
		}
	}
	finish()
}

func decimal(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }

// Establish only the argv roles used by the supported corpus. Stopping at an
// unknown option or launcher leaves the unclassified words for shellEvidence.
func shellRoles(words []shellToken, hasRedirect, codeProof bool, report func(int, string)) {
	for len(words) != 0 {
		word := words[0]
		switch word.value {
		case "!", "if", "then", "elif", "else", "while", "until", "do", "{":
			if word.end-word.start == len(word.value) {
				words = words[1:]
				continue
			}
		}
		if word.assigned {
			if !word.literal {
				shellEvidence(words[:1], report)
			}
			words = words[1:]
			continue
		}
		break
	}

	split := false
	for len(words) != 0 && words[0].literal {
		wrapper := shellUtility(words[0].value)
		if wrapper != "env" && wrapper != "sudo" && words[0].value != "exec" && words[0].value != "command" {
			break
		}
		words = words[1:]
		for len(words) != 0 && strings.HasPrefix(words[0].value, "-") {
			option := words[0].value
			if option == "--" && words[0].literal {
				words = words[1:]
				break
			}
			switch {
			case wrapper == "env" && option == "-i" && words[0].literal:
				words = words[1:]
			case wrapper == "env" && (option == "-u" || option == "--unset" || option == "-C" || option == "--chdir"),
				wrapper == "sudo" && (option == "-u" || option == "--user" || option == "-g" || option == "--group"):
				if len(words) < 2 || !words[1].literal {
					shellEvidence(words, report)
					return
				}
				words = words[2:]
			case wrapper == "env" && !split:
				next, ok := splitEnvWords(words)
				if !ok {
					shellEvidence(words, report)
					return
				}
				words, split = next, true
			default:
				shellEvidence(words, report)
				return
			}
		}
		if wrapper == "env" {
			for len(words) != 0 && shellAssignment.MatchString(words[0].value) {
				if !words[0].literal {
					shellEvidence(words[:1], report)
				}
				words = words[1:]
			}
		}
	}
	if len(words) != 0 && words[0].literal {
		name := shellUtility(words[0].value)
		switch name {
		case "printf":
			shellDataWords(words[1:], report)
			return
		case "sh", "bash", "dash", "ksh", "zsh":
			if shellInterpreter(words, codeProof, report) {
				return
			}
		}
		// Quoted or separated decimal words with redirections are ordinary
		// command words, not descriptors introducing the following argv.
		if hasRedirect && decimal(words[0].value) {
			shellDataWords(words[1:], report)
			return
		}
		if split && shellBasename(words[0].value) != "tessl" {
			// In a proven split argv, a literal program pathname is one
			// word even when a directory or filename contains spaces.
			words = words[1:]
		}
	}
	shellEvidence(words, report)
}

func shellDataWords(words []shellToken, report func(int, string)) {
	for i, word := range words {
		if !word.literal {
			shellEvidence(words[i:i+1], report)
		}
	}
}

func shellInterpreter(words []shellToken, codeProof bool, report func(int, string)) bool {
	directSh := shellUtility(words[0].value) == "sh"
	words = words[1:]
	var command, noexec, interactive, endOptions bool
	for len(words) != 0 && strings.HasPrefix(words[0].value, "-") {
		word := words[0]
		if !word.literal {
			return false
		}
		words = words[1:]
		if word.value == "--" {
			endOptions = true
			break
		}
		short := word.value[1:]
		if short == "" || strings.Trim(short, "abCefhmnuvxci") != "" {
			return false
		}
		command = command || strings.ContainsRune(short, 'c')
		noexec = noexec || strings.ContainsRune(short, 'n')
		interactive = interactive || strings.ContainsRune(short, 'i')
	}
	if len(words) == 0 || !words[0].literal || !endOptions && strings.HasPrefix(words[0].value, "+") {
		return false
	}
	switch {
	case !command && endOptions:
		shellEvidence(words[:1], report) // the script path is not a positional argument
	case !command:
		return false
	case directSh && noexec && !interactive:
		// Noninteractive sh syntax-checks a literal body without running it.
	case codeProof:
		// One literal code body gets its own lexical roles. Deeper code
		// remains evidence, without another layer of inertness proofs.
		body := words[0]
		scanShell([]byte(body.value), false, func(at int, reason string) { report(body.offsets[at], reason) })
	default:
		return false
	}
	shellDataWords(words[1:], report)
	return true
}

// Reuse lexical word boundaries for the literal subset of env split strings.
// Their resulting words precede, rather than replace, the rest of argv.
func splitEnvWords(words []shellToken) ([]shellToken, bool) {
	option := words[0]
	operand, skip, prefix := option, 1, 0
	switch {
	case option.value == "-S" || option.value == "--split-string":
		if len(words) < 2 {
			return nil, false
		}
		operand, skip = words[1], 2
	case strings.HasPrefix(option.value, "-S"):
		prefix = len("-S")
	case strings.HasPrefix(option.value, "--split-string="):
		prefix = len("--split-string=")
	default:
		return nil, false
	}
	if !operand.literal || strings.ContainsAny(operand.value[prefix:], "\\$#\x60") {
		return nil, false
	}
	var split []shellToken
	data := []byte(operand.value[prefix:])
	for i := 0; i < len(data); {
		if strings.ContainsRune(" \t\r\n", rune(data[i])) {
			i++
			continue
		}
		word := readShellWord(data, i)
		if word.end == i || !word.literal {
			return nil, false
		}
		for j, at := range word.offsets {
			word.offsets[j] = operand.offsets[prefix+at]
		}
		split = append(split, word)
		i = word.end
	}
	return slices.Concat(split, words[skip:]), true
}

var tesslWord = regexp.MustCompile("tessl")

func shellEvidence(words []shellToken, report func(int, string)) {
	for i, word := range words {
		if shellBasename(word.value) == "tessl" {
			args := words[i+1:]
			for len(args) > 0 && strings.HasPrefix(args[0].value, "-") && len(args[0].value) > 1 {
				args = args[1:]
			}
			reason := unresolvedShellContext
			if len(args) != 0 {
				var sub string
				var target []byte
				if len(args) > 1 {
					sub = args[1].value
				}
				after := args[min(2, len(args)):]
				if len(after) > 0 && after[0].value == "--" {
					after = after[1:]
				}
				if len(after) > 0 {
					target = []byte(after[0].value)
				}
				reason = operationReason(args[0].value, sub, target)
			} else if i == 0 {
				reason = unknownInvocation
			}
			report(word.offsets[len(word.value)-len("tessl")], reason)
			// A quoted word can contain more than one piece of evidence.
		}
		for _, span := range tesslWord.FindAllStringIndex(word.value, -1) {
			start, end := span[0], span[1]
			if end == len(word.value) && shellBasename(word.value) == "tessl" {
				continue // emitted above, with adjacent argv available
			}
			if (start == 0 || word.value[:start] == "-S" || strings.ContainsRune(" \t\r\n/'\";|&()<>=,[{\x60", rune(word.value[start-1]))) &&
				(end == len(word.value) || strings.ContainsRune(" \t\r\n'\";|&()<>,]}\x60", rune(word.value[end]))) {
				reason := commandReason([]byte(word.value[start:]))
				if reason == unknownInvocation {
					reason = unresolvedShellContext
				}
				report(word.offsets[start], reason)
			}
		}
	}
}

func shellBasename(word string) string { return word[strings.LastIndexByte(word, '/')+1:] }

// A checkout-local program named printf, env or sh has no standard argv
// contract. Recognize only the bare utility and its system path spellings.
func shellUtility(word string) string {
	if name, ok := strings.CutPrefix(word, "/usr/bin/"); ok {
		return name
	}
	return strings.TrimPrefix(word, "/bin/")
}

func shellContinuation(data []byte) int {
	if bytes.HasPrefix(data, []byte("\\\n")) {
		return 2
	}
	if bytes.HasPrefix(data, []byte("\\\r\n")) {
		return 3
	}
	return 0
}

func readShellWord(data []byte, start int) shellToken {
	var value strings.Builder
	var quote byte
	word := shellToken{sourceSpan: sourceSpan{start, start}, literal: true}
	for word.end < len(data) {
		i := word.end
		b := data[i]
		if quote == 0 && strings.ContainsRune(" \t\r\n;&|()<>\x60", rune(b)) {
			break
		}
		word.end++
		switch {
		case quote != 0 && b == quote:
			quote = 0
			continue
		case quote == 0 && (b == '\'' || b == '"'):
			quote = b
			continue
		case b == '\\' && quote != '\'' && word.end < len(data):
			if n := shellContinuation(data[i:]); n > 0 {
				word.end = i + n
				continue
			}
			if next := data[word.end]; quote == 0 || strings.ContainsRune("$\x60\"\\", rune(next)) {
				i, b = word.end, next
				word.end++
			}
		default:
			if quote != '\'' && (b == '$' || b == '\x60') || quote == 0 && strings.ContainsRune("*?[{~", rune(b)) {
				word.literal = false
			}
		}
		value.WriteByte(b)
		word.offsets = append(word.offsets, i)
	}
	word.value = value.String()
	word.literal = word.literal && quote == 0
	word.assigned = shellAssignment.Match(data[word.start:word.end])
	return word
}
