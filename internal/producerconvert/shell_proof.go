package producerconvert

import (
	"maps"
	"slices"
	"strings"
)

// Source-local binding proof. A known lookup change affects bare names, but
// an opaque effect leaves neither a bare nor an explicit utility established.
type shellBindings struct {
	names   map[string]bool
	path    bool
	unknown bool
}

func shellUtility(word shellWordValue) string {
	if !word.literal {
		return ""
	}
	for _, prefix := range []string{"/usr/bin/", "/bin/"} {
		if name, ok := strings.CutPrefix(word.value, prefix); ok {
			return name
		}
	}
	return word.value
}

func (b shellBindings) bound(word shellWordValue) bool {
	if b.unknown || !word.literal {
		return false
	}
	if name := shellUtility(word); name != word.value {
		return true
	}
	return !b.path && !b.names[word.value]
}

type shellPreserve func(span sourceSpan, commandsOnly bool)

func (preserve shellPreserve) all(span sourceSpan) { preserve(span, false) }

// Walk in source order. Unknown effects have no refusal of their own, but
// cannot establish the context for a later exemption. Direct output excludes
// capture and redirection visible in the source, not inherited descriptors.
func (r *shellRegion) refusals(depth int, b shellBindings, uncertain, directOutput bool, preserve shellPreserve, report func(int, string)) bool {
	uncertain = uncertain || r.uncertain
	b.names = maps.Clone(b.names)
	for _, occurrence := range r.opaque {
		report(occurrence.at, occurrence.reason)
	}
	if !uncertain {
		for _, comment := range r.comments {
			preserve.all(comment)
		}
	}
	for _, cmd := range r.commands {
		if cmd.body != nil {
			// A definition changes lookup, not the shell state of its
			// body. The body may be called under a different binding.
			cmd.body.refusals(depth+1, shellBindings{unknown: true}, uncertain, false, preserve, report)
			if b.names == nil {
				b.names = make(map[string]bool)
			}
			b.names[cmd.function] = true
			continue
		}
		contextUnknown := uncertain || cmd.uncertain
		for _, word := range cmd.words {
			b.unknown = b.unknown || word.opaque
			for _, child := range word.children {
				if !child.refusals(depth+1, b, contextUnknown, false, preserve, report) {
					b.unknown = true
				}
			}
			word.stateEvidence(report)
		}
		if contextUnknown {
			refuseWords(cmd.words, false, report)
			b.unknown = true
		} else if !b.command(cmd.words, depth, directOutput, preserve, report) {
			b.unknown = true
		}
	}
	return !uncertain && !r.incomplete && !b.unknown
}

