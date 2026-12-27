package migrateapp

import (
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
	"github.com/pelletier/go-toml/v2"
)

func dispatcherCommand(root, event, agent string) string {
	return fmt.Sprintf("tessl hook run --plugin-path=%q --event=%q --agent=%s --schema-version=1", root, event, agent)
}

func isDispatcher(command string) bool {
	rest, ok := strings.CutPrefix(strings.TrimSpace(command), "tessl hook run")
	return ok && (rest == "" || strings.HasPrefix(rest, " ") || strings.HasPrefix(rest, "\t"))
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
	add := func(event, command string, args []string) error {
		raw, err := preserve.RenderHookGroup(host.agent, event, command, args, content)
		if err != nil {
			return err
		}
		expected[group{event, string(raw)}] = true
		return nil
	}
	for _, install := range installs {
		if install.Root != ".tessl/plugins/"+install.TesslIdentity {
			continue
		}
		for _, event := range events {
			if err := add(event, dispatcherCommand(install.Root, event, host.agent), nil); err != nil {
				return nil, err
			}
		}
		for _, hook := range install.Hooks {
			if (hook.Agent != "" && hook.Agent != host.agent) || !slices.Contains(events, hook.NativeEvent) || hook.Matcher != "" {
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
			if err := add(hook.NativeEvent, command, args); err != nil {
				return nil, err
			}
		}
	}
	return preserve.FindForeignHookGroups(host.format, host.path, content, func(event string, raw []byte) bool {
		return expected[group{event, string(raw)}]
	})
}

func walkHookCommands(value any, visit func(command string, args any) bool) bool {
	switch node := value.(type) {
	case map[string]any:
		for _, key := range []string{"command", "command_windows", "bash", "powershell"} {
			if command, ok := node[key].(string); ok && visit(command, node["args"]) {
				return true
			}
		}
		for _, child := range node {
			if walkHookCommands(child, visit) {
				return true
			}
		}
	case []any:
		for _, item := range node {
			if walkHookCommands(item, visit) {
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
	if err := decode(content, &document); err != nil {
		return nil, &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path, Message: "cannot verify retained hooks, repair the config before retrying"}
	}
	if host.readOnlyHooks && strings.HasSuffix(host.path, "/hooks.json") {
		// Antigravity keys the top level by hook name.
		return document, nil
	}
	events, _ := document["hooks"].(map[string]any)
	return events, nil
}

// Check post-splice hooks even in hosts without edits. Decoded commands
// can veto deletion but cannot establish ownership.
func (host finalizationConfig) checkRetainedHooks(content []byte, projectDirectory string, deleted map[string]bool) error {
	events, err := host.hookEvents(content)
	if err != nil {
		return err
	}
	for _, event := range slices.Sorted(maps.Keys(events)) {
		if walkHookCommands(events[event], func(command string, args any) bool {
			if host.agent != "" && isDispatcher(command) {
				return true
			}
			if referencesDeletion(command, projectDirectory, deleted) {
				return true
			}
			items, _ := args.([]any)
			for _, item := range items {
				if arg, ok := item.(string); ok && referencesDeletion(arg, projectDirectory, deleted) {
					return true
				}
			}
			return false
		}) {
			return &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path,
				Message: fmt.Sprintf("mixed hook group at %s, separate the foreign command from other handlers, fields and comments and redirect any retained script references before retrying", migrate.DiagnosticToken("hooks."+event))}
		}
	}
	return nil
}

// A backslash can escape the next character in a shell command or separate
// Windows path components. Either interpretation can veto deletion.
func referencesDeletion(value, projectDirectory string, deleted map[string]bool) bool {
	value = strings.NewReplacer("'", "", "\"", "").Replace(value)
	if strings.Contains(value, "\\") {
		unescaped := strings.NewReplacer("\\\n", "", "\\", "").Replace(value)
		if mentionsDeletedPath(unescaped, projectDirectory, deleted) {
			return true
		}
		value = strings.ReplaceAll(value, "\\", "/")
	}
	return mentionsDeletedPath(value, projectDirectory, deleted)
}

// Match whole operands so run.sh.bak stays independent of run.sh.
func mentionsDeletedPath(value, projectDirectory string, deleted map[string]bool) bool {
	if filepath.IsAbs(projectDirectory) {
		value = strings.ReplaceAll(value, filepath.ToSlash(projectDirectory)+"/", "")
	}
	// A quoted filename can itself contain word separators.
	const delimiters = " \t\n\r;&|()<>=`"
	for name := range deleted {
		if strings.ContainsAny(name, delimiters) && strings.Contains(value, name) {
			return true
		}
	}
	for _, word := range strings.FieldsFunc(value, func(r rune) bool {
		return strings.ContainsRune(delimiters, r)
	}) {
		if strings.HasPrefix(word, "$") {
			_, word, _ = strings.Cut(word, "/")
		}
		// Antigravity starts one directory below the project root.
		if deleted[strings.TrimPrefix(path.Clean(word), "../")] {
			return true
		}
	}
	return false
}
