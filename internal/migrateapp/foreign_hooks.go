package migrateapp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/nativepath"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
	"github.com/pelletier/go-toml/v2"
)

func dispatcherCommand(root, event, agent string) string {
	return fmt.Sprintf("tessl hook run --plugin-path=%q --event=%q --agent=%s --schema-version=1", root, event, agent)
}

// This check can only veto a plan. Removal requires a matching rendered group.
func isDispatcher(command string, args any) bool {
	var words []string
	end := 0
	for _, span := range hookWords.FindAllStringIndex(command, -1) {
		if strings.ContainsAny(command[end:span[0]], ";&|()\n") {
			if dispatcherInvocation(words) {
				return true
			}
			words = nil
		}
		words = append(words, command[span[0]:span[1]])
		end = span[1]
	}
	if len(words) == 0 {
		return false
	}
	if argv, ok := args.([]any); ok {
		for _, arg := range argv {
			value, ok := arg.(string)
			if !ok {
				break
			}
			words = append(words, value)
		}
	}
	return dispatcherInvocation(words)
}

// Unwrap only literal command prefixes shared by both hook checks.
func hookInvocation(words []string) []string {
	for len(words) > 1 {
		wrapper := path.Base(hookQuoting.Replace(words[0]))
		switch wrapper {
		case "command", "exec":
			words = words[1:]
			for len(words) > 1 {
				flag := hookQuoting.Replace(words[0])
				if flag == "--" {
					words = words[1:]
					break
				}
				if !strings.HasPrefix(flag, "-") || flag == "-" || wrapper == "command" && flag != "-p" {
					break
				}
				if wrapper == "exec" && strings.TrimLeft(strings.TrimPrefix(flag, "-"), "cl") == "a" {
					if len(words) < 3 {
						return nil
					}
					words = words[1:]
				}
				words = words[1:]
			}
			continue
		case "env":
			words = words[1:]
		default:
			return words
		}
		for len(words) != 0 {
			flag := inlineHookText(words[0])
			if flag == "-u" || flag == "--unset" || flag == "-C" || flag == "--chdir" {
				if len(words) < 3 {
					return nil
				}
				words = words[2:]
				continue
			}
			if strings.HasPrefix(flag, "-S") || flag == "--split-string" || strings.HasPrefix(flag, "--split-string=") {
				split := strings.TrimPrefix(strings.TrimPrefix(flag, "--split-string="), "-S")
				if flag == "-S" || flag == "--split-string" {
					if len(words) < 2 {
						return nil
					}
					split = inlineHookText(words[1])
					words = words[1:]
				}
				words = append(hookWords.FindAllString(split, -1), words[1:]...)
				if len(words) == 0 {
					return nil
				}
				continue
			}
			if strings.HasPrefix(flag, "-u") || strings.HasPrefix(flag, "-C") {
				words = words[1:]
				continue
			}
			if flag != "--" && flag != "-i" && flag != "--ignore-environment" && !strings.Contains(flag, "=") {
				break
			}
			words = words[1:]
		}
	}
	return words
}

