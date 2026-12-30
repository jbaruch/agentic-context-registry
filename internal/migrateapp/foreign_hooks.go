package migrateapp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/nativepath"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
	"github.com/pelletier/go-toml/v2"
)

func dispatcherCommand(root, event, agent string) string {
	return fmt.Sprintf("tessl hook run --plugin-path=%q --event=%q --agent=%s --schema-version=1", root, event, agent)
}

// Build removal evidence from the installation and the host. No part of the
// observed command supplies a path, flag or argument to the writer.
func (host finalizationConfig) tesslHooks(content []byte, installs []migrate.PackageInstall) ([]preserve.ForeignSelector, error) {
	events := []string{"SessionStart", "SessionEnd", "UserPromptSubmit", "PreToolUse", "PostToolUse", "Stop"}
	switch host.agent {
	case "cursor":
		events = []string{"sessionStart", "sessionEnd", "beforeSubmitPrompt", "preToolUse", "postToolUse", "stop"}
	case "github":
		events = []string{"sessionStart", "sessionEnd", "userPromptSubmitted", "preToolUse", "postToolUse", "agentStop"}
	}
	type group struct{ event, raw string }
	expected := make(map[group]bool)
	var eol string
	add := func(event, matcher, command string, args []string) error {
		raw, err := preserve.RenderHookGroup(host.agent, event, matcher, command, args, content)
		if err != nil {
			return err
		}
		if host.format == adapter.ConfigTOML {
			eol = "\n"
			if bytes.HasSuffix(raw, []byte("\r\n")) {
				eol = "\r\n"
			}
		}
		expected[group{event, string(raw)}] = true
		return nil
	}
	for _, install := range installs {
		if install.Root != ".tessl/plugins/"+install.TesslIdentity {
			continue
		}
		for _, event := range events {
			if err := add(event, "", dispatcherCommand(install.Root, event, host.agent), nil); err != nil {
				return nil, err
			}
		}
		for _, hook := range install.Hooks {
			if (hook.Agent != "" && hook.Agent != host.agent) || !slices.Contains(events, hook.NativeEvent) {
				continue
			}
			if hook.Matcher != "" && (hook.NativeEvent != "PreToolUse" || hook.Matcher != "Bash" ||
				(host.agent != "claude-code" && host.agent != "codex")) {
				continue
			}
			parsed, err := tesslplugin.ParseHookCommand(hook.Command, hook.Args)
			if err != nil {
				continue
			}
			root := install.Root
			if host.agent == "claude-code" {
				root = "${CLAUDE_PROJECT_DIR}/" + root
			}
			command := strings.Replace(hook.Command, "${TESSL_PLUGIN_DIR}", root, 1)
			var args []string
			if len(hook.Args) != 0 {
				if host.agent != "claude-code" {
					continue
				}
				args = append([]string{root + "/" + parsed.Path}, parsed.Args...)
			}
			if err := add(hook.NativeEvent, hook.Matcher, command, args); err != nil {
				return nil, err
			}
		}
	}
	var duplicate string
	selectors, err := preserve.FindForeignHookGroups(host.format, host.path, content, func(event string, raw []byte) bool {
		if host.format == adapter.ConfigJSON {
			var compact bytes.Buffer
			if err := json.Compact(&compact, raw); err != nil {
				return false
			}
			raw = compact.Bytes()
		} else if !bytes.HasSuffix(raw, []byte("\n")) {
			// Compare against the renderer's EOL without changing the splice.
			raw = append(bytes.Clone(raw), eol...)
		}
		key := group{event, string(raw)}
		unused, matched := expected[key]
		if matched && !unused {
			duplicate = event
		}
		if matched {
			expected[key] = false
		}
		return matched
	})
	if err != nil {
		return nil, err
	}
	if duplicate != "" {
		return nil, &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path,
			Message: "Found duplicate entries at hooks." + duplicate + ". Review them and keep only the intended entry."}
	}
	return selectors, nil
}

func (host finalizationConfig) walkHookCommands(value any, visit func(field, command string, hook map[string]any) bool) bool {
	switch node := value.(type) {
	case map[string]any:
		hasCommand := false
		for key, child := range node {
			switch strings.ToLower(key) {
			case "command", "command_windows", "bash", "powershell", "exec", "windows", "osx", "linux":
				hasCommand = true
				command, _ := child.(string)
				if visit(key, command, node) {
					return true
				}
			}
			if host.walkHookCommands(child, visit) {
				return true
			}
		}
		// A sibling command does not make an unknown handler safe.
		if _, handler := node["type"]; handler && !hasCommand {
			return visit("", "", node)
		}
	case []any:
		for _, item := range node {
			if host.walkHookCommands(item, visit) {
				return true
			}
		}
	}
	return false
}

