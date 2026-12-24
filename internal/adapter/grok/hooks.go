package grok

import (
	"encoding/json"
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"path"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const (
	hooksRoot = ".grok/hooks"
	// HooksConfig is the reserved ACR hook config in Grok's native directory.
	HooksConfig = hooksRoot + "/acr.json"
	runtimePath = hooksRoot + "/" + adapter.HookTranslatorBasename
)

var nativeEvents = map[manifest.HookEvent]string{
	manifest.HookPreToolUse:       "PreToolUse",
	manifest.HookSessionStart:     "SessionStart",
	manifest.HookUserPromptSubmit: "UserPromptSubmit",
	manifest.HookSessionEnd:       "SessionEnd",
	manifest.HookPostToolUse:      "PostToolUse",
	manifest.HookStop:             "Stop",
}

// SupportsHookEvent reports whether Grok projects the event in a supported checkout.
func SupportsHookEvent(event manifest.HookEvent) bool {
	return nativeEvents[event] != ""
}

type hookProjection struct {
	pkg     adapter.Package
	owner   adapter.OwnerRef
	target  string
	matcher string
	args    []string
}

func (candidate Adapter) hooks(packages []adapter.Package) ([]hookProjection, error) {
	if candidate.GitPrefix == nil {
		return nil, nil
	}
	var result []hookProjection
	for _, pkg := range adapter.SortedPackages(packages) {
		for _, hook := range adapter.SortedHooks(pkg.Manifest.Artifacts.Hooks) {
			if !SupportsHookEvent(hook.Event) || adapter.IsBuiltinFreshnessHook(pkg.Source, hook.ID, hook.Path) {
				continue
			}
			name, err := adapter.NativeArtifactName(pkg.Source, hook.ID)
			if err != nil {
				return nil, err
			}
			for i, arg := range hook.Args {
				if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
					return nil, diagnostic.WithAdvice(fmt.Errorf("Grok hook %q from %s: args[%d] must be valid UTF-8 without NUL", hook.ID, pkg.Source, i), "edit args in agent-plugin.yaml")
				}
			}
			if !utf8.ValidString(*candidate.GitPrefix) || !utf8.ValidString(hook.Path) {
				return nil, diagnostic.WithAdvice(fmt.Errorf("Grok hook %q requires UTF-8 project and hook paths", hook.ID), "rename the invalid path and retry")
			}
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: hook.ID, SourcePath: hook.Path, Kind: adapter.ArtifactHook, Event: hook.Event}
			result = append(result, hookProjection{
				pkg: pkg, owner: owner, target: path.Join(hooksRoot, name, adapter.SourceBasename(hook.Path)),
				matcher: adapter.HookToolMatcher(adapterID, hook.Tool), args: hook.Args,
			})
		}
	}
	return result, nil
}

func (candidate Adapter) planHooks(plan *adapter.NativePlan, packages []adapter.Package) error {
	hooks, err := candidate.hooks(packages)
	if err != nil || len(hooks) == 0 {
		return err
	}
	for _, hook := range hooks {
		plan.Items = append(plan.Items,
			adapter.PlanItem{Owner: hook.owner, Target: hook.target, Mode: 0o755, Kind: adapter.OutputGeneratedFile},
			adapter.PlanItem{Owner: hook.owner, Target: HooksConfig, Mode: 0o644, Kind: adapter.OutputConfigMerge})
	}
	plan.Items = append(plan.Items, adapter.PlanItem{Owner: adapter.HookTranslatorOwner, Target: runtimePath, Mode: 0o755, Kind: adapter.OutputGeneratedFile})
	return nil
}

type commandHook struct {
	Type       string `json:"type"`
	Command    string `json:"command"`
	Timeout    int    `json:"timeout"`
	FailClosed bool   `json:"failClosed,omitempty"`
}

type matcherGroup struct {
	Matcher string        `json:"matcher,omitempty"`
	Hooks   []commandHook `json:"hooks"`
}

