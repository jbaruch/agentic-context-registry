package adapter

import (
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
		var args []string
		return ok && json.Unmarshal([]byte(vector), &args) == nil && args != nil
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
	if err != nil || previous[len(prior):] != value[len(quoted):] {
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
	// A package can rename its executable within the same artifact directory.
	// Only substitute a simple basename, then verify the whole wrapper.
	if !strings.Contains(priorCommand, "ACR hook "+target+" (") {
		_, after, found := strings.Cut(priorCommand, "ACR hook "+directory)
		leaf, _, ok := strings.Cut(after, " (")
		if !found || !ok || !simpleHookLeaf.MatchString(leaf) || !hookLeaf(leaf) || !simpleHookLeaf.MatchString(SourceBasename(target)) {
			return false
		}
		command = strings.ReplaceAll(command, target, directory+leaf)
		target = directory + leaf
	}
	invocation := ShellJoin("", []string{entry.AdapterID, string(entry.Owner.Event), target})
	prefix, rest, ok := strings.Cut(command, invocation)
	if !ok || !strings.HasPrefix(priorCommand, prefix+invocation) {
		return false
	}
	_, suffix, ok := strings.Cut(rest, end)
	if !ok {
		return false
	}
	args, ok := strings.CutSuffix(priorCommand[len(prefix)+len(invocation):], end+suffix)
	return ok && literalHookArgs.MatchString(args)
}

func hookLeaf(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

var simpleHookLeaf = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

// ShellJoin emits plain words or single-quoted literals with escaped quotes.
// Never accept additional shell commands, substitutions or redirections.
var literalHookArgs = regexp.MustCompile("^(?: (?:[^ \\t\\r\\n'\"\\\\$`;&|<>()*?\\[\\]{}!#~][^ \\t\\r\\n'\"\\\\$`;&|<>()*?\\[\\]{}!]*|'[^']*'(?:\"'\"'[^']*')*))*$")
