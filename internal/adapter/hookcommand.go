package adapter

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// CanonicalConfigOwnerKey returns the stable ownership key for one native
// structured hook entry.
func CanonicalConfigOwnerKey(owner OwnerRef, adapterID, target, nativeEvent string) string {
	payload := "acr-config-owner-v1\x00" + owner.Source + "\x00" + owner.ArtifactID + "\x00" +
		string(owner.Kind) + "\x00" + string(owner.Event) + "\x00" + adapterID + "\x00" + target + "\x00" + nativeEvent
	digest := sha256.Sum256([]byte(payload))
	return "sha256:" + hex.EncodeToString(digest[:])
}

// HookToolMatcher returns the native matcher for a tool hook. Antigravity
// emits an explicit wildcard for unrestricted tool groups.
func HookToolMatcher(adapterID, tool string) string {
	if tool == manifest.HookToolShell {
		switch adapterID {
		case "claude-code", "codex", "grok":
			return "Bash"
		case "cursor":
			return "Shell"
		case "copilot":
			return "bash"
		case "antigravity":
			return "run_command"
		}
	}
	if adapterID == "antigravity" {
		return "*"
	}
	return ""
}

// ShellQuote quotes one argument for a POSIX shell command string.
func ShellQuote(value string) string {
	if value != "" && value[0] != '~' && value[0] != '#' && !strings.ContainsAny(value, " \t\r\n'\"\\$`;&|<>()*?[]{}!") {
		return value
	}
	return SingleQuote(value)
}

// SingleQuote renders a literal shell word, including in command position.
func SingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}

// ShellJoin appends arguments to command using POSIX shell quoting.
func ShellJoin(command string, args []string) string {
	return shellJoin(command, args, ShellQuote)
}

func shellJoin(command string, args []string, quote func(string) string) string {
	var builder strings.Builder
	builder.WriteString(command)
	for _, argument := range args {
		builder.WriteByte(' ')
		builder.WriteString(quote(argument))
	}
	return builder.String()
}

// TOMLCommandHookValue encodes the native Codex matcher group as exactly one
// TOML inline-table value.
func TOMLCommandHookValue(command string) []byte {
	return []byte("{ hooks = [{ type = \"command\", command = " + strconv.Quote(command) + " }] }")
}

// TOMLCommandHookValueWithTimeout encodes a native Codex matcher group with
// an explicit timeout in seconds as exactly one TOML inline-table value. An
// empty matcher matches every tool.
func TOMLCommandHookValueWithTimeout(matcher, command string, timeout int) []byte {
	return []byte("{ " + TOMLMatcherMember(matcher) + "hooks = [{ type = \"command\", timeout = " + strconv.Itoa(timeout) + ", command = " + strconv.Quote(command) + " }] }")
}

// TOMLMatcherMember renders a Codex group's optional matcher inline-table member.
func TOMLMatcherMember(matcher string) string {
	if matcher == "" {
		return ""
	}
	return "matcher = " + strconv.Quote(matcher) + ", "
}

// SortedEvents returns the complete neutral v1 hook vocabulary in lexical
// order. Adapters still own the mapping to native spellings.
func SortedEvents() []manifest.HookEvent {
	return []manifest.HookEvent{
		manifest.HookPostToolUse,
		manifest.HookPreToolUse,
		manifest.HookSessionEnd,
		manifest.HookSessionStart,
		manifest.HookStop,
		manifest.HookUserPromptSubmit,
	}
}

// These clauses also identify entries from before session-aware dispatch.
const grokMarkerTest = `[ -z "${GROK_HOOK_EVENT-}" ] || [ -n "${CLAUDECODE-}${CURSOR_VERSION-}" ] || `
const grokMarkerGuard = grokMarkerTest + "exit 0; "
const cursorMarkerGuard = `[ -z "${CURSOR_VERSION-}" ] || [ -n "${CLAUDECODE-}" ] || exit 0; `

