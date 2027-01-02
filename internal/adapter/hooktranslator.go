package adapter

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// HookTimeoutSeconds makes the native deadline explicit, including Cursor's
// unspecified platform default. Codex documents 600 seconds, or 1 for SessionEnd
// with a maximum of 3; use 3 to leave time for the SessionEnd watchdog:
// https://learn.chatgpt.com/docs/hooks#configuration
func HookTimeoutSeconds(agent string, event manifest.HookEvent) int {
	if agent == "antigravity" || agent == "copilot" || agent == "opencode" {
		return 30
	}
	if agent == "grok" {
		// Grok's own Stop default: https://docs.grok.com/build/features/hooks.md
		// ("Stop Decision Control").
		if event == manifest.HookStop {
			return 600
		}
		return 5
	}
	if agent == "codex" && event == manifest.HookSessionEnd {
		return 3
	}
	return 600
}

//go:embed acr-hook.py
var hookTranslator string

// HookTranslator returns the co-shipped canonical-to-native command hook translator.
func HookTranslator() []byte { return translatorBytes("") }

// WindowsHookTranslator renders the same canonical translator with a Windows supervisor.
func WindowsHookTranslator() []byte { return translatorBytes("windows") }

// AntigravityHookTranslator adds native schema translation to the shared supervisor.
func AntigravityHookTranslator() []byte { return translatorBytes("antigravity") }

// GrokHookTranslator adds native Grok translation to the shared supervisor.
func GrokHookTranslator() []byte { return translatorBytes("grok") }

// CopilotHookTranslator adds Copilot's native input and output mapping.
func CopilotHookTranslator() []byte { return translatorBytes("copilot") }

// Keep previously realized runtime bytes (and ownership hashes) stable.
func translatorBytes(agent string) []byte {
	return renderTranslator(hookTranslator, agent)
}

func renderTranslator(source, agent string) []byte {
	if agent == "windows" {
		// Recognize LF section markers even when Git checks out the source as CRLF.
		source = strings.ReplaceAll(source, "\r\n", "\n")
	}
	var rendered strings.Builder
	var section string
	var unixOnly bool
	for line := range strings.SplitAfterSeq(source, "\n") {
		switch line {
		case "# acr:antigravity\n":
			section = "antigravity"
		case "# acr:copilot\n":
			section = "copilot"
		case "# acr:grok\n":
			section = "grok"
		case "# acr:strict-json\n":
			section = "strict-json"
		case "# acr:base\n":
			section = "base"
		case "# acr:windows\n":
			section = "windows"
		case "# acr:unix\n":
			unixOnly = true
		case "# acr:unix-end\n":
			unixOnly = false
		case "# acr:end\n":
			section = ""
		default:
			if unixOnly && agent == "windows" {
				continue
			}
			if unix, ok := strings.CutPrefix(line, "# acr:unix-line "); ok {
				if agent != "windows" {
					rendered.WriteString(unix)
				}
			} else if legacy, ok := strings.CutPrefix(line, "# acr:legacy "); ok {
				if agent != "antigravity" {
					rendered.WriteString(legacy)
				}
			} else if copilot, ok := strings.CutPrefix(line, "# acr:copilot "); ok {
				if agent == "copilot" {
					rendered.WriteString(copilot)
				}
			} else if grok, ok := strings.CutPrefix(line, "# acr:grok "); ok {
				if agent == "grok" {
					rendered.WriteString(grok)
				}
			} else if section == "" || section == agent ||
				section == "strict-json" && (agent == "antigravity" || agent == "grok") ||
				section == "base" && (agent == "" || agent == "windows") {
				rendered.WriteString(line)
			}
		}
	}
	return []byte(rendered.String())
}

const HookTranslatorBasename = "acr-hook.py"

// HookTranslatorOwner identifies the adapter-owned runtime independently of packages.
var HookTranslatorOwner = OwnerRef{
	Source: "github:jbaruch/agentic-context-registry", ArtifactID: "hook-translator",
	SourcePath: "internal/adapter/acr-hook.py", Kind: ArtifactHook,
}

const WindowsHookTranslatorBasename = "acr-hook-windows.py"

var WindowsHookTranslatorOwner = OwnerRef{
	Source: HookTranslatorOwner.Source, ArtifactID: "hook-translator-windows",
	SourcePath: HookTranslatorOwner.SourcePath, Kind: ArtifactHook,
}

