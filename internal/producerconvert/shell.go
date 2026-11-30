package producerconvert

import (
	"bytes"
	"regexp"
	"strings"
)

var shellAssignment = regexp.MustCompile(`^` + assignment)

type shellToken struct {
	value string
	sourceSpan
	substitution bool
}

// Scan literal simple commands for refusal only. Quotes and continuations are
// lexical, not evaluated. Keep original offsets for diagnostics.
func shellCommandRefusals(data []byte, findings map[int]string) {
	var words []shellToken
	redirect := false
	finish := func() {
		if i := shellExecutable(data, words); i < len(words) {
			command := words[i]
			switch shellBasename(command.value) {
			case "tessl":
				args := words[i+1:]
				for len(args) > 0 && len(args[0].value) > 1 && args[0].value[0] == '-' {
					args = args[1:]
				}
				reason := unknownInvocation
				if len(args) > 0 {
					var sub string
					var target []byte
					if len(args) > 1 {
						sub = args[1].value
					}
					argsAfterLint := args[min(2, len(args)):]
					if len(argsAfterLint) > 0 && argsAfterLint[0].value == "--" {
						argsAfterLint = argsAfterLint[1:]
					}
					if len(argsAfterLint) > 0 {
						tok := argsAfterLint[0]
						target = data[tok.start:tok.end]
					}
					reason = operationReason(args[0].value, sub, target)
				}
				findings[command.start] = reason
			case "eval":
				if i+1 < len(words) {
					start, end := words[i+1].start, words[len(words)-1].end
					textCommandRefusals(data[start:end], start, findings)
				}
			case "sh", "bash", "dash", "ksh", "zsh":
				// Preserve conservative detection in literal shell code passed
				// to an interpreter, without evaluating it.
				if i+2 < len(words) && words[i+1].value == "-c" {
					arg := words[i+2]
					textCommandRefusals(data[arg.start:arg.end], arg.start, findings)
				}
			}
		}
		words, redirect = words[:0], false
	}
	for i := 0; i < len(data); {
		if n := shellContinuation(data[i:]); n > 0 {
			i += n
			continue
		}
		switch data[i] {
		case ' ', '\t', '\r':
			i++
		case '\n', ';', '&', '|', '(', ')', '`':
			finish()
			i++
		case '<', '>':
			redirect = true
			i++
			for i < len(data) && strings.ContainsRune("<>&|", rune(data[i])) {
				i++
			}
		case '#':
			end := len(data)
			if n := bytes.IndexByte(data[i:], '\n'); n >= 0 {
				end = i + n
			}
			// Only leading comments are proven outside a here-document.
			textCommandRefusals(data[i:end], i, findings)
			i = end
		default:
			word := readShellWord(data, i)
			i = word.end
			if word.substitution {
				textCommandRefusals(data[word.start:word.end], word.start, findings)
			}
			if !redirect {
				words = append(words, word)
			}
			redirect = false
		}
	}
	finish()
}

func shellExecutable(data []byte, words []shellToken) int {
	i := 0
	for i < len(words) {
		word := words[i]
		raw := data[word.start:word.end]
		if shellAssignment.Match(raw) {
			i++
			continue
		}
		switch word.value {
		case "!", "if", "then", "elif", "else", "while", "until", "do", "{":
			if string(raw) == word.value {
				i++
				continue
			}
		}
		break
	}
	for i < len(words) {
		word := words[i]
		wrapper := shellBasename(word.value)
		if wrapper != "env" && wrapper != "sudo" && word.value != "exec" && word.value != "command" {
			return i
		}
		i++
		for i < len(words) && strings.HasPrefix(words[i].value, "-") {
			option := words[i].value
			i++
			if option == "--" {
				break
			}
			if wrapper == "env" && (option == "-u" || option == "--unset" || option == "-C" || option == "--chdir") {
				i = min(i+1, len(words)) // consume each separate operand, even one named tessl
			}
		}
		if wrapper == "env" {
			for i < len(words) && shellAssignment.MatchString(words[i].value) {
				i++
			}
		}
	}
	return i
}

func shellBasename(word string) string { return word[strings.LastIndexByte(word, '/')+1:] }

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
	word := shellToken{sourceSpan: sourceSpan{start, start}}
	for word.end < len(data) {
		i := word.end
		b := data[i]
		if quote == 0 && strings.ContainsRune(" \t\r\n;&|()<>`", rune(b)) {
			break
		}
		word.end++
		switch {
		case quote != 0 && b == quote:
			quote = 0
		case quote == 0 && (b == '\'' || b == '"'):
			quote = b
		case b == '\\' && quote != '\'' && word.end < len(data):
			if n := shellContinuation(data[i:]); n > 0 {
				word.end = i + n
			} else if next := data[word.end]; quote == 0 || strings.ContainsRune("$`\"\\", rune(next)) {
				value.WriteByte(next)
				word.end++
			} else {
				value.WriteByte(b)
			}
		default:
			if quote == '"' && (b == '`' || b == '$' && word.end < len(data) && data[word.end] == '(') {
				word.substitution = true
			}
			value.WriteByte(b)
		}
	}
	word.value = value.String()
	return word
}
