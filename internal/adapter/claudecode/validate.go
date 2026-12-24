package claudecode

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
)

func (candidate Adapter) Validate(_ context.Context, request adapter.ValidateRequest) error {
	if err := adapter.ValidateFileProjection(request, ".claude/skills"); err != nil {
		return err
	}
	if err := adapter.UniquePlanOwnerKeys(request.Plan, settingsPath, func(owner adapter.OwnerRef) (string, bool) {
		return nativeEvent(owner.Event)
	}); err != nil {
		return err
	}
	owners := adapter.PlannedConfigMergeOwners(request.Plan, settingsPath)
	if len(owners) == 0 {
		return nil
	}
	file, ok := adapter.CandidateByPath(request.Files, settingsPath)
	if !ok {
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "%s is missing", settingsPath)
	}
	if err := adapter.ValidateUniqueJSONMembers(file.Content); err != nil {
		return fmt.Errorf("%s: %w", settingsPath, err)
	}
	var document struct {
		Hooks map[string][]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(file.Content, &document); err != nil {
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "decode %s: %v", settingsPath, err)
	}
	for _, owner := range owners {
		wantEvent, _ := nativeEvent(owner.Event)
		name, err := adapter.NativeArtifactName(owner.Source, owner.ArtifactID)
		if err != nil {
			return err
		}
		planned := adapter.PlannedHook(request, owner)
		want := claudeCommandHook{Type: "command", Command: candidate.projectCommand(owner, strings.Join([]string{".claude/hooks", name, adapter.SourceBasename(owner.SourcePath)}, "/"), planned.Args)}
		matches := 0
		for event, groups := range document.Hooks {
			for _, rawGroup := range groups {
				var group struct {
					Matcher string `json:"matcher"`
					Hooks   []struct {
						claudeCommandHook
						Args json.RawMessage `json:"args"`
					} `json:"hooks"`
				}
				if err := json.Unmarshal(rawGroup, &group); err != nil {
					continue
				}
				for _, hook := range group.Hooks {
					if hook.Command != want.Command {
						continue
					}
					matches++
					if event != wantEvent {
						return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q uses native event %q, want %q", owner.ArtifactID, event, wantEvent)
					}
					if hook.Type != "command" || hook.Args != nil || group.Matcher != adapter.HookToolMatcher(adapterID, planned.Tool) {
						return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has an invalid Claude command handler shape", owner.ArtifactID)
					}
				}
			}
		}
		if matches == 0 {
			return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has no matching Claude command handler", owner.ArtifactID)
		}
		if matches > 1 {
			return adapter.NativeError(adapter.CodeDuplicateConfigEntry, "hook %q command handler occurs more than once", owner.ArtifactID)
		}
	}
	return nil
}