// A data role is not a blanket exemption for other local state dependencies.
func proveShellData(w shellWordValue, manifest bool, preserve func(sourceSpan)) {
	if !w.literal {
		return
	}
	state := false
	w.stateEvidence(func(int, string) { state = true })
	if state && !(manifest && (w.value == "tessl.json" ||
		strings.HasSuffix(w.value, retiredManifestSuffix) && publicRepositoryURLs.FindString(w.value) == w.value)) {
		return
	}
	if len(w.offsets) != 0 {
		preserve(sourceSpan{w.offsets[0], w.offsets[len(w.offsets)-1] + 1})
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

func (b *shellBindings) command(input []shellWordValue, depth int, directOutput bool, preserve shellPreserve, report func(int, string)) bool {
	var words, assignments, targets, options []shellWordValue
	for _, word := range input {
		switch {
		case word.redirect:
			targets = append(targets, word)
		case !word.descriptor:
			words = append(words, word)
		}
	}
	directOutput = directOutput && len(targets) == 0
	if len(words) != 0 && words[0].raw == "!" {
		words = words[1:]
	}
	for len(words) != 0 && shellAssignment.MatchString(words[0].raw) {
		assignments = append(assignments, words[0])
		words = words[1:]
	}
	// Prefix assignments are local to the invocation. Only a standalone
	// literal PATH assignment establishes a lookup-only change afterward.
	local := *b
	for _, word := range assignments {
		local.assignment(word)
	}
	if len(words) == 0 {
		b.path = local.path
	}

	trusted, split, external, wrapped := !local.unknown, false, false, false
	for len(words) != 0 {
		launcher := shellUtility(words[0])
		switch launcher {
		case "command", "exec":
			if external || launcher != words[0].value {
				goto consumer
			}
		case "env", "sudo":
		default:
			goto consumer
		}
		if !local.bound(words[0]) {
			trusted = false
		}
		external = external || launcher == "env" || launcher == "sudo"
		wrapped = true
		words = words[1:]
		for len(words) != 0 && strings.HasPrefix(words[0].value, "-") {
			option := words[0].value
			if !words[0].literal {
				trusted = false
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
					trusted = false
					goto consumer
				}
				if launcher == "env" && (option == "-u" || option == "--unset") && words[1].value == "PATH" {
					local.path = true
				}
				options = append(options, words[1])
				words = words[2:]
			case launcher == "env" && !split:
				decoded, skip, ok := splitEnvWords(words)
				if !ok {
					trusted = false
					goto consumer
				}
				refuseWords(words[:skip], false, report)
				for _, w := range decoded {
					w.stateEvidence(report)
				}
				words, split = slices.Concat(decoded, words[skip:]), true
			default:
				trusted = false
				goto consumer
			}
		}
		if launcher == "env" {
			for len(words) != 0 && shellAssignment.MatchString(words[0].value) {
				assignments = append(assignments, words[0])
				local.assignment(words[0])
				words = words[1:]
			}
		}
	}

consumer:
	known := false
	var data []shellWordValue
	trusted = trusted && !local.unknown
	if len(words) == 0 {
		known = trusted && !wrapped
	} else {
		name := shellUtility(words[0])
		bound := trusted && local.bound(words[0])
		switch {
		case name == "printf" && bound && shellPrint(words):
			known = true
			// Keep state evidence even when command text is proven inert.
			if offsets := words[1].offsets; directOutput && len(offsets) != 0 {
				preserve(sourceSpan{offsets[0], offsets[len(offsets)-1] + 1}, true)
			}
			data, words = words[2:], words[:2]
		case name == "curl" && bound && !wrapped && len(input) == 2 && len(words) == 2 &&
			words[1].literal && publicRepositoryURLs.FindString(words[1].value) == words[1].value && words[1].value != "":
			known = true
			url := words[1]
			preserve.all(sourceSpan{url.offsets[0], url.offsets[len(url.offsets)-1] + 1})
		case (name == ":" || name == "set") && bound && !wrapped && name == words[0].value && len(assignments) == 0:
			known = name == ":"
			if name == "set" && len(words) > 1 {
				known = !slices.ContainsFunc(words[1:], func(w shellWordValue) bool {
					return !w.literal || !strings.HasPrefix(w.value, "-") || len(w.value) == 1 || strings.Trim(w.value[1:], "eu") != ""
				})
			}
		default:
			spelling := shellBasename(words[0].value)
			switch spelling {
			case "sh", "bash", "dash", "ksh", "zsh":
				if handled, effectsKnown := local.interpreter(bound && name == spelling, spelling, words[1:], depth, directOutput, preserve, report); handled {
					known, words = effectsKnown, words[:1]
				}
			}
		}
	}
	refuseWords(words, true, report)
	for _, w := range data {
		refuseWords([]shellWordValue{w}, false, report)
		if directOutput {
			proveShellData(w, true, preserve.all)
		}
	}
	for _, w := range targets {
		refuseWords([]shellWordValue{w}, false, report)
		if trusted {
			proveShellData(w, false, preserve.all)
		}
	}
	for _, w := range options {
		refuseWords([]shellWordValue{w}, false, report)
		if trusted {
			proveShellData(w, false, preserve.all)
		}
	}
	for _, w := range assignments {
		refuseWords([]shellWordValue{w}, false, report)
	}
	return known
}

func (b *shellBindings) assignment(w shellWordValue) {
	name, _, _ := strings.Cut(w.value, "=")
	switch {
	case w.literal && name == "PATH":
		b.path = true
	case w.literal && name == "MODE":
	default:
		b.unknown = true
	}
}

func shellPrint(words []shellWordValue) bool {
	if len(words) < 2 || !words[1].literal || strings.HasPrefix(words[1].value, "-") {
		return false
	}
	format := words[1].value
	for {
		_, tail, found := strings.Cut(format, "%")
		if !found {
			return true
		}
		if len(tail) == 0 || tail[0] != 's' && tail[0] != '%' {
			return false
		}
		format = tail[1:]
	}
}

func (b shellBindings) interpreter(bound bool, name string, words []shellWordValue, depth int, directOutput bool, preserve shellPreserve, report func(int, string)) (handled, known bool) {
	var command, noexec, interactive bool
	for len(words) != 0 && strings.HasPrefix(words[0].value, "-") {
		w := words[0]
		words = words[1:]
		if !w.literal {
			return false, false
		}
		if w.value == "--" {
			break
		}
		flags := w.value[1:]
		if flags == "" || strings.Trim(flags, "abCefhmnuvxci") != "" {
			return false, false
		}
		command = command || strings.ContainsRune(flags, 'c')
		noexec = noexec || strings.ContainsRune(flags, 'n')
		interactive = interactive || strings.ContainsRune(flags, 'i')
	}
	if !command || len(words) == 0 || strings.HasPrefix(words[0].value, "+") || depth >= maxShellDepth {
		return false, false
	}
	body := words[0]
	l := shellLexer{shellSource: shellSource{data: []byte(body.value), offsets: body.offsets}}
	region, complete := l.region(0, depth+1, false)
	prove := bound && body.literal && !interactive && complete
	if !prove {
		region.opaque = append(region.opaque, l.rawEvidence(0)...)
	}
	if prove && name == "sh" && noexec {
		for _, occurrence := range l.rawEvidence(0) {
			report(occurrence.at, occurrence.reason)
		}
		if len(l.data) != 0 {
			preserve.all(l.original(sourceSpan{0, len(l.data)}))
		}
		refuseWords(words[1:], false, report)
		return true, true // parent-shell expansions were already classified
	}

	known = region.refusals(depth+1, b, !prove, directOutput, preserve, report)
	for slot, w := range words[1:] {
		refuseWords([]shellWordValue{w}, false, report)
		if directOutput && known && region.printSlot(b, slot) {
			proveShellData(w, false, preserve.all)
		}
	}
	return true, known
}

// An interpreter argument is proved only for its exact used slot in a
// single, fixed-format, print-only body. Slot zero is the shell name.
func (r *shellRegion) printSlot(b shellBindings, slot int) bool {
	if len(r.commands) != 1 {
		return false
	}
	cmd := r.commands[0]
	if cmd.uncertain || cmd.body != nil || !shellPrint(cmd.words) || shellUtility(cmd.words[0]) != "printf" || !b.bound(cmd.words[0]) {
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
		switch {
		case i < 2:
			return false
		case w.raw == `"$@"` || w.raw == `"$*"`:
			used = used || slot > 0
		case len(w.raw) == 4 && strings.HasPrefix(w.raw, `"$`) && w.raw[3] == '"' && decimal(w.raw[2:3]):
			used = used || slot == int(w.raw[2]-'0')
		default:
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
	if !operand.literal || strings.ContainsAny(operand.value[prefix:], "\\$#`\r\v\f") {
		return nil, 0, false
	}
	l := shellLexer{shellSource: shellSource{data: []byte(operand.value[prefix:]), offsets: operand.offsets[prefix:]}}
	var split []shellWordValue
	for l.i < len(l.data) {
		if strings.ContainsRune(" \t\n", rune(l.data[l.i])) {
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
