package codex

import (
	"context"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func (Adapter) Validate(_ context.Context, request adapter.ValidateRequest) error {
	if err := adapter.ValidateFileProjection(request, ".codex/skills"); err != nil {
		return err
	}
	if err := adapter.UniquePlanOwnerKeys(request.Plan, configPath, func(owner adapter.OwnerRef) (string, bool) {
		return nativeEvent(owner.Event)
	}); err != nil {
		return err
	}
	owners := adapter.PlannedConfigMergeOwners(request.Plan, configPath)
	if len(owners) == 0 {
		return nil
	}
	file, ok := adapter.CandidateByPath(request.Files, configPath)
	if !ok {
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "%s is missing", configPath)
	}
	var document codexDocument
	if err := adapter.DecodeTOML(file.Content, &document); err != nil {
		if adapter.IsTOMLDuplicateDefinition(file.Content, err) {
			return adapter.NativeError(adapter.CodeDuplicateConfigEntry, "decode %s: %v", configPath, err)
		}
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "decode %s: %v", configPath, err)
	}
	for _, owner := range owners {
		wantEvent, _ := nativeEvent(owner.Event)
		name, err := adapter.NativeArtifactName(owner.Source, owner.ArtifactID)
		if err != nil {
			return err
		}
		target := strings.Join([]string{".codex/hooks", name, adapter.SourceBasename(owner.SourcePath)}, "/")
		planned := adapter.PlannedHook(request, owner)
		args := planned.Args
		wantCommand := codexHookCommand(owner.Event, target, args)
		wantWindowsCommand := ""
		for _, pkg := range request.Packages {
			if pkg.Source == owner.Source && manifest.SupportsWindowsCodexHook(pkg.Manifest, owner.Event, owner.SourcePath) {
				wantWindowsCommand = windowsHookCommand(target, args, adapter.HookTimeoutSeconds(adapterID, owner.Event))
				break
			}
		}
		matches := 0
		for event, groups := range document.Hooks {
			for _, group := range groups {
				for _, hook := range group.Hooks {
					if hook.Command != wantCommand {
						continue
					}
					matches++
					if event != wantEvent {
						return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q uses native event %q, want %q", owner.ArtifactID, event, wantEvent)
					}
					if hook.Type != "command" || group.Matcher != adapter.HookToolMatcher(adapterID, planned.Tool) {
						return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has an invalid Codex command handler shape", owner.ArtifactID)
					}
					if hook.CommandWindows != wantWindowsCommand {
						return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has an invalid Windows command override", owner.ArtifactID)
					}
					if hook.Timeout != adapter.HookTimeoutSeconds(adapterID, owner.Event) {
						return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has an invalid timeout", owner.ArtifactID)
					}
				}
			}
		}
		if matches == 0 {
			return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has no matching Codex command handler", owner.ArtifactID)
		}
		if matches > 1 {
			return adapter.NativeError(adapter.CodeDuplicateConfigEntry, "hook %q command handler occurs more than once", owner.ArtifactID)
		}
	}
	return nil
}

type codexDocument struct {
	Hooks map[string][]codexMatcherGroup `toml:"hooks"`
}

type codexMatcherGroup struct {
	Matcher string             `toml:"matcher"`
	Hooks   []codexCommandHook `toml:"hooks"`
}

type codexCommandHook struct {
	Type           string `toml:"type"`
	Command        string `toml:"command"`
	CommandWindows string `toml:"command_windows"`
	Timeout        int    `toml:"timeout"`
}
