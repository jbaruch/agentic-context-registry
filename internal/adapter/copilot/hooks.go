package copilot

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
	hooksRoot = ".github/hooks"
	// HooksConfig is the Copilot hook file managed by ACR.
	HooksConfig = hooksRoot + "/acr.json"
	runtimePath = hooksRoot + "/" + adapter.HookTranslatorBasename
)

var nativeEvents = map[manifest.HookEvent]string{
	manifest.HookSessionStart:     "sessionStart",
	manifest.HookSessionEnd:       "sessionEnd",
	manifest.HookUserPromptSubmit: "userPromptSubmitted",
	manifest.HookPreToolUse:       "preToolUse",
	manifest.HookPostToolUse:      "postToolUse",
	manifest.HookStop:             "agentStop",
}

var versionOwner = adapter.OwnerRef{
	Source: adapter.HookTranslatorOwner.Source, ArtifactID: "copilot-hook-config-version",
	SourcePath: adapter.HookTranslatorOwner.SourcePath, Kind: adapter.ArtifactHook,
}

type commandHook struct {
	Matcher string `json:"matcher,omitempty"`
	Type    string `json:"type"`
	Bash    string `json:"bash"`
	Cwd     string `json:"cwd"`
	Timeout int    `json:"timeoutSec"`
}

func (candidate Adapter) renderHooks(packages []adapter.Package) ([]adapter.Output, error) {
	if !candidate.GitRoot {
		return nil, nil
	}
	var outputs []adapter.Output
	config := &adapter.ConfigMerge{Format: adapter.ConfigJSON}
	for _, pkg := range adapter.SortedPackages(packages) {
		for _, hook := range adapter.SortedHooks(pkg.Manifest.Artifacts.Hooks) {
			event := nativeEvents[hook.Event]
			if event == "" || adapter.IsBuiltinFreshnessHook(pkg.Source, hook.ID, hook.Path) {
				continue
			}
			name, err := adapter.NativeArtifactName(pkg.Source, hook.ID)
			if err != nil {
				return nil, err
			}
			for i, arg := range hook.Args {
				if !utf8.ValidString(arg) || strings.ContainsRune(arg, 0) {
					return nil, diagnostic.WithAdvice(fmt.Errorf("Copilot hook %q from %s: args[%d] must be valid UTF-8 without NUL", hook.ID, pkg.Source, i), "edit args in agent-plugin.yaml")
				}
			}
			target := path.Join(hooksRoot, name, adapter.SourceBasename(hook.Path))
			if !utf8.ValidString(target) {
				return nil, diagnostic.WithAdvice(fmt.Errorf("Copilot hook %q requires a UTF-8 path", hook.ID), "rename the hook and retry")
			}
			file, err := adapter.ReadPackageFile(pkg, hook.Path)
			if err != nil {
				return nil, fmt.Errorf("read Copilot hook %q from %s: %w", hook.ID, pkg.Source, err)
			}
			owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: hook.ID, SourcePath: hook.Path, Kind: adapter.ArtifactHook, Event: hook.Event}
			failure := adapter.HookFailureCommand(adapterID, hook.Event, "ACR Copilot hook: expected the realized Git root and a regular translator. Restore .github/hooks and run acr realize.")
			script := "set -euo pipefail\n" +
				"if [ -L .git ] || { [ ! -d .git ] && [ ! -f .git ]; } || [ -L agents.yaml ] || [ ! -f agents.yaml ] ||\n" +
				"   [ -L .github ] || [ -L " + hooksRoot + " ] || [ -L " + runtimePath + " ]; then\n" + failure + "\nfi\n" +
				adapter.TranslatedHookCommand(runtimePath, adapterID, hook.Event, target, hook.Args)
			value, err := json.Marshal(commandHook{Matcher: adapter.HookToolMatcher(adapterID, hook.Tool), Type: "command", Bash: script, Cwd: ".", Timeout: adapter.HookTimeoutSeconds(adapterID, hook.Event)})
			if err != nil {
				return nil, fmt.Errorf("encode Copilot hook %q: %w", hook.ID, err)
			}
			config.Entries = append(config.Entries, adapter.ConfigEntry{
				Owner: owner, Container: []string{"hooks", event}, Kind: adapter.ConfigElement,
				Key: adapter.CanonicalConfigOwnerKey(owner, adapterID, HooksConfig, event), EncodedValue: value,
			})
			outputs = append(outputs, adapter.GeneratedOutput(target, 0o755, owner, file.Content))
		}
	}
	if len(outputs) == 0 {
		return nil, nil
	}
	return append(outputs, adapter.GeneratedOutput(runtimePath, 0o755, adapter.HookTranslatorOwner, adapter.CopilotHookTranslator()),
		adapter.Output{Target: HooksConfig, Mode: 0o644, Kind: adapter.OutputConfigMerge, Config: config}), nil
}

func (candidate Adapter) validateHooks(request adapter.ValidateRequest) error {
	outputs, err := candidate.renderHooks(request.Packages)
	if err != nil || len(outputs) == 0 {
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
		Version int                      `json:"version"`
		Hooks   map[string][]commandHook `json:"hooks"`
	}
	if err := json.Unmarshal(file.Content, &document); err != nil || document.Version != 1 {
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "%s must be a valid version 1 hook document", HooksConfig)
	}
	config := outputs[len(outputs)-1].Config
	for _, entry := range config.Entries {
		var want commandHook
		if err := json.Unmarshal(entry.EncodedValue, &want); err != nil {
			return err
		}
		matches := 0
		for event, commands := range document.Hooks {
			for _, command := range commands {
				if command.Bash != want.Bash {
					continue
				}
				if command != want || event != entry.Container[1] {
					return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has an invalid Copilot command handler", entry.Owner.ArtifactID)
				}
				matches++
			}
		}
		if matches == 0 {
			return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has no matching Copilot command handler", entry.Owner.ArtifactID)
		}
		if matches > 1 {
			return adapter.NativeError(adapter.CodeDuplicateConfigEntry, "hook %q command handler occurs more than once", entry.Owner.ArtifactID)
		}
	}
	return nil
}
