package migrateapp

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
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

// hookCommands keeps quoted and escaped separators inside the same operand.
// A nil result means the command ended inside a string, comment or escape.
func hookCommands(command string, powerShell bool) [][]string {
	commands := [][]string{}
	var words []string
	var word strings.Builder
	quoted := false
	finish := func() {
		if word.Len() != 0 || quoted {
			words = append(words, word.String())
			word.Reset()
			quoted = false
		}
	}
	endCommand := func() {
		finish()
		if len(words) != 0 {
			commands = append(commands, words)
			words = nil
		}
	}
	var quote byte
	tokenStart := true
	for i := 0; i < len(command); i++ {
		c := command[i]
		switch {
		case powerShell && c == '`' && quote != '\'':
			i++
			if i == len(command) {
				return nil
			}
			word.WriteByte(command[i])
		case !powerShell && c == '\\' && quote != '\'':
			// Preserve Windows separators alongside shell-escaped spaces.
			if i+1 == len(command) {
				return nil
			}
			next := command[i+1]
			if next == '"' || quote == 0 && strings.IndexByte(" \t'();&|<>", next) >= 0 {
				i++
				c = next
			}
			word.WriteByte(c)
		case quote != 0 && c == quote:
			if powerShell && i+1 < len(command) && command[i+1] == quote {
				i++
				word.WriteByte(c)
			} else {
				quote = 0
			}
		case quote != 0:
			word.WriteByte(c)
		case c == '\'' || c == '"':
			quote = c
			quoted = true
		case tokenStart && c == '#':
			endCommand()
			n := strings.IndexAny(command[i:], "\r\n")
			if n < 0 {
				return commands
			}
			i += n
			continue
		case powerShell && tokenStart && strings.HasPrefix(command[i:], "<#"):
			finish()
			n := strings.Index(command[i+2:], "#>")
			if n < 0 {
				return nil
			}
			i += n + 3
			continue
		case strings.IndexByte("\r\n;|&()", c) >= 0:
			endCommand()
		case strings.IndexByte(" \t<>", c) >= 0 || powerShell && c == ',':
			finish()
		default:
			word.WriteByte(c)
		}
		// PowerShell also allows comments after a string or index expression.
		tokenStart = quote == 0 && (word.Len() == 0 || powerShell && strings.IndexByte("{}]'\"", c) >= 0)
	}
	if quote != 0 {
		return nil
	}
	endCommand()
	return commands
}

// A shell's -c argument is itself a command, even when passed as one
// quoted string or as a single argv element.
func hookInputs(command string, args any, powerShell bool) []string {
	commands := hookCommands(command, powerShell)
	if commands == nil {
		return nil
	}
	argv, ok := args.([]any)
	if args != nil && !ok || len(argv) > 0 && len(commands) != 1 {
		return nil
	}
	for _, arg := range argv {
		value, ok := arg.(string)
		if !ok {
			return nil
		}
		commands[0] = append(commands[0], value)
	}
	values := []string{}
	for _, words := range commands {
		for _, value := range words {
			if key, operand, found := strings.Cut(value, "="); found && !strings.ContainsAny(key, "/\\ \t") {
				value = operand
			}
			values = append(values, value)
		}
		if script, ok := hookShellScript(words); ok {
			nested := hookInputs(script, nil, false)
			if nested == nil {
				return nil
			}
			values = append(values, nested...)
		}
	}
	return values
}

// Only an executable shell can give its arguments command semantics.
// Skip leading assignments and launchers, stopping at the first program.
func hookShellScript(words []string) (string, bool) {
	for len(words) > 0 {
		word := words[0]
		words = words[1:]
		if name, _, ok := strings.Cut(word, "="); ok && !strings.ContainsAny(name, "/\\ \t") {
			continue
		}
		switch launcher := filepath.Base(word); launcher {
		case "!", "if", "then", "elif", "else", "while", "until", "do", "{":
			continue
		case "env", "exec", "command", "time", "sudo", "timeout":
			for len(words) > 0 && strings.HasPrefix(words[0], "-") {
				option := words[0]
				words = words[1:]
				if option == "--" {
					break
				}
				if launcher == "command" && (option == "-v" || option == "-V") {
					return "", false
				}
				var takesValue bool
				switch {
				case launcher == "timeout" && strings.HasPrefix(option, "--"):
					// Long options accept abbreviations. An attached =value
					// already supplies the argument and cannot match a prefix.
					takesValue = strings.HasPrefix("--signal", option) || strings.HasPrefix("--kill-after", option)
				case launcher == "timeout":
					flag := strings.TrimLeft(option[1:], "fpv")
					takesValue = flag == "s" || flag == "k"
				default:
					takesValue = slices.Contains([]string{"-u", "--unset", "-C", "--chdir", "-g", "--user", "--group", "-a"}, option)
				}
				if takesValue && len(words) > 0 {
					words = words[1:]
				}
			}
			if launcher == "timeout" && len(words) > 0 {
				words = words[1:] // Duration precedes the executable.
			}
		case "sh", "bash", "zsh", "ksh", "dash":
			return shellCommandOperand(words)
		default:
			return "", false
		}
	}
	return "", false
}

