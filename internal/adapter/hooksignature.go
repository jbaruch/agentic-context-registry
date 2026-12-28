package adapter

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// ClaudeHookProjectPrefix anchors a shell command to Claude's project directory
// or to the shell's working directory when the host does not supply it.
const ClaudeHookProjectPrefix = `"${CLAUDE_PROJECT_DIR:-$PWD}"/`

// MatchesHookSignature recognizes the same adapter-rendered handler with
// older package arguments or executable name. Require the entire native envelope, including
// sibling fields and the translator wrapper, not a path in arbitrary text.
func MatchesHookSignature(entry ConfigEntry, current, observed []byte) (bool, error) {
	if entry.Owner.Kind != ArtifactHook {
		return false, nil
	}
	name, err := NativeArtifactName(entry.Owner.Source, entry.Owner.ArtifactID)
	root := nativeRoot(entry.AdapterID)
	if err != nil || root == "" {
		return false, nil
	}
	directory := root + "/hooks/" + name + "/"
	target := directory + SourceBasename(entry.Owner.SourcePath)
	want, old := withoutToolMatcher(entry, string(current)), withoutToolMatcher(entry, string(observed))
	if entry.AdapterID == "claude-code" {
		// Require a single handler and a literal invocation in either supported form.
		const prefix = `{"hooks":[{"type":"command","command":`
		const suffix = `}]}`
		if !strings.HasPrefix(old, prefix) || !strings.HasSuffix(old, suffix) {
			return false, nil
		}
		value := old[len(prefix) : len(old)-len(suffix)]
		quoted, err := strconv.QuotedPrefix(value)
		if err != nil {
			return false, nil
		}
		var command string
		if json.Unmarshal([]byte(quoted), &command) != nil {
			return false, nil
		}
		command = stripRecordedHookGuard(command)
		if words, ok := strings.CutPrefix(command, ClaudeHookProjectPrefix); ok {
			word := claudeShellPath.FindString(words)
			if word == "" {
				return false, nil
			}
			oldTarget := strings.ReplaceAll(word[1:len(word)-1], `'"'"'`, "'")
			leaf, ok := strings.CutPrefix(oldTarget, directory)
			if !ok || !hookLeaf(leaf) {
				return false, nil
			}
			if value[len(quoted):] != "" || !claudeShellArgs.MatchString(words[len(word):]) {
				return false, diagnostic.WithRealizeRetry(fmt.Errorf("invalid Claude command handler shape for %q", command), "remove the stale entry, then repeat realization")
			}
			return true, nil
		}
		leaf, ok := strings.CutPrefix(command, "${CLAUDE_PROJECT_DIR}/"+directory)
		if !ok || !hookLeaf(leaf) {
			return false, nil
		}
		vector, ok := strings.CutPrefix(value[len(quoted):], `,"args":`)
		if !ok || stringArgs([]byte(vector)) == nil {
			return false, diagnostic.WithRealizeRetry(fmt.Errorf("invalid Claude command handler shape for %q", command), "remove the stale entry, then repeat realization")
		}
		return true, nil
	}
	// Compare everything outside the command string byte for byte. This also
	// keeps comments, extra handlers, and unrelated TOML keys out of ownership.
	key := `"command":`
	if entry.AdapterID == "codex" {
		key = "\ncommand = "
	} else if entry.AdapterID == "copilot" {
		key = `"bash":`
	}
	before, value, ok := strings.Cut(want, key)
	if !ok || !strings.HasPrefix(old, before+key) {
		return false, nil
	}
	quoted, err := strconv.QuotedPrefix(value)
	if err != nil {
		return false, nil
	}
	previous := old[len(before)+len(key):]
	prior, err := strconv.QuotedPrefix(previous)
	if err != nil {
		return false, nil
	}
	command, err := strconv.Unquote(quoted)
	if err != nil {
		return false, nil
	}
	priorCommand, err := strconv.Unquote(prior)
	if err != nil {
		return false, nil
	}
	command, priorCommand = stripRecordedHookGuard(command), stripRecordedHookGuard(priorCommand)
	end := "\nacr_hook_status=$?\n"
	if entry.AdapterID == "copilot" || entry.AdapterID == "grok" {
		end = "; then acr_hook_status=0; else acr_hook_status=$?; fi\n"
	}
	if entry.AdapterID == "grok" {
		command = strings.ReplaceAll(command, `'"'"'`, "'")
		inner, ok := strings.CutPrefix(priorCommand, "/bin/bash -c '")
		if !ok || !strings.HasSuffix(inner, "'") {
			return false, nil
		}
		inner = strings.ReplaceAll(inner[:len(inner)-1], `'"'"'`, "'")
		if "/bin/bash -c "+SingleQuote(inner) != priorCommand {
			return false, nil
		}
		priorCommand = "/bin/bash -c '" + inner + "'"
	}
	// Identify the actual invocation, not a path in a diagnostic. The
	// command uses shell quoting around the executable, while the same
	// path inside diagnostic messages is already part of a quoted string.
	invocation := ShellJoin("", []string{entry.AdapterID, string(entry.Owner.Event)}) + " "
	prefix, rest, ok := strings.Cut(command, invocation+ShellQuote(target))
	if !ok {
		return false, nil
	}
	oldPrefix, oldRest, ok := strings.Cut(priorCommand, invocation)
	if !ok {
		return false, nil
	}
	// A diagnostic filename can precede the real invocation. Once the
	// executable starts in this directory, repeated words can be arguments.
	if !strings.HasPrefix(strings.TrimPrefix(oldRest, "'"), directory) &&
		strings.Contains(oldPrefix, "ACR hook "+directory) && strings.Contains(oldRest, invocation) {
		return false, diagnostic.WithRealizeRetry(fmt.Errorf("ambiguous hook invocation in %q", directory), "remove the stale entry, then repeat realization")
	}
	word := literalWord.FindString(oldRest)
	if word == "" {
		return false, nil
	}
	oldTarget := word
	if word[0] == '\'' {
		oldTarget = strings.ReplaceAll(word[1:len(word)-1], `'"'"'`, "'")
	}
	leaf, ok := strings.CutPrefix(oldTarget, directory)
	if !ok || !hookLeaf(leaf) || ShellQuote(oldTarget) != word {
		return false, nil
	}
	// Once the invocation identifies this handler, treating it as unrelated
	// would append a second active command.
	stale := func() error {
		return diagnostic.WithRealizeRetry(fmt.Errorf("cannot verify hook handler %q", oldTarget), "remove the stale entry, then repeat realization")
	}
	_, suffix, ok := strings.Cut(rest, end)
	if !ok {
		return false, stale()
	}
	if oldTarget != target {
		prefix = replaceDiagnosticPath(prefix, target, oldTarget)
		suffix = replaceDiagnosticPath(suffix, target, oldTarget)
	}
	args, ok := strings.CutSuffix(oldRest[len(word):], end+suffix)
	if !ok || oldPrefix != prefix || !literalHookArgs.MatchString(args) {
		return false, stale()
	}
	wantTail, oldTail := value[len(quoted):], previous[len(prior):]
	matched := wantTail == oldTail
	if entry.AdapterID == "codex" && strings.Contains(wantTail, "command_windows = ") {
		matched = matchesWindowsPayload(wantTail, oldTail, oldTarget, args)
	}
	if !matched {
		return false, stale()
	}
	return true, nil
}

