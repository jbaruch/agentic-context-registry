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

func retainHookInputs(plan *migrate.FinalizePlan, command, reason, cwd string) {
	computed := strings.ContainsAny(hookRoot.Replace(hookQuoting.Replace(command)), "$`%*?[{") || changesDirectory.MatchString(command)
	matchHookInputs(plan, command, reason, cwd, computed)
}

// Script bodies include unrelated expansions, comments and data literals.
// Only a computed path or matching pattern provides evidence about an input.
func retainFileInputs(plan *migrate.FinalizePlan, content, reason, cwd string) {
	computed := strings.ContainsAny(content, "$`%*?[{") &&
		(strings.Contains(strings.ToLower(content), ".tessl") || strings.Contains(content, "/$") || strings.Contains(content, "/%"))
	matchHookInputs(plan, content, reason, cwd, computed)
}

func matchHookInputs(plan *migrate.FinalizePlan, raw, reason, cwd string, computed bool) {
	command := strings.ToLower(hookRoot.Replace(hookQuoting.Replace(raw)))
	// Stored archive members can contain literal paths and globs. A NUL
	// ends an operand, so unrelated header bytes cannot prefix its path.
	binary := strings.IndexByte(raw, 0) >= 0
	if binary {
		reason += " (binary input)"
	}
	var patterns []string
	for segment := range strings.SplitSeq(raw, "\x00") {
		if strings.ContainsAny(segment, "*?[") {
			patterns = append(patterns, nativeInputPatterns(segment, cwd)...)
		}
	}
	// In a file, bare wildcard punctuation also occurs in arithmetic,
	// shell case arms and block comments. A multi-level glob is a path.
	if !computed {
		patterns = slices.DeleteFunc(patterns, func(pattern string) bool {
			return strings.Trim(pattern, "*?") == ""
		})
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
		if !keep && !slices.ContainsFunc(patterns, func(pattern string) bool {
			return patternUsesPath(pattern, strings.ToLower(edit.Path), edit.LinkTarget != "")
		}) {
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

// A native link is itself an input when a hook globs a file below it.
func nativeInputPatterns(command, cwd string) []string {
	var patterns []string
	original := cwd
	directory, options := false, false
	var parents []string
	for {
		span := hookWords.FindStringIndex(command)
		if span == nil {
			return patterns
		}
		// Only unquoted separators occur between words. A subshell's cd
		// cannot change the base of a later glob in the parent.
		for _, separator := range command[:span[0]] {
			switch separator {
			case '(':
				parents = append(parents, cwd)
			case ')':
				if len(parents) != 0 {
					cwd = parents[len(parents)-1]
					parents = parents[:len(parents)-1]
				}
			}
		}
		token := command[span[0]:span[1]]
		command = command[span[1]:]
		// An assignment or inline option supplies a path, not another
		// directory command in the enclosing program.
		if key, value, ok := strings.Cut(token, "="); ok && !directory && key != "" && !strings.ContainsAny(key, "/'\"") {
			if strings.ContainsAny(value, "*?[") {
				patterns = append(patterns, nativeInputPatterns(value, cwd)...)
			}
			continue
		}
		// Keep adjacent shell fragments together so a quoted program
		// inherits earlier directory changes and a path keeps its prefix.
		word := inlineHookText(token)
		if word != token && strings.ContainsAny(word, "*?[") {
			patterns = append(patterns, nativeInputPatterns(word, cwd)...)
			// A string prefix in script source is not part of the path.
			if prefix := literalPrefix.FindString(token); prefix != "" {
				literal := inlineHookText(token[len(prefix)-1:])
				patterns = append(patterns, nativeInputPatterns(literal, cwd)...)
			}
		}
		base := cwd
		if relative := hookRoot.Replace(word); relative != word {
			base, word = ".", relative
		}
		word = strings.ToLower(hookPWD.Replace(word))
		if options && strings.HasPrefix(word, "-") && word != "-" {
			options = word != "--"
			continue
		}
		if !directory && (word == "cd" || word == "pushd") {
			directory, options = true, true
			continue
		}
		if !directory && word == "popd" {
			cwd = original
			continue
		}
		next := path.Join(base, word)
		if strings.ContainsAny(word, "*?[") {
			// A glob used as the directory operand is itself a link input.
			patterns = append(patterns, next)
			if cwd != original {
				patterns = append(patterns, path.Join(original, word))
			}
		}
		if directory {
			cwd = next
			directory, options = false, false
		}
	}
}

func patternUsesPath(pattern, filename string, link bool) bool {
	for pattern != "." && pattern != "/" {
		if matched, err := path.Match(pattern, filename); err == nil && matched {
			return true
		}
		// A globstar can span zero directories, including for regular files.
		if strings.Contains(pattern, "**/") {
			if matched, err := path.Match(strings.ReplaceAll(pattern, "**/", ""), filename); err == nil && matched {
				return true
			}
		}
		if !link { // Only a link can be traversed to reach another file.
			break
		}
		pattern = path.Dir(pattern)
	}
	return false
}

var changesDirectory = regexp.MustCompile(`(?:^|[\s;|&()])(?:cd|pushd|popd)(?:[\s;|&()]|$)`)

var literalPrefix = regexp.MustCompile(`^(?i:r|b|u|f|br|rb|fr|rf)['"]`)

const hookFragment = `'[^']*'|"(?:\\.|[^"\\])*"|\\.|[^\s'"\\;&|()<>]`

var hookWords = regexp.MustCompile("(?:" + hookFragment + ")+")
var shellInterpreter = regexp.MustCompile(`(?:^|/)(?:ba|da|z|k|a)?sh$`)
var shellCommentOrWord = regexp.MustCompile(`#[^\n]*|<<<|<<-?[ \t]*` + hookWords.String() + "|" + hookWords.String())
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

// A line beginning with # can still expand hook inputs in a here-document.
// Copy that data verbatim without interpreting any of its substitutions.
func shellInputText(source string) string {
	if !strings.Contains(source, "#") {
		return source
	}
	var kept strings.Builder
	for {
		span := shellCommentOrWord.FindStringIndex(source)
		if span == nil {
			return kept.String() + source
		}
		token := source[span[0]:span[1]]
		kept.WriteString(source[:span[0]])
		source = source[span[1]:]
		if token[0] == '#' {
			continue
		}
		kept.WriteString(token)
		if token == "<<<" || !strings.HasPrefix(token, "<<") {
			continue
		}
		// All documents declared on this line follow it in order.
		header, rest, newline := strings.Cut(source, "\n")
		if !newline {
			return kept.String() + source
		}
		kept.WriteString(header + "\n")
		source = rest
		for _, opening := range shellCommentOrWord.FindAllString(token+header, -1) {
			if opening == "<<<" || !strings.HasPrefix(opening, "<<") {
				continue
			}
			key, stripTabs := strings.CutPrefix(opening[2:], "-")
			delimiter := inlineHookText(strings.TrimSpace(key))
			for source != "" {
				line, _, _ := strings.Cut(source, "\n")
				end := min(len(source), len(line)+1)
				kept.WriteString(source[:end])
				source = source[end:]
				line = strings.TrimSuffix(line, "\r")
				if stripTabs {
					line = strings.TrimLeft(line, "\t")
				}
				if line == delimiter {
					break
				}
			}
		}
	}
}

// A rendered package script may also appear in failure diagnostics.
// Only unquoted command boundaries end its literal argument list.
func managedInputWords(plan *migrate.FinalizePlan, command, reason, cwd string) []string {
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
			retainHookInputs(plan, command[start:end], reason, cwd)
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
		retainHookInputs(plan, command[start:end], reason, cwd)
	}
	return inputs
}

func shellScriptOperand(command string, program []string) string {
	if len(program) == 0 || !shellInterpreter.MatchString(inlineHookText(program[0])) {
		return ""
	}
	args := program[1:]
	for len(args) > 0 {
		word := inlineHookText(args[0])
		args = args[1:]
		switch {
		case word == "--":
			if len(args) > 0 {
				return inlineHookText(args[0])
			}
		case !strings.HasPrefix(word, "-"):
			return word
		case word == "--rcfile" || word == "--init-file":
			if len(args) > 0 {
				args = args[1:]
			}
		case strings.HasPrefix(word, "--"):
			continue
		case strings.Contains(word, "c"):
			return ""
		case strings.Contains(word, "s"):
			return hookStdinFile(command)
		case strings.HasSuffix(word, "o") || strings.HasSuffix(word, "O"):
			if len(args) > 0 {
				args = args[1:]
			}
		}
	}
	return ""
}

// Only literal fd 0 redirects in this simple command supply a shell program.
func hookStdinFile(command string) string {
	var input, prior string
	end := 0
	for _, span := range hookWords.FindAllStringIndex(command, -1) {
		between := command[end:span[0]]
		if strings.ContainsAny(between, ";&|()\n") {
			break
		}
		word := command[span[0]:span[1]]
		otherFD := strings.HasPrefix(between, "<") && strings.Trim(prior, "0123456789") == "" && strings.Trim(prior, "0") != ""
		if !otherFD && strings.TrimSpace(between) == "<" {
			input = inlineHookText(word)
		}
		prior, end = word, span[1]
	}
	return input
}

// Inspect project files once. Never execute them or follow a second hop.
func inspectHookInputs(snapshot adapter.Snapshot, plan *migrate.FinalizePlan, command, reason, cwd string, generated bool) error {
	command = adapter.StripHookStandDown(command)
	command = strings.ReplaceAll(command, adapter.ClaudeHookProjectPrefix, "")
	// A recorded wrapper is ACR boilerplate. Inspect the package script and
	// its arguments without matching words from the launcher itself.
	var words []string
	if generated {
		words = managedInputWords(plan, command, reason, cwd)
	} else {
		retainHookInputs(plan, command, reason, cwd)
		words = hookWords.FindAllString(command, -1)
	}
	// Unwrapping identifies the interpreter. The wrapper may itself be a
	// project file, so keep the original words for the snapshot probes.
	program := hookInvocation(words)
	// env -S can supply additional file operands in a single original word.
	for _, operand := range program {
		if !slices.Contains(words, operand) {
			words = append(words, operand)
		}
	}
	script := shellScriptOperand(command, program)
	// A quoted inline command (e.g. sh -c 'sh scripts/check.sh') can name
	// a project file. Probe its words too, without following another script.
	for _, word := range words {
		if inner := inlineHookText(word); inner != word && !generated {
			words = append(words, hookWords.FindAllString(inner, -1)...)
		}
	}
	for _, word := range words {
		name := inlineHookText(word)
		if strings.HasPrefix(name, "-") {
			if _, value, inline := strings.Cut(name, "="); inline {
				name = value
			}
		}
		if name == "cd" || name == "pushd" || name == "popd" {
			retainHookInputs(plan, "$", reason+" (hook changes directory)", cwd)
			continue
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
				retainHookInputs(plan, "$", reason+" (unknown project root)", cwd)
				continue
			}
			relative, err := filepath.Rel(project.RootPath(), filepath.FromSlash(name))
			if err != nil || !filepath.IsLocal(relative) {
				continue
			}
			name, base = filepath.ToSlash(relative), "."
		}
		if strings.Contains("/"+name+"/", "/../") {
			// Cleaning a/../b erases a before the snapshot can reject a link.
			retainHookInputs(plan, "$", reason+" (unverified parent traversal)", cwd)
			continue
		}
		name = path.Join(base, name)
		if !fs.ValidPath(name) || name == "." || nativepath.Validate(name, "hook input") != nil {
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
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENAMETOOLONG) {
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
						retainHookInputs(plan, "$", reason+" (executable directory "+migrate.DiagnosticToken(name)+")", cwd)
					}
					continue
				}
			}
		}
		if errors.As(err, &oversized) || errors.As(err, &nonFile) ||
			errors.As(err, &nonDirectory) || errors.Is(err, fs.ErrPermission) {
			// The project may supply inputs we cannot see. Keep all candidates
			// and explain why, without weakening snapshot stability checks.
			retainHookInputs(plan, "$", reason+" (cannot inspect "+migrate.DiagnosticToken(name)+")", cwd)
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect %s for %s: %w", migrate.DiagnosticToken(name), reason, err)
		}
		through := reason + " through " + migrate.DiagnosticToken(name)
		if path.Ext(name) != ".json" || !json.Valid(file.Content) {
			runtime := generated && (strings.HasSuffix(name, "__"+freshness.ArtifactID+"/"+path.Base(freshness.SourcePath)) ||
				strings.HasSuffix(name, "/hooks/"+adapter.HookTranslatorBasename) ||
				strings.HasSuffix(name, "/hooks/"+adapter.WindowsHookTranslatorBasename))
			if !runtime {
				content := string(file.Content)
				extension := path.Ext(name)
				shellFile := word == script || extension == ".sh" || extension == ".bash" || extension == ".zsh" || extension == ".ksh"
				if shellFile {
					content = shellInputText(content)
				}
				retainFileInputs(plan, content, through, cwd)
			}
			continue
		}
		// Check decoded keys and values, including shell expansions inside
		// scripts. Object and array delimiters are just JSON structure.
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
				retainFileInputs(plan, literal, through, cwd)
			}
		}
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
					retainHookInputs(plan, "$", reason+" (unverified directory traversal)", cwd)
					return false
				}
				cwd = path.Clean(cwd)
				if !fs.ValidPath(cwd) || nativepath.Validate(cwd, "hook directory") != nil || strings.ContainsAny(cwd, "$`%*?[{") {
					retainHookInputs(plan, "$", reason+" (cannot resolve hook directory)", cwd)
					return false
				}
				// Keep argv boundaries and interpreter options in the same
				// invocation. In particular sh -c has no script-file operand.
				args, _ := hook["args"].([]any)
				for _, arg := range args {
					if value, ok := arg.(string); ok {
						if windows {
							value = strings.ReplaceAll(value, `\`, "/")
						}
						command += " " + adapter.SingleQuote(value)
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