// The first positional operand is command text only with -c. Shell
// options and their arguments can appear on either side of that flag.
func shellCommandOperand(args []string) (string, bool) {
	inline := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--":
			if i+1 < len(args) {
				return args[i+1], inline
			}
			return "", false
		case arg == "--rcfile" || arg == "--init-file":
			i++
		case strings.HasPrefix(arg, "--"):
			continue
		case len(arg) > 1 && (arg[0] == '-' || arg[0] == '+'):
			inline = inline || strings.Contains(arg, "c")
			if strings.ContainsAny(arg, "oO") {
				i++
			}
		default:
			return arg, inline
		}
	}
	return "", false
}

// A different case spelling is a match only if this filesystem resolves both
// names to the same file. Only look up case variants of known deletion paths.
func sameHookPath(candidate, planned string) (bool, error) {
	if candidate == planned {
		return true, nil
	}
	if !strings.EqualFold(candidate, planned) {
		return false, nil
	}
	alias, err := os.Lstat(candidate)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	original, err := os.Lstat(planned)
	if err != nil {
		return false, err
	}
	return os.SameFile(alias, original), nil
}

// A literal path can veto a planned deletion. Absence of a literal never
// proves ownership.
func (host finalizationConfig) plannedHookInput(values []string, hook map[string]any, edits []migrate.FinalizeEdit, projectDirectory string) (string, error) {
	base := projectDirectory
	if strings.HasPrefix(host.path, ".github/hooks/") {
		cwd, _ := hook["cwd"].(string)
		cwd = strings.ReplaceAll(cwd, "\\", "/")
		if filepath.IsAbs(cwd) {
			base = cwd
		} else {
			base = filepath.Join(base, cwd)
		}
	}
	for i, value := range values {
		value = strings.ReplaceAll(value, "\\", "/")
		if host.antigravity {
			value = strings.TrimPrefix(value, "../")
		}
		if strings.HasPrefix(host.path, ".claude/") {
			value = strings.TrimPrefix(value, "${CLAUDE_PROJECT_DIR}/")
			value = strings.TrimPrefix(value, "$CLAUDE_PROJECT_DIR/")
		}
		if !filepath.IsAbs(value) {
			value = filepath.Join(base, value)
		}
		values[i] = filepath.Clean(value)
	}
	for _, edit := range edits {
		if edit.Operation != "delete" {
			continue
		}
		planned := filepath.Join(projectDirectory, edit.Path)
		for _, value := range values {
			match, err := sameHookPath(value, planned)
			if err != nil || match {
				return edit.Path, err
			}
		}
	}
	return "", nil
}

// Check the planned bytes even for read-only hosts and hosts without splices.
func (host finalizationConfig) checkRetainedHooks(content []byte, edits []migrate.FinalizeEdit, projectDirectory string) error {
	events, err := host.hookEvents(content)
	if err != nil {
		return err
	}
	for _, event := range slices.Sorted(maps.Keys(events)) {
		location := "hooks." + event
		if host.antigravity {
			location = event
		}
		var input string
		var ambiguous string
		dispatcher := host.walkHookCommands(events[event], func(field, command string, hook map[string]any) bool {
			if isDispatcher(command, hook["args"]) {
				return true
			}
			powerShell := field == "powershell" || field == "command_windows"
			values := hookInputs(command, hook["args"], powerShell)
			if values == nil {
				ambiguous = "shell"
				if powerShell {
					ambiguous = "PowerShell"
				}
				return true
			}
			path, err := host.plannedHookInput(values, hook, edits, projectDirectory)
			if err != nil {
				ambiguous = "filesystem"
				return true
			}
			if path != "" && (input == "" || path < input) {
				input = path
			}
			return false
		})
		if ambiguous != "" {
			return &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path,
				Message: fmt.Sprintf("cannot verify %s input at %s. Check path access, quotes, comments and escapes before retrying", ambiguous, migrate.DiagnosticToken(location))}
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
