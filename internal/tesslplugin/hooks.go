package tesslplugin

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const tesslPluginDirPrefix = "${TESSL_PLUGIN_DIR}/"

// Only unquoted literal operands are portable between shell and argv forms.
var literalHookArgs = regexp.MustCompile(`^([ \t]+[a-zA-Z0-9_./:=+@%,-]+)*[ \t]*$`)

var acrAdapterIDs = []string{"claude-code", "codex", "cursor"}

type mappedHook struct {
	Path      string
	Event     manifest.HookEvent
	Args      []string
	Tool      string
	Consensus bool
	Agents    []string
}

// ParsedHookCommand is the one normalized representation of Tessl's closed
// hook-command grammar.
type ParsedHookCommand struct {
	Path string
	Args []string
}

type hookKey struct {
	path  string
	event manifest.HookEvent
}

func mapPluginHooks(plugin *PluginManifest) ([]mappedHook, error) {
	if plugin == nil {
		return nil, nil
	}
	grouped := make(map[hookKey][]mappedHook)
	var findings []error

	add := func(eventName, agent string, group HookGroup) error {
		event, ok := vendorHookEvent(eventName)
		if !ok {
			return unsupportedHookEventError(eventName)
		}
		tool, err := hookTool(event, group.Matcher)
		if err != nil {
			findings = append(findings, err)
		}
		for _, command := range group.Hooks {
			if command.Type != "command" {
				findings = append(findings, unsupportedHookTypeError(command.Type))
				continue
			}
			parsed, err := ParseHookCommand(command.Command, command.Args)
			if err != nil {
				findings = append(findings, conversionError(CodeUnmappedField, "command", "%v", err))
				continue
			}
			if err := validateEmittedPath(parsed.Path); err != nil {
				return err
			}
			hook := mappedHook{Path: parsed.Path, Event: event, Args: parsed.Args, Tool: tool, Agents: nil}
			if agent == "" {
				hook.Consensus = true
			} else {
				hook.Agents = []string{agent}
			}
			key := hookKey{path: parsed.Path, event: event}
			grouped[key] = append(grouped[key], hook)
		}
		return nil
	}

	events := sortedKeys(plugin.Hooks)
	for _, eventName := range events {
		for _, group := range plugin.Hooks[eventName] {
			if err := add(eventName, "", group); err != nil {
				if len(ManualMigrationErrors(err)) == 0 {
					return nil, err
				}
				findings = append(findings, err)
			}
		}
	}
	agents := sortedKeys(plugin.NativeHooks)
	for _, agent := range agents {
		eventNames := sortedKeys(plugin.NativeHooks[agent])
		for _, eventName := range eventNames {
			for _, group := range plugin.NativeHooks[agent][eventName] {
				if err := add(eventName, agent, group); err != nil {
					if len(ManualMigrationErrors(err)) == 0 {
						return nil, err
					}
					findings = append(findings, err)
				}
			}
		}
	}

	keys := make([]hookKey, 0, len(grouped))
	for key := range grouped {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(left, right int) bool {
		if keys[left].event != keys[right].event {
			return keys[left].event < keys[right].event
		}
		return keys[left].path < keys[right].path
	})

	result := make([]mappedHook, 0, len(keys))
	for _, key := range keys {
		collapsed, widening, err := collapseHookGroup(grouped[key])
		if err != nil {
			if len(ManualMigrationErrors(err)) == 0 {
				return nil, err
			}
			findings = append(findings, err)
			continue
		}
		if widening {
			findings = append(findings, conversionError(CodeAgentWidening, collapsed.Path,
				"nativeHooks for %s on %s run on %s\nconverting would also fire on %s. Move the entry into consensus hooks before conversion",
				collapsed.Path, strings.Join(collapsed.Agents, ", "), strings.Join(collapsed.Agents, ", "), strings.Join(acrAdapterIDs, ", ")))
		}
		result = append(result, collapsed)
	}
	return result, errors.Join(findings...)
}

func unsupportedHookEventError(eventName string) *Error {
	return conversionError(CodeUnmappedField, eventName,
		"hook event %s is outside the v1 vocabulary\nuse a v1 Tessl event or drop the hook", cli.DiagnosticToken(eventName))
}

// hookSchemaVersion keeps the v1 contract unless a hook needs the tool field.
func hookSchemaVersion(value manifest.Manifest) int {
	for _, hook := range value.Artifacts.Hooks {
		if hook.Tool != "" {
			return manifest.SchemaVersionHookTool
		}
	}
	return value.SchemaVersion
}

// hookTool maps a Tessl group matcher onto the manifest's tool restriction.
func hookTool(event manifest.HookEvent, matcher string) (string, error) {
	if matcher == "" {
		return "", nil
	}
	if matcher == "Bash" && event == manifest.HookPreToolUse {
		return manifest.HookToolShell, nil
	}
	return "", conversionError(CodeUnmappedField, "matcher",
		"hook matcher %s has no agent-plugin.yaml field\nuse matcher Bash on PreToolUse, move the restriction into the hook script, or drop the matcher", cli.DiagnosticToken(matcher))
}

