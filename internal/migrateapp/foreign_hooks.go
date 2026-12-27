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

// Keep paths intact across shell quotes and escapes. Arguments can also be
// literal paths, including spaces, without any shell quoting.
func referencesDeletion(value, projectDirectory string, deleted map[string]bool) bool {
	matches := func(word string) bool {
		if strings.HasPrefix(word, "$") {
			_, word, _ = strings.Cut(word, "/")
		}
		word = path.Clean(word)
		if filepath.IsAbs(projectDirectory) {
			word = strings.TrimPrefix(word, filepath.ToSlash(projectDirectory)+"/")
		}
		// Antigravity starts one directory below the project root.
		return deleted[strings.TrimPrefix(word, "../")]
	}
	// A backslash can also be a Windows path separator.
	return hookReferencesPath(value, matches) ||
		strings.Contains(value, "\\") && hookReferencesPath(strings.ReplaceAll(value, "\\", "/"), matches)
}

func hookReferencesPath(command string, matches func(string) bool) bool {
	if matches(command) {
		return true
	}
	shellCommand := false
	for _, word := range hookOperands(command) {
		if matches(word) {
			return true
		}
		// A shell can bundle -c with other options (-lc) or put more
		// options before the operand that supplies its command.
		if options, ok := strings.CutPrefix(word, "-"); ok {
			if !strings.HasPrefix(options, "-") && strings.Contains(options, "c") {
				shellCommand = true
			}
			continue
		}
		if shellCommand && hookReferencesPath(word, matches) {
			return true
		}
		shellCommand = false
	}
	return false
}

func hookOperands(command string) []string {
	var words []string
	var word strings.Builder
	var quote byte
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case c == '\\' && quote != '\'' && i+1 < len(command):
			i++
			if command[i] != '\n' {
				word.WriteByte(command[i])
			}
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				word.WriteByte(c)
			}
		case c == '\'' || c == '"':
			quote = c
		case strings.IndexByte(" \t\n\r;&|()<>=`", c) >= 0:
			if word.Len() != 0 {
				words = append(words, word.String())
				word.Reset()
			}
		default:
			word.WriteByte(c)
		}
	}
	if word.Len() != 0 {
		words = append(words, word.String())
	}
	return words
}