// HookFailureCommand protects native gates even when Python cannot start.
func HookFailureCommand(agent string, event manifest.HookEvent, message string) string {
	command := "printf '%s\\n' " + ShellQuote(message) + " >&2\n"
	reply := map[string]any{}
	if agent == "grok" && event == manifest.HookUserPromptSubmit {
		reply["decision"] = "block"
		reply["reason"] = message
	} else if agent == "copilot" {
		if event == manifest.HookPreToolUse {
			reply["permissionDecision"] = "deny"
			reply["permissionDecisionReason"] = message
		}
	} else if agent == "antigravity" || agent == "grok" {
		if event == manifest.HookPreToolUse {
			reply["decision"] = "deny"
			reply["reason"] = message
		}
	} else if event == manifest.HookPreToolUse || event == manifest.HookUserPromptSubmit {
		if agent == "codex" {
			return command + "exit 2"
		}
		reply["user_message"] = message
		if event == manifest.HookPreToolUse {
			reply["permission"] = "deny"
			reply["agent_message"] = message
		} else {
			reply["continue"] = false
		}
	} else if agent == "codex" && event != manifest.HookSessionEnd {
		reply["systemMessage"] = message
	} else if agent == "codex" {
		return command + "exit 0"
	}
	// Strings and booleans are always JSON encodable. Quote the serialized object
	// separately so diagnostics remain literal through both JSON and the shell.
	encoded, _ := json.Marshal(reply)
	return command + "printf '%s\\n' " + ShellQuote(string(encoded)) + "\nexit 0"
}

// TranslatedHookCommand handles missing interpreters and translator startup failures.
func TranslatedHookCommand(runtime, agent string, event manifest.HookEvent, hookPath string, args []string) string {
	missing := HookFailureCommand(agent, event, fmt.Sprintf("ACR hook %s (%s): could not run because Python >= 3.9 is unavailable; Install Python >= 3.9 on the agent PATH and retry.", hookPath, event))
	failed := HookFailureCommand(agent, event, fmt.Sprintf("ACR hook %s (%s): runtime failure: translator failed; Check Python >= 3.9 on the agent PATH and run acr realize before retrying.", hookPath, event))
	accepted := "0"
	if agent == "codex" {
		accepted = "0|2" // Preserve Codex's exit-2 status and ignored stdout.
	}

	invocation := ShellJoin("acr_hook_timeout=\"$acr_hook_timeout\" acr_hook_command_pid=\"$$\" python3 -I "+runtime, []string{agent, string(event), hookPath})
	quote := ShellQuote
	if agent == "antigravity" || agent == "grok" || agent == "copilot" {
		// A leading # or ~ in a package argument is shell syntax too.
		// Preserve the existing adapters' command bytes and ownership hashes.
		quote = SingleQuote
	}

	child := shellJoin(invocation, args, quote) + "\nacr_hook_status=$?\n"
	outputStart := "acr_hook_output=$(\n"
	outputEnd := ")\nacr_hook_status=$?\n"
	cancelled := "129|130|141|143) exit \"$acr_hook_status\" ;;\n"
	if agent == "grok" || agent == "copilot" {
		// The Bash wrapper has errexit enabled. Explicitly capture both
		// statuses so failures still publish a native denial.
		child = "if " + shellJoin(invocation, args, quote) + "; then acr_hook_status=0; else acr_hook_status=$?; fi\n"
		outputStart = "if " + outputStart
		outputEnd = "); then acr_hook_status=0; else acr_hook_status=$?; fi\n"
		cancelled = ""
	}
	return fmt.Sprintf("acr_hook_timeout=%d\n", HookTimeoutSeconds(agent, event)) +
		"command -v python3 >/dev/null || {\n" + missing + "\n}\n" +
		"[ -f " + runtime + " ] && [ -r " + runtime + " ] || {\n" + failed + "\n}\n" +
		// Buffer stdout so a failing interpreter cannot leak a partial native reply.
		// Caught traps protect both shells from translator group cleanup. Exec
		// resets caught dispositions, so package hooks still receive SIGTERM.
		// POSIX $$ identifies the outer wrapper even inside command substitution.
		"trap ':' TERM\n" + outputStart + "trap ':' TERM\n" + child +
		// A sentinel preserves trailing newlines through command substitution.
		"printf '.'\nexit \"$acr_hook_status\"\n" + outputEnd +
		"case $acr_hook_status in\n" + accepted + ") trap '' PIPE; printf '%s' \"${acr_hook_output%.}\" 2>/dev/null || exit 141; exit \"$acr_hook_status\" ;;\n" + cancelled + "*)\n" + failed + "\n;;\nesac"
}