func (hook hookProjection) command(prefix string) commandHook {
	event := hook.owner.Event
	failed := adapter.HookFailureCommand(adapterID, event, fmt.Sprintf("ACR hook %s (%s): invalid GROK_WORKSPACE_ROOT or missing ACR project; launch Grok from the trusted Git checkout after running acr realize.", hook.target, event))
	unsafeRuntime := adapter.HookFailureCommand(adapterID, event, fmt.Sprintf("ACR hook %s (%s): translator failed path confinement; restore the real .grok/hooks directory and run acr realize before retrying.", hook.target, event))
	// Stay at the realized Git-relative project, not a symlink redirect.
	// A sentinel keeps trailing newlines in the physical paths from pwd.
	project := strings.TrimSuffix(prefix, "/")
	expected := `"$acr_workspace"`
	if project != "" {
		expected = `"${acr_workspace%/}/"` + adapter.SingleQuote(project)
	}
	script := "set -euo pipefail\n" +
		"case \"${GROK_WORKSPACE_ROOT-}\" in\n/*) ;;\n*)\n" + failed + "\n;;\nesac\n" +
		"if ! CDPATH= cd -P -- \"$GROK_WORKSPACE_ROOT\" || [ -L .git ] || { [ ! -d .git ] && [ ! -f .git ]; } ||\n" +
		"   ! acr_workspace=$(pwd -P && printf '.'); then\n" + failed + "\nfi\n" +
		"acr_workspace=${acr_workspace%$'\\n.'}\n" +
		"if ! CDPATH= cd -P -- " + adapter.SingleQuote("./"+project) + " || ! acr_project=$(pwd -P && printf '.') ||\n" +
		"   [ \"${acr_project%$'\\n.'}\" != " + expected + " ] || [ -L agents.yaml ] || [ ! -f agents.yaml ]; then\n" + failed + "\nfi\n" +
		// Python opens the runtime before the translator can validate anything.
		// Refuse symlinks at every component of this project-relative path.
		"if [ -L .grok ] || [ -L " + hooksRoot + " ] || [ -L " + runtimePath + " ]; then\n" + unsafeRuntime + "\nfi\n" +
		adapter.TranslatedHookCommand(runtimePath, adapterID, event, hook.target, hook.args)
	return commandHook{
		Type:       "command",
		Command:    "/bin/bash -c " + adapter.SingleQuote(script),
		Timeout:    adapter.HookTimeoutSeconds(adapterID, event),
		FailClosed: event == manifest.HookPreToolUse || event == manifest.HookUserPromptSubmit,
	}
}

func (candidate Adapter) renderHooks(packages []adapter.Package) ([]adapter.Output, error) {
	hooks, err := candidate.hooks(packages)
	if err != nil || len(hooks) == 0 {
		return nil, err
	}
	config := &adapter.ConfigMerge{Format: adapter.ConfigJSON}
	var outputs []adapter.Output
	for _, hook := range hooks {
		file, err := adapter.ReadPackageFile(hook.pkg, hook.owner.SourcePath)
		if err != nil {
			return nil, fmt.Errorf("read Grok hook %q from %s: %w", hook.owner.ArtifactID, hook.pkg.Source, err)
		}
		event := nativeEvents[hook.owner.Event]
		value, err := json.Marshal(matcherGroup{Matcher: hook.matcher, Hooks: []commandHook{hook.command(*candidate.GitPrefix)}})
		if err != nil {
			return nil, fmt.Errorf("encode Grok hook %q: %w", hook.owner.ArtifactID, err)
		}
		config.Entries = append(config.Entries, adapter.ConfigEntry{
			Owner: hook.owner, Container: []string{"hooks", event}, Kind: adapter.ConfigElement,
			Key: adapter.CanonicalConfigOwnerKey(hook.owner, adapterID, HooksConfig, event), EncodedValue: value,
		})
		outputs = append(outputs, adapter.GeneratedOutput(hook.target, 0o755, hook.owner, file.Content))
	}
	return append(outputs, adapter.GeneratedOutput(runtimePath, 0o755, adapter.HookTranslatorOwner, adapter.GrokHookTranslator()),
		adapter.Output{Target: HooksConfig, Kind: adapter.OutputConfigMerge, Mode: 0o644, Config: config}), nil
}

func (candidate Adapter) validateHooks(request adapter.ValidateRequest) error {
	if err := adapter.UniquePlanOwnerKeys(request.Plan, HooksConfig, func(owner adapter.OwnerRef) (string, bool) {
		event, ok := nativeEvents[owner.Event]
		return event, ok
	}); err != nil {
		return err
	}
	hooks, err := candidate.hooks(request.Packages)
	if err != nil || len(hooks) == 0 {
		return err
	}
	file, ok := adapter.CandidateByPath(request.Files, HooksConfig)
	if !ok {
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "%s is missing", HooksConfig)
	}
	if err := adapter.ValidateUniqueJSONMembers(file.Content); err != nil {
		return fmt.Errorf("%s: %w", HooksConfig, err)
	}
	var document struct {
		Hooks map[string][]matcherGroup `json:"hooks"`
	}
	if err := json.Unmarshal(file.Content, &document); err != nil {
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "decode %s: %v", HooksConfig, err)
	}
	for _, hook := range hooks {
		event := nativeEvents[hook.owner.Event]
		want := hook.command(*candidate.GitPrefix)
		matches := 0
		for actualEvent, groups := range document.Hooks {
			for _, group := range groups {
				for _, command := range group.Hooks {
					if command.Command != want.Command {
						continue
					}
					if actualEvent != event || command != want || group.Matcher != hook.matcher {
						return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has an invalid Grok command handler", hook.owner.ArtifactID)
					}
					matches++
				}
			}
		}
		if matches == 0 {
			return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has no matching Grok command handler", hook.owner.ArtifactID)
		}
		if matches > 1 {
			return adapter.NativeError(adapter.CodeDuplicateConfigEntry, "hook %q command handler occurs more than once", hook.owner.ArtifactID)
		}
	}
	return nil
}
