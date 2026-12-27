package migrateapp

import (
	"encoding/json"
	"fmt"
	"maps"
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

// This check can only veto a plan. Removal still requires the exact group bytes.
func isDispatcher(command string, args any) bool {
	words := strings.Fields(command)
	if len(words) == 1 && words[0] == "tessl" {
		argv, _ := args.([]any)
		return len(argv) >= 2 && argv[0] == "hook" && argv[1] == "run"
	}
	return len(words) >= 3 && words[0] == "tessl" && words[1] == "hook" && words[2] == "run"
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

func (host finalizationConfig) walkHookCommands(value any, visit func(field, command string, hook map[string]any) bool) bool {
	switch node := value.(type) {
	case map[string]any:
		for key, child := range node {
			if key == "command" || key == "command_windows" || key == "bash" || key == "powershell" || host.antigravity && strings.EqualFold(key, "command") {
				if command, ok := child.(string); ok && visit(key, command, node) {
					return true
				}
			}
			if host.walkHookCommands(child, visit) {
				return true
			}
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
	if err := decode(content, &document); err != nil {
		return nil, &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path, Message: "cannot verify retained hooks, repair the config before retrying"}
	}
	if host.antigravity {
		// Antigravity keys the top level by hook name.
		return document, nil
	}
	events, _ := document["hooks"].(map[string]any)
	return events, nil
}

// Keep literal spans between PowerShell comments and list separators.
// Refuse unfinished strings, comments and escapes.
func powerShellList(command string) []string {
	var parts []string
	var quote byte
	span, start := 0, 0
	finish := func(end int) {
		parts = append(parts, command[start:end])
		// A scheduled path can itself contain commas.
		if span != start {
			parts = append(parts, command[span:end])
		}
	}
	tokenStart := true
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case c == '`' && quote != '\'':
			i++
			if i == len(command) {
				return nil
			}
		case quote != 0 && c == quote:
			if i+1 < len(command) && command[i+1] == quote {
				i++
			} else {
				quote = 0
			}
		case quote == 0 && (c == '\'' || c == '"'):
			quote = c
		case quote == 0 && tokenStart && c == '#':
			finish(i)
			n := strings.IndexAny(command[i:], "\r\n")
			if n < 0 {
				return parts
			}
			i += n
			span, start = i+1, i+1
			continue
		case quote == 0 && tokenStart && strings.HasPrefix(command[i:], "<#"):
			finish(i)
			n := strings.Index(command[i+2:], "#>")
			if n < 0 {
				return nil
			}
			i += n + 3
			span, start = i+1, i+1
			continue
		case quote == 0 && c == ',':
			parts = append(parts, command[start:i])
			start = i + 1
		}
		// A comment can immediately follow a closed string or index expression.
		tokenStart = quote == 0 && strings.IndexByte(" \t\r\n,;|&(){}]'\"", c) >= 0
	}
	if quote != 0 {
		return nil
	}
	finish(len(command))
	return parts
}

// A literal path can veto a planned deletion. Absence of a literal never
// proves ownership.
func (host finalizationConfig) plannedHookInput(values []string, hook map[string]any, edits []migrate.FinalizeEdit, roots []string) string {
	var cwd string
	if strings.HasPrefix(host.path, ".github/hooks/") {
		cwd, _ = hook["cwd"].(string)
		cwd = strings.TrimSuffix(strings.TrimPrefix(strings.ReplaceAll(cwd, "\\", "/"), "./"), "/")
	}
	args, _ := hook["args"].([]any)
	for _, arg := range args {
		if value, ok := arg.(string); ok {
			values = append(values, value)
		}
	}
	for _, edit := range edits {
		if edit.Operation != "delete" {
			continue
		}
		relative, inside := strings.CutPrefix(edit.Path, cwd+"/")
		for _, value := range values {
			if mentionsHookPath(value, edit.Path, roots) || inside && mentionsHookPath(value, relative, roots) {
				return edit.Path
			}
		}
	}
	return ""
}

// Match spellings of a known filename without interpreting the command.
// The same suffix in a different directory is a different input.
func mentionsHookPath(value, filename string, roots []string) bool {
	const delimiters = " \t\r\n'\";&|<>()"
	contains := func(spelling string) bool {
		for rest := value; rest != ""; {
			before, after, found := strings.Cut(rest, spelling)
			if !found {
				return false
			}
			if strings.HasSuffix(before, "/") || strings.HasSuffix(before, `\`) {
				before = strings.ReplaceAll(before, `\`, "/")
				for _, root := range roots {
					if prefix, ok := strings.CutSuffix(before, root+"/"); ok {
						before = prefix
						break
					}
				}
			}
			start := before == "" || strings.IndexByte(delimiters+"=", before[len(before)-1]) >= 0
			end := after == "" || strings.IndexByte(delimiters, after[0]) >= 0
			if start && end {
				return true
			}
			rest = after
		}
		return false
	}
	return contains(filename) || strings.Contains(value, `\`) &&
		(contains(strings.ReplaceAll(filename, "/", `\`)) || contains(strings.ReplaceAll(filename, " ", `\ `)))
}

// Check the planned bytes even for read-only hosts and hosts without splices.
func (host finalizationConfig) checkRetainedHooks(content []byte, edits []migrate.FinalizeEdit, projectDirectory string) error {
	events, err := host.hookEvents(content)
	if err != nil {
		return err
	}
	roots := []string{filepath.ToSlash(projectDirectory)}
	if host.antigravity {
		roots = append(roots, "..")
	}
	if strings.HasPrefix(host.path, ".claude/") {
		roots = append(roots, "${CLAUDE_PROJECT_DIR}", "$CLAUDE_PROJECT_DIR")
	}
	roots = append(roots, ".")
	for _, event := range slices.Sorted(maps.Keys(events)) {
		location := "hooks." + event
		if host.antigravity {
			location = event
		}
		var input string
		var ambiguous bool
		dispatcher := host.walkHookCommands(events[event], func(field, command string, hook map[string]any) bool {
			if isDispatcher(command, hook["args"]) {
				return true
			}
			values := []string{command}
			if field == "powershell" || field == "command_windows" {
				values = powerShellList(command)
				if values == nil {
					ambiguous = true
					return true
				}
			}
			if path := host.plannedHookInput(values, hook, edits, roots); path != "" && (input == "" || path < input) {
				input = path
			}
			return false
		})
		if ambiguous {
			return &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path,
				Message: fmt.Sprintf("cannot verify PowerShell input at %s. Check quotes, comments and escapes before retrying", migrate.DiagnosticToken(location))}
		}
		if dispatcher {
			return &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path,
				Message: fmt.Sprintf("unmatched Tessl dispatcher at %s. Review and remove that dispatcher before retrying", migrate.DiagnosticToken(location))}
		}
		if input != "" {
			return &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path,
				Message: fmt.Sprintf("hook at %s names %s scheduled for deletion. Redirect the hook before retrying", migrate.DiagnosticToken(location), migrate.DiagnosticToken(input))}
		}
	}
	return nil
}