func (host finalizationConfig) hookEvents(content []byte) (map[string]any, error) {
	var document map[string]any
	decode := json.Unmarshal
	if host.format == adapter.ConfigTOML {
		decode = toml.Unmarshal
	}
	var err error
	if strings.HasSuffix(host.path, ".md") {
		content = bytes.TrimSpace(bytes.TrimPrefix(content, []byte("\xef\xbb\xbf")))
		if !bytes.HasPrefix(content, []byte("---")) {
			return nil, nil
		}
		document, _, err = adapter.ParseFrontmatter(content, "hook")
	} else {
		err = decode(content, &document)
	}
	if err != nil {
		return nil, &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path, Message: "cannot verify retained hooks, repair the config before retrying"}
	}
	if host.antigravity {
		// Antigravity keys the top level by hook name.
		return document, nil
	}
	events, ok := document["hooks"].(map[string]any)
	if !ok && document["hooks"] != nil {
		return nil, &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path, Message: "cannot verify hook events, repair the hooks mapping before retrying"}
	}
	return events, nil
}

// Search the decoded text, including argv, regardless of shell prefixes. Only
// the exact rendered groups selected above can authorize dispatcher removal.
var dispatcherText = regexp.MustCompile(`(?i)tessl\s+hook\s+run\b`)

type hookDecision int

const (
	safeHook hookDecision = iota
	keepInputs
	stopFinalization
)

// Accept only literal commands. A file one hop away must finish the check
// itself. Another invocation would require inspecting a second project file.
var literalHook = regexp.MustCompile(`^[a-zA-Z0-9_./+][a-zA-Z0-9_./+-]*([ \t]+[a-zA-Z0-9_./+][a-zA-Z0-9_./+-]*)*$`)
var hookReference = regexp.MustCompile(`(?i)tessl|\b(?:rules?|skills?)\b`)

func inspectHookInputs(snapshot adapter.Snapshot, command string, projectFile bool) hookDecision {
	if dispatcherText.MatchString(command) {
		return stopFinalization
	}
	if projectFile {
		command = strings.TrimSuffix(strings.TrimSuffix(command, "\n"), "\r")
		command = strings.TrimPrefix(command, "#!/bin/sh\n")
		command = strings.TrimPrefix(command, "#!/bin/bash\n")
	}
	command = strings.Trim(command, " \t")
	if !literalHook.MatchString(command) || hookReference.MatchString(command) {
		return keepInputs
	}
	words := strings.Fields(command)
	switch words[0] {
	case "echo", "printf", "true", "false", "exit", "pwd":
		return safeHook
	}
	if projectFile {
		return keepInputs
	}
	switch words[0] {
	case "sh", "bash", "dash", "zsh", "cat", "python", "python3", "node":
		words = words[1:]
	default:
		if !strings.ContainsAny(words[0], "./") {
			return keepInputs
		}
	}
	if len(words) == 0 {
		return keepInputs
	}
	decision := safeHook
	for _, word := range words {
		name := strings.TrimPrefix(word, "./")
		if !fs.ValidPath(name) || nativepath.Validate(name, "hook input") != nil {
			decision = keepInputs
			continue
		}
		file, err := snapshot.ReadFile(name)
		if err != nil {
			decision = keepInputs
			continue
		}
		decision = max(decision, inspectHookInputs(snapshot, string(file.Content), true))
	}
	return decision
}

// Only a ledger match permits ignoring adapter boilerplate. Take the literal
// invocation from the two ACR renderers. Unknown renderings keep everything.
func managedHookCommand(command string) string {
	command = adapter.StripHookStandDown(command)
	if direct, ok := strings.CutPrefix(command, adapter.ClaudeHookProjectPrefix); ok {
		command = direct
	} else {
		_, child, ok := strings.Cut(command, ` acr_hook_command_pid="$$" python3 -I `)
		if !ok {
			return ""
		}
		// Translator path, adapter and event precede the package script.
		for range 3 {
			_, child, _ = strings.Cut(child, " ")
		}
		command, _, ok = strings.Cut(child, "\nacr_hook_status=$?")
		if !ok || strings.Contains(command, "\n") || strings.Contains(command, "; then acr_hook_status=") {
			command, _, ok = strings.Cut(child, "; then acr_hook_status=0; else acr_hook_status=$?; fi\n")
			if !ok {
				return ""
			}
		}
	}
	words := strings.Split(command, " ")
	for i, word := range words {
		if len(word) > 2 && word[0] == '\'' && word[len(word)-1] == '\'' {
			words[i] = word[1 : len(word)-1]
		}
	}
	return strings.Join(words, " ")
}

