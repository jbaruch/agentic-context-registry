package adapter

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// MatchesHookSignature recognizes the same adapter-rendered handler with
// older package arguments or executable name. Require the entire native envelope, including
// sibling fields and the translator wrapper, not a path in arbitrary text.
func MatchesHookSignature(entry ConfigEntry, current, observed []byte) bool {
	if entry.Owner.Kind != ArtifactHook {
		return false
	}
	name, err := NativeArtifactName(entry.Owner.Source, entry.Owner.ArtifactID)
	root := nativeRoot(entry.AdapterID)
	if err != nil || root == "" {
		return false
	}
	directory := root + "/hooks/" + name + "/"
	target := directory + SourceBasename(entry.Owner.SourcePath)
	want, old := string(current), string(observed)
	if entry.AdapterID == "claude-code" {
		// Claude uses exec form. Require a single handler and a literal argument vector.
		const prefix = `{"hooks":[{"type":"command","command":`
		const suffix = `}]}`
		if !strings.HasPrefix(old, prefix) || !strings.HasSuffix(old, suffix) {
			return false
		}
		value := old[len(prefix) : len(old)-len(suffix)]
		quoted, err := strconv.QuotedPrefix(value)
		if err != nil {
			return false
		}
		var command string
		if json.Unmarshal([]byte(quoted), &command) != nil {
			return false
		}
		leaf, ok := strings.CutPrefix(command, "${CLAUDE_PROJECT_DIR}/"+directory)
		if !ok || !hookLeaf(leaf) {
			return false
		}
		vector, ok := strings.CutPrefix(value[len(quoted):], `,"args":`)
		return ok && stringArgs([]byte(vector)) != nil
	}
	// Compare everything outside the command string byte for byte. This also
	// keeps comments, extra handlers, and unrelated TOML keys out of ownership.
	key := `"command":`
	if entry.AdapterID == "codex" {
		key = "\ncommand = "
	}
	before, value, ok := strings.Cut(want, key)
	if !ok || !strings.HasPrefix(old, before+key) {
		return false
	}
	quoted, err := strconv.QuotedPrefix(value)
	if err != nil {
		return false
	}
	previous := old[len(before)+len(key):]
	prior, err := strconv.QuotedPrefix(previous)
	if err != nil {
		return false
	}
	command, err := strconv.Unquote(quoted)
	if err != nil {
		return false
	}
	priorCommand, err := strconv.Unquote(prior)
	if err != nil {
		return false
	}
	end := "\nacr_hook_status=$?\n"
	if entry.AdapterID == "grok" {
		end = "; then acr_hook_status=0; else acr_hook_status=$?; fi\n"
		command = strings.ReplaceAll(command, `'"'"'`, "'")
		inner, ok := strings.CutPrefix(priorCommand, "/bin/bash -c '")
		if !ok || !strings.HasSuffix(inner, "'") {
			return false
		}
		inner = strings.ReplaceAll(inner[:len(inner)-1], `'"'"'`, "'")
		if "/bin/bash -c "+SingleQuote(inner) != priorCommand {
			return false
		}
		priorCommand = "/bin/bash -c '" + inner + "'"
	}
	// Identify the actual invocation, not a path in a diagnostic. The
	// command uses shell quoting around the executable, while the same
	// path inside diagnostic messages is already part of a quoted string.
	invocation := ShellJoin("", []string{entry.AdapterID, string(entry.Owner.Event)}) + " "
	prefix, rest, ok := strings.Cut(command, invocation+ShellQuote(target))
	if !ok {
		return false
	}
	oldPrefix, oldRest, ok := strings.Cut(priorCommand, invocation)
	if !ok {
		return false
	}
	word := literalWord.FindString(oldRest)
	if word == "" {
		return false
	}
	oldTarget := word
	if word[0] == '\'' {
		oldTarget = strings.ReplaceAll(word[1:len(word)-1], `'"'"'`, "'")
	}
	leaf, ok := strings.CutPrefix(oldTarget, directory)
	if !ok || !hookLeaf(leaf) || ShellQuote(oldTarget) != word {
		return false
	}
	_, suffix, ok := strings.Cut(rest, end)
	if !ok {
		return false
	}
	if oldTarget != target {
		prefix = replaceDiagnosticPath(prefix, target, oldTarget)
		suffix = replaceDiagnosticPath(suffix, target, oldTarget)
	}
	args, ok := strings.CutSuffix(oldRest[len(word):], end+suffix)
	if !ok || oldPrefix != prefix || !literalHookArgs.MatchString(args) {
		return false
	}
	wantTail, oldTail := value[len(quoted):], previous[len(prior):]
	if entry.AdapterID == "codex" && strings.Contains(wantTail, "command_windows = ") {
		return matchesWindowsPayload(wantTail, oldTail, oldTarget, args)
	}
	return wantTail == oldTail
}

func hookLeaf(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

// ACR prints the same diagnostic as plain text and, for some events,
// inside JSON. Both are single-quoted shell literals.
func replaceDiagnosticPath(text, target, oldTarget string) string {
	escape := func(value string) string { return strings.ReplaceAll(value, "'", `'"'"'`) }
	encoded := func(value string) string {
		raw, _ := json.Marshal(value)
		return escape(string(raw[1 : len(raw)-1]))
	}
	return strings.NewReplacer("ACR hook "+escape(target)+" (", "ACR hook "+escape(oldTarget)+" (",
		"ACR hook "+encoded(target)+" (", "ACR hook "+encoded(oldTarget)+" (").Replace(text)
}

// The Windows launcher carries the same executable and arguments as a
// base64 JSON vector. Require both commands to agree and the rest of the
// PowerShell launcher to be byte-identical.
func matchesWindowsPayload(want, old, target, args string) bool {
	const marker = " -I $runtime codex pre-tool-use '"
	before, rest, ok := strings.Cut(want, marker)
	if !ok {
		return false
	}
	_, after, ok := strings.Cut(rest, "'")
	if !ok {
		return false
	}
	payload, ok := strings.CutPrefix(old, before+marker)
	if !ok {
		return false
	}
	payload, ok = strings.CutSuffix(payload, "'"+after)
	if !ok {
		return false
	}
	raw, err := base64.StdEncoding.Strict().DecodeString(payload)
	argv := stringArgs(raw)
	return err == nil && len(argv) > 0 && argv[0] == target && ShellJoin("", argv[1:]) == args
}

// Unmarshalling into []string silently turns JSON null into "".
func stringArgs(raw []byte) []string {
	var values []*string
	if json.Unmarshal(raw, &values) != nil || values == nil {
		return nil
	}
	args := make([]string, len(values))
	for i, value := range values {
		if value == nil {
			return nil
		}
		args[i] = *value
	}
	return args
}

// ShellJoin emits plain words or single-quoted literals with escaped quotes.
// Never accept additional shell commands, substitutions or redirections.
const hookWord = "(?:[^ \\t\\r\\n'\"\\\\$`;&|<>()*?\\[\\]{}!#~][^ \\t\\r\\n'\"\\\\$`;&|<>()*?\\[\\]{}!]*|'[^']*'(?:\"'\"'[^']*')*)"

var literalWord = regexp.MustCompile("^" + hookWord)
var literalHookArgs = regexp.MustCompile("^(?: " + hookWord + ")*$")
