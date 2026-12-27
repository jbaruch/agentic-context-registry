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

// Another selected host also runs the hook file an adapter writes. Each
// clause ends the command silently under that host, whose own native binding
// dispatches the hook instead.
//
//   - Grok sets GROK_HOOK_EVENT on every hook process it starts:
//     https://docs.grok.com/build/features/hooks.md ("Environment Variables").
//     A nested Grok inherits CLAUDECODE or CURSOR_VERSION. Clear both when
//     launching it so imported copies stand down (docs/adapters.md#grok).
//   - Cursor sets CURSOR_VERSION on every hook process, imported Claude Code
//     hooks included. Claude Code sets CLAUDECODE=1 on its own hook
//     processes, so a CURSOR_VERSION inherited from a Cursor terminal cannot
//     silence a hook Claude Code runs.
var hookStandDowns = []struct{ host, clause string }{
	{"grok", `[ -z "${GROK_HOOK_EVENT-}" ] || [ -n "${CLAUDECODE-}${CURSOR_VERSION-}" ] || exit 0; `},
	{"cursor", `[ -z "${CURSOR_VERSION-}" ] || [ -n "${CLAUDECODE-}" ] || exit 0; `},
}

// HookStandDown renders the hosts that dispatch another copy of this hook.
func HookStandDown(owner OwnerRef, hosts, freshnessHosts []string) string {
	if IsBuiltinFreshnessHook(owner.Source, owner.ArtifactID, owner.SourcePath) {
		hosts = freshnessHosts
	}
	var prefix strings.Builder
	for _, standDown := range hookStandDowns {
		if slices.Contains(hosts, standDown.host) {
			prefix.WriteString(standDown.clause)
		}
	}
	return prefix.String()
}

// HookRunsUnder reports whether a retained ACR command dispatches on host.
func HookRunsUnder(command, host string) bool {
	if command == "" {
		return false
	}
	for _, standDown := range hookStandDowns {
		if rest, found := strings.CutPrefix(command, standDown.clause); found {
			if standDown.host == host {
				return false
			}
			command = rest
		}
	}
	return true
}

// StripHookStandDown removes a HookStandDown prefix, so a handler is the same
// handler whichever companion hosts it stood down for.
func StripHookStandDown(command string) string {
	for _, standDown := range hookStandDowns {
		command = strings.TrimPrefix(command, standDown.clause)
	}
	return command
}