func inspectHandler(snapshot adapter.Snapshot, command string, hook map[string]any, generated, unusualDirectory bool) hookDecision {
	raw, present := hook["args"]
	args, ok := raw.([]any)
	unknown := present && !ok
	for _, arg := range args {
		value, ok := arg.(string)
		unknown = unknown || !ok || value == "" || strings.ContainsAny(value, " \t\r\n")
		command += " " + value
	}
	if dispatcherText.MatchString(command) {
		return stopFinalization
	}
	if cwd, set := hook["cwd"]; set && cwd != "." && cwd != "" {
		unknown = true
	}
	if unknown || unusualDirectory && !generated {
		// A same-named file at the project root is not evidence about this hook.
		return keepInputs
	}
	if generated {
		command = managedHookCommand(command)
		name, _, _ := strings.Cut(command, " ")
		builtin, err := adapter.NativeArtifactName(freshness.Source, freshness.ArtifactID)
		if err == nil && strings.HasSuffix(name, "/hooks/"+builtin+"/"+path.Base(freshness.SourcePath)) {
			return safeHook
		}
	}
	return inspectHookInputs(snapshot, command, false)
}

// Keep checking every group even after finding a dependency. A remaining
// dispatcher in another group or host must still veto the entire transaction.
func (host finalizationConfig) checkRetainedHooks(snapshot adapter.Snapshot, content []byte, hashes []string) (string, error) {
	events, err := host.hookEvents(content)
	if err != nil {
		return "", err
	}
	managed, err := preserve.ManagedHookGroups(host.format, host.path, content, hashes)
	if err != nil {
		return "", err
	}
	var reason string
	for _, event := range slices.Sorted(maps.Keys(events)) {
		location := "hooks." + event
		if host.antigravity {
			location = event
		}
		groups, ok := events[event].([]any)
		if !ok {
			groups = []any{events[event]}
		}
		for i, group := range groups {
			generated := len(managed[event]) == len(groups) && managed[event][i]
			decision := safeHook
			seen := false
			host.walkHookCommands(group, func(field, command string, hook map[string]any) bool {
				// The ACR Windows launcher mirrors the same package invocation.
				if generated && field == "command_windows" && !dispatcherText.MatchString(command) {
					return false
				}
				seen = true
				decision = max(decision, inspectHandler(snapshot, command, hook, generated, host.antigravity))
				return decision == stopFinalization
			})
			if decision == stopFinalization {
				return "", &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path,
					Message: fmt.Sprintf("unmatched Tessl dispatcher at %s. Review and remove that dispatcher before retrying", migrate.DiagnosticToken(location))}
			}
			if reason == "" && (!seen || decision == keepInputs) {
				reason = fmt.Sprintf("possible input to hook at %s %s", migrate.DiagnosticToken(host.path), migrate.DiagnosticToken(location))
			}
		}
	}
	return reason, nil
}

func (args migrationArgs) keepHookInputs(plan *migrate.FinalizePlan, reason string) {
	first := len(plan.Retained)
	plan.Edits = slices.DeleteFunc(plan.Edits, func(edit migrate.FinalizeEdit) bool {
		if edit.Operation != "delete" {
			return false
		}
		if edit.LinkTarget != "" {
			plan.Unowned = append(plan.Unowned, migrate.UnownedNative{
				Path: edit.Path, Kind: edit.Kind, ID: edit.ID, Target: edit.LinkTarget, Reason: reason,
			})
		}
		plan.Retained = append(plan.Retained, migrate.RetentionRecord{
			Path: edit.Path, Kind: edit.Kind, ID: edit.ID, Hash: edit.Hash, Reason: reason,
		})
		return true
	})
	if len(plan.Retained) > first {
		plan.Retained[first].Reason = "kept all skill links, rules, index and Tessl installation (" + reason + "). Review the hook and its inputs, then run " + args.command(reviewFinalization)
	}
}
