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
//   - Cursor sets CURSOR_VERSION on every hook process, imported Claude Code
//     hooks included. Claude Code sets CLAUDECODE=1 on its own hook
//     processes, so a CURSOR_VERSION inherited from a Cursor terminal cannot
//     silence a hook Claude Code runs.
var hookStandDowns = []struct{ host, clause string }{
	{"grok", `[ -z "${GROK_HOOK_EVENT-}" ] || exit 0; `},
	{"cursor", `[ -z "${CURSOR_VERSION-}" ] || [ -n "${CLAUDECODE-}" ] || exit 0; `},
}

// HookHost is another host that runs an adapter's hook file and dispatches
// the hooks it binds itself. Hooks nil means it binds every hook, as a
// selected host does; a host an --agent subset keeps binds only its listed
// hooks.
type HookHost struct {
	Agent string
	Hooks []HookKey
}

// HookKey names one package hook.
type HookKey struct{ Source, ArtifactID string }

func (host HookHost) binds(owner OwnerRef) bool {
	return host.Hooks == nil || slices.Contains(host.Hooks, HookKey{Source: owner.Source, ArtifactID: owner.ArtifactID})
}

// HookStandDown returns the POSIX shell prefix that makes the command for
// owner exit 0 without output when one of hosts that binds owner runs it. It
// is empty when none does. The built-in freshness advisory keeps running
// under Grok, which writes no native copy of it.
func HookStandDown(owner OwnerRef, hosts []HookHost) string {
	var prefix strings.Builder
	for _, standDown := range hookStandDowns {
		if standDown.host == "grok" && IsBuiltinFreshnessHook(owner.Source, owner.ArtifactID, owner.SourcePath) {
			continue
		}
		if slices.ContainsFunc(hosts, func(host HookHost) bool { return host.Agent == standDown.host && host.binds(owner) }) {
			prefix.WriteString(standDown.clause)
		}
	}
	return prefix.String()
}

// StripHookStandDown removes a HookStandDown prefix, so a handler is the same
// handler whichever companion hosts it stood down for.
func StripHookStandDown(command string) string {
	for _, standDown := range hookStandDowns {
		command = strings.TrimPrefix(command, standDown.clause)
	}
	return command
}