func unsupportedHookTypeError(hookType string) *Error {
	return conversionError(CodeUnmappedField, "type",
		"hook type %s is not supported\nonly type \"command\" maps onto agent-plugin.yaml", cli.DiagnosticToken(hookType))
}

func collapseHookGroup(hooks []mappedHook) (mappedHook, bool, error) {
	if len(hooks) == 0 {
		return mappedHook{}, false, fmt.Errorf("internal error: empty hook group")
	}
	canonical := hooks[0]
	agents := map[string]struct{}{}
	consensus := canonical.Consensus
	for _, hook := range hooks {
		if hook.Path != canonical.Path || hook.Event != canonical.Event || hook.Tool != canonical.Tool || !stringSlicesEqual(hook.Args, canonical.Args) {
			return mappedHook{}, false, conversionError(CodeUnmappedField, hook.Path,
				"hook command bodies for %s on %s diverge\nkeep one command form or move the consensus into hooks", hook.Path, hook.Event)
		}
		if hook.Consensus {
			consensus = true
		}
		for _, agent := range hook.Agents {
			agents[agent] = struct{}{}
		}
	}
	canonical.Consensus = consensus
	canonical.Agents = sortedSet(agents)
	widening := !consensus && widensAgents(canonical.Agents, acrAdapterIDs)
	return canonical, widening, nil
}

// ParseHookCommand accepts the two forms Tessl emits and refuses every other
// spelling with the shared operator remedy.
func ParseHookCommand(command string, args []string) (ParsedHookCommand, error) {
	if len(args) != 0 {
		if command != "bash" {
			return ParsedHookCommand{}, invalidHookCommand(command)
		}
		if !strings.HasPrefix(args[0], tesslPluginDirPrefix) {
			return ParsedHookCommand{}, invalidHookCommand(command)
		}
		relpath := strings.TrimPrefix(args[0], tesslPluginDirPrefix)
		if !ValidPluginRelPath(relpath) {
			return ParsedHookCommand{}, invalidHookCommand(command)
		}
		extra := append([]string(nil), args[1:]...)
		return ParsedHookCommand{Path: relpath, Args: extra}, nil
	}
	// The script runs through bash or directly through its shebang.
	for _, prefix := range []string{`bash "${TESSL_PLUGIN_DIR}/`, `"${TESSL_PLUGIN_DIR}/`} {
		if rest, ok := strings.CutPrefix(command, prefix); ok {
			relative, suffix, closed := strings.Cut(rest, `"`)
			if closed && ValidPluginRelPath(relative) && !strings.ContainsAny(relative, "$`\n\r") && literalHookArgs.MatchString(suffix) {
				return ParsedHookCommand{Path: relative, Args: append([]string(nil), strings.Fields(suffix)...)}, nil
			}
		}
	}
	return ParsedHookCommand{}, invalidHookCommand(command)
}

func invalidHookCommand(command string) error {
	return diagnostic.WithAdvice(fmt.Errorf("hook command %s is outside the closed Tessl grammar", cli.DiagnosticToken(command)), "use bash with ${TESSL_PLUGIN_DIR}/ or drop the hook")
}

// ValidPluginRelPath reports whether a path is a non-empty relative POSIX path.
func ValidPluginRelPath(relpath string) bool {
	if relpath == "" || relpath == "." || strings.ContainsRune(relpath, '\x00') || strings.HasPrefix(relpath, "/") || strings.Contains(relpath, "\\") {
		return false
	}
	for _, segment := range strings.Split(relpath, "/") {
		if segment == "" || segment == ".." {
			return false
		}
	}
	return path.Clean(relpath) == relpath
}

func validateEmittedPath(relative string) error {
	if relative == "" || strings.HasPrefix(relative, "/") || strings.Contains(relative, "\\") {
		return conversionError(string(manifest.CodeInvalidPath), relative,
			"path %s is absolute or uses a backslash\nuse a package-relative POSIX path", cli.DiagnosticToken(relative))
	}
	for _, segment := range strings.Split(relative, "/") {
		if segment == ".." {
			return conversionError(string(manifest.CodeInvalidPath), relative,
				"path %s contains a parent directory segment\nuse a package-relative POSIX path", cli.DiagnosticToken(relative))
		}
	}
	return nil
}

func hookBasename(hookPath string) string {
	base := path.Base(hookPath)
	return strings.TrimSuffix(base, path.Ext(base))
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func sortedSet(values map[string]struct{}) []string {
	result := make([]string, 0, len(values))
	for value := range values {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func stringSlicesEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func widensAgents(got, universe []string) bool {
	have := make(map[string]struct{}, len(got))
	for _, item := range got {
		have[item] = struct{}{}
	}
	for _, adapter := range universe {
		if _, ok := have[adapter]; !ok {
			return true
		}
	}
	return false
}
