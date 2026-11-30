package producerconvert

import (
	"slices"
	"strings"
)

// These bindings are source-local evidence, not claims about the caller's
// environment. Unmodeled source-visible changes disable bare utility proofs.
type shellBindings struct {
	names   map[string]bool
	path    bool
	startup bool
}

func (b shellBindings) utility(word shellWordValue) string {
	if !word.literal {
		return ""
	}
	for _, prefix := range []string{"/usr/bin/", "/bin/"} {
		if name, ok := strings.CutPrefix(word.value, prefix); ok {
			return name
		}
	}
	if b.path || b.names[word.value] {
		return ""
	}
	return word.value
}

func (r *shellRegion) bindings(inherited shellBindings) shellBindings {
	b := inherited
	b.names = make(map[string]bool, len(inherited.names))
	for name := range inherited.names {
		b.names[name] = true
	}
	for _, cmd := range r.commands {
		if cmd.function != "" {
			b.names[cmd.function] = true
		}
		var head string
		for _, word := range cmd.words {
			if word.redirect || word.descriptor {
				continue
			}
			name, _, assigned := strings.Cut(word.value, "=")
			if head == "" {
				if shellAssignment.MatchString(word.raw) {
					b.changedVariable(name)
					continue
				}
				switch word.raw {
				case "!", "if", "then", "elif", "else", "while", "until", "do", "{", "command", "exec", "--":
					continue
				}
				head = word.value
				switch head {
				case "alias", "unalias", "hash", "enable", ".", "source", "eval", "builtin":
					b.path, b.startup = true, true
				}
				continue
			}
			switch head {
			case "function":
				b.names[word.value] = true
				head = "function-name"
			case "export", "readonly", "unset", "local", "typeset", "declare", "read", "getopts", "let", "printf":
				if assigned || head != "printf" {
					b.changedVariable(name)
				}
			}
			if head == "printf" && word.value == "-v" {
				head = "read"
			}
		}
	}
	return b
}

func (b *shellBindings) changedVariable(name string) {
	switch name {
	case "PATH":
		b.path = true
	case "ENV", "BASH_ENV", "SHELLOPTS", "BASHOPTS", "ZDOTDIR":
		b.startup = true
	}
}

func (r *shellRegion) refusals(depth int, inherited shellBindings, uncertain bool, preserve func(sourceSpan), report func(int, string)) {
	uncertain = uncertain || r.uncertain
	bindings := r.bindings(inherited)
	for _, occurrence := range r.opaque {
		report(occurrence.at, occurrence.reason)
	}
	for _, cmd := range r.commands {
		if !uncertain && !cmd.uncertain && cmd.function == "" && len(cmd.words) == 2 &&
			!cmd.words[0].redirect && bindings.utility(cmd.words[0]) == "curl" {
			url := cmd.words[1]
			match := publicRepositoryURLs.FindStringIndex(url.value)
			if !url.redirect && url.literal && match != nil && match[0] == 0 && match[1] == len(url.value) {
				// An exact public repository URL in curl's target slot
				// is provenance, not an access to local checkout state.
				preserve(sourceSpan{url.offsets[0], url.offsets[len(url.offsets)-1] + 1})
				continue
			}
		}
		for _, word := range cmd.words {
			for _, child := range word.children {
				child.refusals(depth+1, bindings, uncertain || cmd.uncertain, preserve, report)
			}
			word.stateEvidence(report)
		}
		if uncertain || cmd.uncertain || cmd.function != "" {
			refuseWords(cmd.words, false, report)
		} else {
			bindings.command(cmd.words, depth, preserve, report)
		}
	}
}

func (w shellWordValue) stateEvidence(report func(int, string)) {
	for _, rule := range statePatterns {
		for _, match := range rule.pattern.FindAllStringIndex(w.value, -1) {
			report(w.offsets[match[0]], rule.reason)
		}
	}
	for _, at := range metadataOffsets([]byte(w.value)) {
		report(w.offsets[at], retiredMetadataDependency)
	}
}