// Recognize earlier guards only for ownership during a full rewrite. Their
// session_id-only checks and silent exits are unsafe for retained dispatch.
func stripRecordedHookGuard(command string) string {
	for _, guard := range hookGuards {
		if body, ok := strings.CutPrefix(command, guard.markers); ok {
			return body
		}
		if body, ok := strings.CutPrefix(command, hookFunction); ok {
			guard.sessionField = "session_id"
			if body, ok := strings.CutSuffix(body, guard.suffix()); ok {
				return body
			}
		}
	}
	return StripHookStandDown(command)
}

// A handler gaining or losing its shell restriction is still the same handler.
// Normalize only the exact matcher at its rendered position.
func withoutToolMatcher(entry ConfigEntry, value string) string {
	if entry.Owner.Event != manifest.HookPreToolUse {
		return value
	}
	matcher := HookToolMatcher(entry.AdapterID, manifest.HookToolShell)
	switch entry.AdapterID {
	case "antigravity":
		// A named field wraps the group; json.Marshal sorts hooks before matcher.
		if rest, ok := strings.CutSuffix(value, `,"matcher":"`+matcher+`"}]}`); ok {
			return rest + `,"matcher":"*"}]}`
		}
	case "claude-code", "cursor", "grok", "copilot":
		if rest, ok := strings.CutPrefix(value, `{"matcher":"`+matcher+`",`); ok {
			return "{" + rest
		}
	case "codex":
		if header, rest, ok := strings.Cut(value, "\n"); ok && strings.HasPrefix(header, "[[hooks.") {
			for _, line := range []string{"matcher = \"Bash\"\n", "matcher = \"Bash\"\r\n"} {
				if rest, ok := strings.CutPrefix(rest, line); ok {
					return header + "\n" + rest
				}
			}
		}
	}
	return value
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
const singleQuotedHookWord = `'[^']*'(?:"'"'[^']*')*`

var claudeShellPath = regexp.MustCompile("^" + singleQuotedHookWord)
var claudeShellArgs = regexp.MustCompile("^(?: " + singleQuotedHookWord + ")*$")

const hookWord = "(?:[^ \\t\\r\\n'\"\\\\$`;&|<>()*?\\[\\]{}!#~][^ \\t\\r\\n'\"\\\\$`;&|<>()*?\\[\\]{}!]*|" + singleQuotedHookWord + ")"

var literalWord = regexp.MustCompile("^" + hookWord)
var literalHookArgs = regexp.MustCompile("^(?: " + hookWord + ")*$")
