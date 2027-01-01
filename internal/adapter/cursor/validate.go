package cursor

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func (candidate Adapter) Validate(_ context.Context, request adapter.ValidateRequest) error {
	if err := adapter.ValidateFileProjection(request, ".cursor/skills"); err != nil {
		return err
	}
	hookPlan := request.Plan
	hookPlan.Items = hookConfigItems(request.Plan)
	if err := adapter.UniquePlanOwnerKeys(hookPlan, hooksPath, func(owner adapter.OwnerRef) (string, bool) {
		return nativeEvent(owner.Event)
	}); err != nil {
		return err
	}
	owners := plannedHookOwners(hookPlan)
	if len(owners) == 0 {
		return nil
	}
	file, ok := adapter.CandidateByPath(request.Files, hooksPath)
	if !ok {
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "%s is missing", hooksPath)
	}
	if err := adapter.ValidateUniqueJSONMembers(file.Content); err != nil {
		return fmt.Errorf("%s: %w", hooksPath, err)
	}
	var document struct {
		Version json.RawMessage                         `json:"version"`
		Hooks   map[string][]map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(file.Content, &document); err != nil {
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "decode %s: %v", hooksPath, err)
	}
	var version int
	if len(document.Version) == 0 || json.Unmarshal(document.Version, &version) != nil || version != 1 {
		return adapter.NativeError(adapter.CodeInvalidNativeEvent, "%s requires root version 1", hooksPath)
	}
	for _, owner := range owners {
		wantEvent, _ := nativeEvent(owner.Event)
		name, err := adapter.NativeArtifactName(owner.Source, owner.ArtifactID)
		if err != nil {
			return err
		}
		target := strings.Join([]string{".cursor/hooks", name, adapter.SourceBasename(owner.SourcePath)}, "/")
		planned := adapter.PlannedHook(request, owner)
		wantCommand := candidate.HookCommand(owner, target, planned.Args)
		matches := 0
		for event, hooks := range document.Hooks {
			for _, rawHook := range hooks {
				commandRaw, exists := rawHook["command"]
				if !exists {
					continue
				}
				var command string
				if json.Unmarshal(commandRaw, &command) != nil || command != wantCommand {
					continue
				}
				matches++
				if event != wantEvent {
					return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q uses native event %q, want %q", owner.ArtifactID, event, wantEvent)
				}
				wantFields := 2
				if string(rawHook["timeout"]) != fmt.Sprint(adapter.HookTimeoutSeconds(adapterID, owner.Event)) {
					return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has an invalid timeout", owner.ArtifactID)
				}
				if owner.Event == manifest.HookPreToolUse || owner.Event == manifest.HookUserPromptSubmit {
					wantFields = 3
					if string(rawHook["failClosed"]) != "true" {
						return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q requires failClosed", owner.ArtifactID)
					}
				}
				if matcher := adapter.HookToolMatcher(adapterID, planned.Tool); matcher != "" {
					wantFields++
					if string(rawHook["matcher"]) != `"`+matcher+`"` {
						return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q requires matcher %q", owner.ArtifactID, matcher)
					}
				}
				if len(rawHook) != wantFields {
					return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has an invalid Cursor command handler shape", owner.ArtifactID)
				}
			}
		}
		if matches == 0 {
			return adapter.NativeError(adapter.CodeInvalidNativeEvent, "hook %q has no matching Cursor command handler", owner.ArtifactID)
		}
		if matches > 1 {
			return adapter.NativeError(adapter.CodeDuplicateConfigEntry, "hook %q command handler occurs more than once", owner.ArtifactID)
		}
	}
	return nil
}

func hookConfigItems(plan adapter.NativePlan) []adapter.PlanItem {
	var result []adapter.PlanItem
	for _, item := range plan.Items {
		if item.Target == hooksPath && item.Kind == adapter.OutputConfigMerge && item.Owner.Event != "" {
			result = append(result, item)
		}
	}
	return result
}

func plannedHookOwners(plan adapter.NativePlan) []adapter.OwnerRef {
	result := make([]adapter.OwnerRef, 0, len(plan.Items))
	for _, item := range plan.Items {
		result = append(result, item.Owner)
	}
	return result
}