func refuseWords(words []shellWordValue, executable bool, report func(int, string)) {
	for i, word := range words {
		for _, e := range word.evidence {
			reason := literalShellReason(e.reason)
			if strings.EqualFold(shellBasename(word.value), "tessl") && word.literal {
				args := words[i+1:]
				for len(args) != 0 && args[0].literal && strings.HasPrefix(args[0].value, "-") && len(args[0].value) > 1 {
					args = args[1:]
				}
				if len(args) != 0 || executable && i == 0 {
					reason = operationReason(args)
					if !executable || i != 0 {
						reason = literalShellReason(reason)
					}
				}
			}
			report(e.at, reason)
		}
	}
}

func (b shellBindings) command(input []shellWordValue, depth int, preserve func(sourceSpan), report func(int, string)) {
	var words, assignments []shellWordValue
	for _, word := range input {
		if word.redirect {
			if !word.literal {
				refuseWords([]shellWordValue{word}, false, report)
			}
			continue // lexical redirection target, not argv
		}
		if !word.descriptor {
			words = append(words, word)
		}
	}
	for len(words) != 0 {
		switch words[0].raw {
		case "!", "if", "then", "elif", "else", "while", "until", "do", "{":
			words = words[1:]
			continue
		}
		if shellAssignment.MatchString(words[0].raw) {
			assignments = append(assignments, words[0])
			words = words[1:]
			continue
		}
		break
	}

	split, external := false, false
	for len(words) != 0 {
		launcher := b.utility(words[0])
		switch launcher {
		case "command", "exec":
			if external || strings.Contains(words[0].value, "/") {
				goto consumer
			}
		case "env", "sudo":
			external = true
		default:
			goto consumer
		}
		words = words[1:]
		for len(words) != 0 && strings.HasPrefix(words[0].value, "-") {
			option := words[0].value
			if !words[0].literal {
				goto consumer
			}
			if option == "--" {
				words = words[1:]
				break
			}
			switch {
			case launcher == "env" && option == "-i":
				words = words[1:]
			case launcher == "env" && (option == "-u" || option == "--unset" || option == "-C" || option == "--chdir"),
				launcher == "sudo" && (option == "-u" || option == "--user" || option == "-g" || option == "--group"):
				if len(words) < 2 || !words[1].literal || strings.HasPrefix(words[1].value, "-") {
					goto consumer
				}
				if launcher == "env" && (option == "-u" || option == "--unset") {
					b.changedVariable(words[1].value)
				}
				words = words[2:]
			case launcher == "env" && !split:
				decoded, skip, ok := splitEnvWords(words)
				if !ok {
					goto consumer
				}
				for _, w := range decoded {
					w.stateEvidence(report)
				}
				words, split = slices.Concat(decoded, words[skip:]), true
			default:
				goto consumer
			}
		}
		if launcher == "env" {
			for len(words) != 0 && shellAssignment.MatchString(words[0].value) {
				assignments = append(assignments, words[0])
				name, _, _ := strings.Cut(words[0].value, "=")
				b.changedVariable(name)
				words = words[1:]
			}
		}
	}
consumer:
	if len(words) != 0 {
		name := b.utility(words[0])
		if name == "printf" && shellPrint(words) {
			// Only the exact literal data operand is proved, not the
			// format, expansions, redirections or other occurrences.
			for _, w := range words[2:] {
				if w.literal && (w.value == "tessl.json" ||
					strings.HasSuffix(w.value, retiredManifestSuffix) && publicRepositoryURLs.FindString(w.value) == w.value) {
					preserve(sourceSpan{w.offsets[0], w.offsets[len(w.offsets)-1] + 1})
				}
			}
			for _, w := range assignments {
				// A standard printf does not interpret the value of a
				// literal application variable as a command.
				if !w.literal || !strings.HasPrefix(w.value, "MODE=") {
					refuseWords([]shellWordValue{w}, false, report)
				}
			}
			return
		}
		spelling := shellBasename(words[0].value)
		if (spelling == "sh" || spelling == "bash" || spelling == "dash" || spelling == "ksh" || spelling == "zsh") &&
			b.interpreter(name == spelling && !b.startup, spelling, words[1:], depth, preserve, report) {
			refuseWords(assignments, false, report)
			return
		}
	}
	refuseWords(assignments, false, report)
	refuseWords(words, true, report)
}