// Grok treats silence from an imported failClosed Cursor hook as a denial.
const cursorStandDown = `printf '%s\n' '{}'; exit 0`

type hookGuard struct {
	binding      string
	hosts        string
	markers      string
	sessionField string
	standDown    string
}

var hookGuards = []hookGuard{
	{"claude-code", "grok|cursor", grokMarkerGuard + cursorMarkerGuard, "sessionId", "exit 0"},
	{"claude-code", "grok", grokMarkerGuard, "sessionId", "exit 0"},
	{"claude-code", "cursor", cursorMarkerGuard, "sessionId", "exit 0"},
	{"cursor", "grok", grokMarkerTest + "{ " + cursorStandDown + "; }; ", "session_id", cursorStandDown},
}

// Only conflicting host markers require inspecting stdin. The sentinel preserves
// trailing whitespace when replaying the original JSON to the native handler.
const hookFunction = "acr_dispatch_hook() {\n"

// Claude can reuse Grok's session_id. Grok also sends sessionId on Claude
// bindings, while imported Cursor hooks receive only the Cursor spelling.
func (guard hookGuard) suffix() string {
	return `
}
if { [ -n "${GROK_SESSION_ID-}" ] && [ -n "${CLAUDECODE-}${CURSOR_VERSION-}" ]; } ||
   { [ -n "${CLAUDECODE-}" ] && [ -n "${CURSOR_VERSION-}" ]; }; then
  acr_input=$(cat && printf .) || exit 1
  if ! acr_host=$(printf '%s' "${acr_input%.}" | python3 -I -c '
import json, os, sys
payload = json.load(sys.stdin.buffer)
session = os.environ.get("GROK_SESSION_ID")
cursor = os.environ.get("CURSOR_VERSION")
if session and session == payload.get("` + guard.sessionField + `"):
    print("grok")
elif cursor and (cursor == payload.get("cursor_version") or not os.environ.get("CLAUDECODE")):
    print("cursor")
'); then
    acr_host=
    printf '%s\n' 'ACR could not identify the hook host. Check Python 3 and the hook JSON. Running the native handler.' >&2
  fi
  case "$acr_host" in ` + guard.hosts + `) ` + guard.standDown + `;; esac
  printf '%s' "${acr_input%.}" | acr_dispatch_hook
else
  ` + guard.markers + `acr_dispatch_hook
fi`
}

// GuardHookCommand leaves dispatch to the selected importer with its own binding.
func GuardHookCommand(binding, command string, owner OwnerRef, hosts, freshnessHosts []string) string {
	if IsBuiltinFreshnessHook(owner.Source, owner.ArtifactID, owner.SourcePath) {
		hosts = freshnessHosts
	}
	for _, guard := range hookGuards {
		if guard.binding == binding &&
			slices.Contains(hosts, "grok") == strings.Contains(guard.hosts, "grok") &&
			slices.Contains(hosts, "cursor") == strings.Contains(guard.hosts, "cursor") {
			return hookFunction + command + guard.suffix()
		}
	}
	return command
}

func splitHookGuard(command string) (string, string) {
	body, wrapped := strings.CutPrefix(command, hookFunction)
	if !wrapped {
		return command, ""
	}
	for _, guard := range hookGuards {
		if body, ok := strings.CutSuffix(body, guard.suffix()); ok {
			return body, guard.hosts
		}
	}
	return command, ""
}

// HookRunsUnder reports whether a retained ACR command dispatches on host.
func HookRunsUnder(command, host string) bool {
	_, hosts := splitHookGuard(command)
	return command != "" && !slices.Contains(strings.Split(hosts, "|"), host)
}

// StripHookStandDown removes a current guard. Subset realization must reconcile
// older guards before relying on them for dispatch in a retained binding.
func StripHookStandDown(command string) string {
	body, _ := splitHookGuard(command)
	return body
}
