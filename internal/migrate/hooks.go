package migrate

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

const (
	reasonBadGrammar     = "hook-command-grammar"
	reasonMatcher        = "hook-matcher"
	reasonBadEvent       = "hook-event"
	reasonHookDivergence = "hook-command-divergence"
	reasonMissingHook    = "missing-hook-script"
	reasonHookScriptType = "hook-script-type"
)

var nativeHookEvents = map[string]manifest.HookEvent{
	"SessionStart":       manifest.HookSessionStart,
	"sessionStart":       manifest.HookSessionStart,
	"SessionEnd":         manifest.HookSessionEnd,
	"sessionEnd":         manifest.HookSessionEnd,
	"UserPromptSubmit":   manifest.HookUserPromptSubmit,
	"beforeSubmitPrompt": manifest.HookUserPromptSubmit,
	"PreToolUse":         manifest.HookPreToolUse,
	"preToolUse":         manifest.HookPreToolUse,
	"PostToolUse":        manifest.HookPostToolUse,
	"postToolUse":        manifest.HookPostToolUse,
	"Stop":               manifest.HookStop,
	"stop":               manifest.HookStop,
}

// NormalizedHook is one Tessl hook on the #4 artifact model.
type NormalizedHook struct {
	ID          string
	Event       manifest.HookEvent
	Digest      string
	agent       string
	Natives     []string
	Ambiguous   bool
	Unsupported bool
	Reason      string
}

// NormalizeHooks maps plugin.json hook commands onto canonical events and
// collapses per-agent spelling-only duplicates.
func NormalizeHooks(snapshot adapter.Snapshot, install PackageInstall, agents []AgentCoverage) ([]NormalizedHook, error) {
	type key struct {
		id    string
		event manifest.HookEvent
	}
	grouped := make(map[key][]NormalizedHook)
	for _, declared := range install.Hooks {
		hook, err := normalizeDeclaredHook(snapshot, install, declared)
		if err != nil {
			return nil, err
		}
		k := key{id: hook.ID, event: hook.Event}
		grouped[k] = append(grouped[k], hook)
	}
	keys := make([]key, 0, len(grouped))
	for k := range grouped {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(left, right int) bool {
		if keys[left].event != keys[right].event {
			return keys[left].event < keys[right].event
		}
		return keys[left].id < keys[right].id
	})
	result := make([]NormalizedHook, 0, len(keys))
	for _, k := range keys {
		result = append(result, collapseHooks(grouped[k], agents))
	}
	return result, nil
}

func normalizeDeclaredHook(snapshot adapter.Snapshot, install PackageInstall, declared DeclaredHook) (NormalizedHook, error) {
	hook := NormalizedHook{ID: declared.ID, agent: declared.Agent}
	event, ok := nativeHookEvents[declared.NativeEvent]
	if !ok {
		hook.Unsupported = true
		hook.Reason = reasonBadEvent
		hook.ID = declared.ID
		return hook, nil
	}
	hook.Event = event
	parsed, err := tesslplugin.ParseHookCommand(declared.Command, declared.Args)
	if err != nil {
		hook.Unsupported = true
		hook.Reason = reasonBadGrammar
		return hook, nil
	}
	var tool string
	if declared.Matcher == "Bash" && event == manifest.HookPreToolUse {
		tool = manifest.HookToolShell
	} else if declared.Matcher != "" {
		hook.Unsupported = true
		hook.Reason = reasonMatcher
		return hook, nil
	}
	if hook.ID == "" || hook.ID == "hook" {
		hook.ID = sanitizeID(strings.TrimSuffix(path.Base(parsed.Path), path.Ext(parsed.Path)))
	}
	script, present, err := readOptional(snapshot, posixJoin(install.Root, parsed.Path))
	if err != nil {
		var nonRegular *adapter.NonRegularFileError
		if errors.As(err, &nonRegular) {
			hook.Unsupported = true
			hook.Reason = reasonHookScriptType
			return hook, nil
		}
		return NormalizedHook{}, err
	}
	if !present {
		hook.Ambiguous = true
		hook.Reason = reasonMissingHook
		return hook, nil
	}
	hook.ID = hookInvocation(event, tool, parsed.Path, parsed.Args)
	hook.Digest = hookDigest(script, parsed.Args)
	return hook, nil
}

var validPluginRelPath = tesslplugin.ValidPluginRelPath

func collapseHooks(hooks []NormalizedHook, agents []AgentCoverage) NormalizedHook {
	canonical := hooks[0]
	// Unsupported declarations take precedence over missing scripts.
	for _, hook := range hooks {
		if hook.Unsupported {
			return hook
		}
	}
	if canonical.Digest != "" {
		for _, agent := range agents {
			if agent.Covered && !slices.ContainsFunc(hooks, func(h NormalizedHook) bool {
				return h.agent == "" || h.agent == agent.ID
			}) {
				canonical.Ambiguous = true
				canonical.Reason = reasonHookDivergence
				break
			}
		}
	}
	return canonical
}

func hookDigest(script []byte, argv []string) string {
	var buffer bytes.Buffer
	buffer.Write(script)
	buffer.WriteByte(0)
	buffer.WriteString(strings.Join(argv, "\x00"))
	return contentDigest(buffer.Bytes())
}

func hookInvocation(event manifest.HookEvent, tool, path string, args []string) string {
	invocation := fmt.Sprintf("%s %q %q", event, path, args)
	if tool != "" {
		invocation += " tool=" + tool
	}
	return invocation
}