func shellPrint(words []shellWordValue) bool {
	return len(words) > 1 && words[1].literal && !strings.HasPrefix(words[1].value, "-") &&
		!strings.Contains(words[1].value, "%n")
}

func (b shellBindings) interpreter(bound bool, name string, words []shellWordValue, depth int, preserve func(sourceSpan), report func(int, string)) bool {
	var command, noexec, interactive bool
	for len(words) != 0 && strings.HasPrefix(words[0].value, "-") {
		w := words[0]
		words = words[1:]
		if !w.literal {
			return false
		}
		if w.value == "--" {
			break
		}
		flags := w.value[1:]
		if flags == "" || strings.Trim(flags, "abCefhmnuvxci") != "" {
			return false
		}
		command = command || strings.ContainsRune(flags, 'c')
		noexec = noexec || strings.ContainsRune(flags, 'n')
		interactive = interactive || strings.ContainsRune(flags, 'i')
	}
	if !command || len(words) == 0 || strings.HasPrefix(words[0].value, "+") || depth >= maxShellDepth {
		return false
	}
	body := words[0]
	prove := bound && body.literal && !interactive
	if prove && name == "sh" && noexec {
		return true // lexical children were already classified in the parent
	}

	l := shellLexer{shellSource: shellSource{data: []byte(body.value), offsets: body.offsets}}
	region, complete := l.region(0, depth+1)
	if !prove {
		region.opaque = append(region.opaque, l.rawEvidence(0)...)
	}
	region.refusals(depth+1, b, !prove, preserve, report)
	if prove && complete {
		for _, comment := range region.comments {
			preserve(l.original(comment))
		}
	}
	for slot, w := range words[1:] {
		if !complete || !prove || !region.printSlot(b, slot) {
			refuseWords([]shellWordValue{w}, false, report)
		}
	}
	return true
}

// An interpreter argument is proved only for its exact used slot in a
// single, fixed-format, print-only body. Slot zero is the shell name.
func (r *shellRegion) printSlot(b shellBindings, slot int) bool {
	if len(r.commands) != 1 || r.opaque != nil {
		return false
	}
	cmd := r.commands[0]
	if cmd.uncertain || cmd.grouped || cmd.function != "" || !shellPrint(cmd.words) || b.utility(cmd.words[0]) != "printf" {
		return false
	}
	used := false
	for i, w := range cmd.words {
		if w.redirect || len(w.children) != 0 {
			return false
		}
		if w.literal {
			continue
		}
		if i < 2 {
			return false
		}
		if w.raw == `"$@"` || w.raw == `"$*"` {
			used = used || slot > 0
		} else if len(w.raw) == 4 && strings.HasPrefix(w.raw, `"$`) && w.raw[3] == '"' && decimal(w.raw[2:3]) {
			used = used || slot == int(w.raw[2]-'0')
		} else {
			return false
		}
	}
	return used
}

// A simple literal split adds words before the remaining argv. Each decoded
// word retains its original offsets, including across quoted newlines.
func splitEnvWords(words []shellWordValue) ([]shellWordValue, int, bool) {
	option := words[0].value
	operand, skip, prefix := words[0], 1, 0
	switch {
	case option == "-S" || option == "--split-string":
		if len(words) < 2 {
			return nil, 0, false
		}
		operand, skip = words[1], 2
	case strings.HasPrefix(option, "-S"):
		prefix = len("-S")
	case strings.HasPrefix(option, "--split-string="):
		prefix = len("--split-string=")
	default:
		return nil, 0, false
	}
	if !operand.literal || strings.ContainsAny(operand.value[prefix:], "\\$#`") {
		return nil, 0, false
	}
	l := shellLexer{shellSource: shellSource{data: []byte(operand.value[prefix:]), offsets: operand.offsets[prefix:]}}
	var split []shellWordValue
	for l.i < len(l.data) {
		if strings.ContainsRune(" \t\r\n", rune(l.data[l.i])) {
			l.i++
			continue
		}
		at := l.i
		word, ok := l.word(0, 0)
		if l.i == at || !ok || !word.literal {
			return nil, 0, false
		}
		word.evidence = shellWordEvidence(word.value, word.offsets)
		split = append(split, word)
	}
	return split, skip, true
}