func dispatcherInvocation(words []string) bool {
	words = hookInvocation(words)
	if len(words) < 2 {
		return false
	}
	switch path.Base(hookQuoting.Replace(words[0])) {
	case "sh", "bash", "dash", "zsh", "ksh":
		inline := false
		for i := 1; i < len(words); i++ {
			flag := hookQuoting.Replace(words[i])
			if flag == "--" {
				i++
			} else if flag == "--rcfile" || flag == "--init-file" {
				i++
				continue
			} else if strings.HasPrefix(flag, "--") {
				continue
			} else if strings.HasPrefix(flag, "-") || strings.HasPrefix(flag, "+") {
				inline = inline || strings.Contains(flag, "c")
				if strings.HasSuffix(flag, "o") || strings.HasSuffix(flag, "O") {
					i++
				}
				continue
			}
			if inline && i < len(words) {
				return isDispatcher(inlineHookText(words[i]), nil)
			}
			break
		}
	}
	return len(words) >= 3 && hookQuoting.Replace(path.Base(words[0])) == "tessl" &&
		hookQuoting.Replace(words[1]) == "hook" && hookQuoting.Replace(words[2]) == "run"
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

var hookRoot = strings.NewReplacer("${CLAUDE_PROJECT_DIR}/", "", "$CLAUDE_PROJECT_DIR/", "")

var hookPWD = strings.NewReplacer("${PWD}/", "", "$PWD/", "")

var hookQuoting = strings.NewReplacer("'", "", `"`, "", `\`, "")

func retainHookInputs(plan *migrate.FinalizePlan, command, reason string, generated bool) {
	computed := strings.ContainsAny(hookRoot.Replace(hookQuoting.Replace(command)), "$`%*?[{") || changesDirectory.MatchString(command)
	matchHookInputs(plan, command, reason, computed, !generated && !plainHook(command))
}

// Only one literal invocation can authorize retiring skill links. Treat
// unfamiliar syntax as uncertainty, even in comments or non-shell files.
var literalHook = regexp.MustCompile(`^[a-zA-Z0-9_./+-]+([ \t]+[a-zA-Z0-9_./+-]+)*$`)
var skillOrDirectory = regexp.MustCompile(`(?i)\b(skills?\b|tessl__|(?:cd|pushd|popd)\b)`)

func plainHook(input string) bool {
	return literalHook.MatchString(strings.Trim(input, " \t")) && !skillOrDirectory.MatchString(input)
}

// Tessl state still needs evidence of a computed path. The skill check
// applies to the entire file, including comments and data literals.
func retainFileInputs(plan *migrate.FinalizePlan, content, reason string, generated bool) {
	computed := strings.ContainsAny(content, "$`%*?[{") &&
		(strings.Contains(strings.ToLower(content), ".tessl") || strings.Contains(content, "/$") || strings.Contains(content, "/%"))
	line := strings.TrimSuffix(content, "\n")
	line = strings.TrimSuffix(line, "\r")
	matchHookInputs(plan, content, reason, computed, !generated && !plainHook(line))
}

func matchHookInputs(plan *migrate.FinalizePlan, raw, reason string, computed, keepSkills bool) {
	command := strings.ToLower(hookRoot.Replace(hookQuoting.Replace(raw)))
	glob := strings.ContainsAny(command, "*?[")
	binary := strings.IndexByte(raw, 0) >= 0
	if binary {
		reason += " (binary input)"
	}
	plan.Edits = slices.DeleteFunc(plan.Edits, func(edit migrate.FinalizeEdit) bool {
		if edit.Operation != "delete" {
			return false
		}
		// Every path suffix contains the basename, regardless of separator.
		name := strings.ToLower(path.Base(edit.Path))
		stem := strings.TrimSuffix(name, path.Ext(name))
		if stem == "" { // A dotfile without another extension is its own stem.
			stem = name
		}
		state := edit.Path == "tessl.json" || strings.HasPrefix(edit.Path, ".tessl/")
		// A path to a personal script below .tessl also needs its manifest.
		installation := edit.Path == "tessl.json" && strings.Contains(command, ".tessl/")
		keep := installation || state && (computed || binary) || strings.Contains(command, name) || mentionsStem(command, stem)
		keep = keep || (keepSkills && edit.LinkTarget != "") || (glob && edit.Kind == "rule")
		if !keep {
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
}

// Bare filenames can occur in expressions such as 'tessl'+'.json'.
// A hyphen belongs to the token so --plugin does not name plugin.json.
func mentionsStem(text, stem string) bool {
	const boundaries = "}{\x00 ./\r\n\t=,;:|&()<>+!@#~"
	for offset := 0; offset < len(text); {
		i := strings.Index(text[offset:], stem)
		if i < 0 {
			return false
		}
		i += offset
		end := i + len(stem)
		// Parameter defaults may repeat the stem in the variable name.
		fallback := i > 0 && text[i-1] == '-' && strings.LastIndex(text[:i], "${") > strings.LastIndexByte(text[:i], '}')
		if (i == 0 || fallback || strings.IndexByte(boundaries, text[i-1]) >= 0) &&
			(end == len(text) || strings.IndexByte(boundaries, text[end]) >= 0) {
			return true
		}
		offset = end
	}
	return false
}

var changesDirectory = regexp.MustCompile(`(?:^|[\s;|&()])(?:cd|pushd|popd)(?:[\s;|&()]|$)`)

const hookFragment = `'[^']*'|"(?:\\.|[^"\\])*"|\\.|[^\s'"\\;&|()<>]`

var hookWords = regexp.MustCompile("(?:" + hookFragment + ")+")
var hookFragments = regexp.MustCompile(hookFragment)

var inlineHookEscapes = strings.NewReplacer(`\\`, `\`, `\"`, `"`)

// Adjacent quoted and escaped fragments form one filename. Decode each
// fragment once, preserving literal quotes inside it, including apostrophes.
func inlineHookText(word string) string {
	if !strings.ContainsAny(word, "'\"\\") {
		return word
	}
	return hookFragments.ReplaceAllStringFunc(word, func(fragment string) string {
		switch fragment[0] {
		case '\'':
			return fragment[1 : len(fragment)-1]
		case '"':
			return inlineHookEscapes.Replace(fragment[1 : len(fragment)-1])
		case '\\':
			return fragment[1:]
		}
		return fragment
	})
}

// A rendered package script may also appear in failure diagnostics.
// Only unquoted command boundaries end its literal argument list.
func managedInputWords(plan *migrate.FinalizePlan, command, reason string) []string {
	// Grok passes the entire generated invocation as one shell argument.
	if outer, wrapped := strings.CutPrefix(command, "/bin/bash -c "); wrapped {
		if inner := inlineHookText(outer); adapter.SingleQuote(inner) == outer {
			command = inner
		}
	}
	var inputs []string
	start, end := -1, 0
	for _, span := range hookWords.FindAllStringIndex(command, -1) {
		if start >= 0 && strings.ContainsAny(command[end:span[0]], "\n;&|") {
			retainHookInputs(plan, command[start:end], reason, true)
			start = -1
		}
		name := inlineHookText(command[span[0]:span[1]])
		if start < 0 && strings.Contains(name, "/hooks/acr__") && fs.ValidPath(name) && strings.HasPrefix(name, ".") {
			start = span[1]
		}
		if start >= 0 {
			inputs = append(inputs, command[span[0]:span[1]])
		}
		end = span[1]
	}
	if start >= 0 {
		retainHookInputs(plan, command[start:end], reason, true)
	}
	return inputs
}

// Inspect project files once. Never execute them or follow a second hop.
func inspectHookInputs(snapshot adapter.Snapshot, plan *migrate.FinalizePlan, command, reason, cwd string, generated bool) error {
	// A recorded wrapper is ACR boilerplate. Inspect the package script and
	// its arguments without matching words from the launcher itself.
	var words []string
	if generated {
		command = adapter.StripHookStandDown(command)
		command = strings.ReplaceAll(command, adapter.ClaudeHookProjectPrefix, "")
		words = managedInputWords(plan, command, reason)
	} else {
		// Probe literal names for Tessl state and more specific diagnostics.
		// The whole command still has to pass the skill check below.
		words = hookWords.FindAllString(command, -1)
		for _, word := range words {
			if inner := inlineHookText(word); inner != word {
				words = append(words, hookWords.FindAllString(inner, -1)...)
			}
		}
	}
	for _, word := range words {
		name := inlineHookText(word)
		// Generated launchers can pass a file as --key=value.
		if _, filename, inline := strings.Cut(name, "="); generated && inline {
			name = filename
		}
		base := cwd
		if relative := hookRoot.Replace(name); relative != name {
			name = relative
			base = "."
		}
		name = hookPWD.Replace(name)
		if filepath.IsAbs(filepath.FromSlash(name)) {
			project, ok := snapshot.(*adapter.RootSnapshot)
			if !ok {
				retainHookInputs(plan, "$", reason+" (unknown project root)", generated)
				continue
			}
			relative, err := filepath.Rel(project.RootPath(), filepath.FromSlash(name))
			if err != nil || !filepath.IsLocal(relative) {
				if !generated {
					matchHookInputs(plan, "$", reason+" (outside project)", false, true)
				}
				continue
			}
			name, base = filepath.ToSlash(relative), "."
		}
		if strings.Contains("/"+name+"/", "/../") {
			// Cleaning a/../b erases a before the snapshot can reject a link.
			retainHookInputs(plan, "$", reason+" (unverified parent traversal)", generated)
			continue
		}
		name = path.Join(base, name)
		if !fs.ValidPath(name) || nativepath.Validate(name, "hook input") != nil {
			retainHookInputs(plan, "$", reason+" (invalid file path)", generated)
			continue
		}
		if name == "." {
			continue
		}
		// A managed Codex launcher names agents.yaml to locate the root.
		// Its sharedSkills flag is not a reference to a Tessl SKILL.md.
		if generated && name == dependency.ProjectFilename {
			continue
		}
		file, err := snapshot.ReadFile(name)
		var oversized *adapter.FileTooLargeError
		var nonFile *adapter.NonRegularFileError
		var nonDirectory *realize.NonDirectoryParentError
		if errors.Is(err, fs.ErrNotExist) {
			// Bare program names and arguments need not be project files.
			if !generated && (strings.Contains(word, "/") || path.Ext(word) != "") {
				matchHookInputs(plan, "$", reason+" (missing project file)", false, true)
			}
			continue
		}
		if errors.As(err, &nonFile) {
			if directories, ok := snapshot.(adapter.DirectorySnapshot); ok {
				entries, dirErr := directories.ReadDir(name)
				if dirErr == nil {
					// A directory can itself be a script (python3 scripts).
					// Its entry point is the first hop, never a recursive scan.
					if slices.ContainsFunc(entries, func(entry adapter.ObservedEntry) bool {
						base := path.Base(entry.Path)
						return base == "__main__.py" || base == "package.json" || strings.HasPrefix(base, "index.")
					}) {
						retainHookInputs(plan, "$", reason+" (executable directory "+migrate.DiagnosticToken(name)+")", generated)
					}
					continue
				}
			}
		}
		if errors.As(err, &oversized) || errors.As(err, &nonFile) ||
			errors.As(err, &nonDirectory) || errors.Is(err, fs.ErrPermission) || errors.Is(err, syscall.ENAMETOOLONG) {
			// The project may supply inputs we cannot see. Keep all candidates
			// and explain why, without weakening snapshot stability checks.
			retainHookInputs(plan, "$", reason+" (cannot inspect "+migrate.DiagnosticToken(name)+")", generated)
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect %s for %s: %w", migrate.DiagnosticToken(name), reason, err)
		}
		// The inventory already names installed scripts for manual cleanup.
		through := reason
		if !strings.HasPrefix(name, ".tessl/") {
			through += " through " + migrate.DiagnosticToken(name)
		}
		if path.Ext(name) != ".json" || !json.Valid(file.Content) {
			runtime := generated && (strings.HasSuffix(name, "__"+freshness.ArtifactID+"/"+path.Base(freshness.SourcePath)) ||
				strings.HasSuffix(name, "/hooks/"+adapter.HookTranslatorBasename) ||
				strings.HasSuffix(name, "/hooks/"+adapter.WindowsHookTranslatorBasename))
			if !runtime {
				retainFileInputs(plan, string(file.Content), through, generated)
			}
			continue
		}
		// Check decoded strings, including escaped shell syntax. JSON
		// object and array delimiters are data, including in tessl.json.
		decoder := json.NewDecoder(bytes.NewReader(file.Content))
		decoder.UseNumber()
		for {
			token, err := decoder.Token()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return fmt.Errorf("inspect JSON input %s: %w", migrate.DiagnosticToken(name), err)
			}
			if literal, ok := token.(string); ok {
				retainFileInputs(plan, literal, through, generated)
			}
		}
	}
	if !generated {
		retainHookInputs(plan, command, reason, false)
	}
	return nil
}

// Check the planned bytes even for read-only hosts and hosts without splices.
func (host finalizationConfig) checkRetainedHooks(snapshot adapter.Snapshot, content []byte, plan *migrate.FinalizePlan, hashes []string) error {
	events, err := host.hookEvents(content)
	if err != nil {
		return err
	}
	managed, err := preserve.ManagedHookGroups(host.format, host.path, content, hashes)
	if err != nil {
		return err
	}
	for _, event := range slices.Sorted(maps.Keys(events)) {
		location := "hooks." + event
		if host.antigravity {
			location = event
		}
		reason := fmt.Sprintf("possible input to hook at %s %s", migrate.DiagnosticToken(host.path), migrate.DiagnosticToken(location))
		groups, ok := events[event].([]any)
		if !ok {
			groups = []any{events[event]}
		}
		for i, group := range groups {
			generated := len(managed[event]) == len(groups) && managed[event][i]
			dispatcher := host.walkHookCommands(group, func(field, command string, hook map[string]any) bool {
				windows := field == "powershell" || field == "command_windows"
				if windows {
					command = strings.ReplaceAll(command, `\`, "/")
				}
				if isDispatcher(command, hook["args"]) {
					return true
				}
				cwd, _ := hook["cwd"].(string)
				if windows {
					cwd = strings.ReplaceAll(cwd, `\`, "/")
				}
				if strings.Contains("/"+cwd+"/", "/../") {
					retainHookInputs(plan, "$", reason+" (unverified directory traversal)", generated)
					return false
				}
				cwd = path.Clean(cwd)
				if !fs.ValidPath(cwd) || nativepath.Validate(cwd, "hook directory") != nil ||
					strings.ContainsAny(cwd, "$`%*?[{") || !generated && !plainHook(cwd) {
					retainHookInputs(plan, "$", reason+" (cannot resolve hook directory)", generated)
					return false
				}
				// Preserve argv boundaries when a literal contains whitespace.
				args, ok := hook["args"].([]any)
				if !generated && hook["args"] != nil && !ok {
					retainHookInputs(plan, "$", reason+" (unrecognized arguments)", false)
					return false
				}
				for _, arg := range args {
					if value, ok := arg.(string); ok {
						if windows {
							value = strings.ReplaceAll(value, `\`, "/")
						}
						if generated || strings.ContainsAny(value, " \t\r\n") {
							value = adapter.SingleQuote(value)
						}
						command += " " + value
					} else if !generated {
						retainHookInputs(plan, "$", reason+" (unrecognized argument)", false)
						return false
					}
				}
				err = inspectHookInputs(snapshot, plan, command, reason, cwd, generated)
				return err != nil
			})
			if err != nil {
				return err
			}
			if dispatcher {
				return &preserve.ConflictError{Code: preserve.CodeConfigConflict, Path: host.path,
					Message: fmt.Sprintf("unmatched Tessl dispatcher at %s. Review and remove that dispatcher before retrying", migrate.DiagnosticToken(location))}
			}
		}
	}
	return nil
}
