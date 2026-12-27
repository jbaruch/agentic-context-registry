package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// CursorHookVersionOwner owns the Cursor hook configuration version.
var CursorHookVersionOwner = OwnerRef{
	Source:     "github:jbaruch/agentic-context-registry",
	ArtifactID: "cursor-hooks-schema",
	SourcePath: "internal/adapter/cursor/render.go",
	Kind:       ArtifactHook,
}

// CopilotHookVersionOwner owns the Copilot hook configuration version.
var CopilotHookVersionOwner = OwnerRef{
	Source: HookTranslatorOwner.Source, ArtifactID: "copilot-hook-config-version",
	SourcePath: HookTranslatorOwner.SourcePath, Kind: ArtifactHook,
}

// IsHookVersionEntry identifies a version field contributed by its adapter.
func IsHookVersionEntry(entry realize.Entry) bool {
	var owner OwnerRef
	switch entry.Adapter {
	case "cursor":
		owner = CursorHookVersionOwner
	case "copilot":
		owner = CopilotHookVersionOwner
	default:
		return false
	}
	return entry.ArtifactKind == realize.ArtifactStructuredEntry && entry.Source == owner.Source &&
		entry.ArtifactID == owner.ArtifactID && entry.SourcePath == owner.SourcePath
}

// OwnJSONHookVersion preserves a user-owned schema field while continuing
// to manage a version field already recorded in the ledger.
func OwnJSONHookVersion(project Snapshot, previous realize.Ledger, adapterID, hooksPath string, owner OwnerRef) (bool, error) {
	absent, err := jsonHookVersionAbsent(project, hooksPath)
	if err != nil {
		return false, err
	}
	return absent || jsonHookVersionOwned(previous, adapterID, hooksPath, owner), nil
}

func jsonHookVersionOwned(previous realize.Ledger, adapterID, hooksPath string, versionOwner OwnerRef) bool {
	for _, target := range previous.Targets {
		if target.Path != hooksPath {
			continue
		}
		for _, entry := range target.Entries {
			if entry.Source == versionOwner.Source &&
				entry.ArtifactID == versionOwner.ArtifactID &&
				entry.SourcePath == versionOwner.SourcePath &&
				entry.ArtifactKind == realize.ArtifactStructuredEntry &&
				entry.Adapter == adapterID {
				return true
			}
		}
	}
	return false
}

func jsonHookVersionAbsent(project Snapshot, hooksPath string) (bool, error) {
	file, err := project.ReadFile(hooksPath)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if err := ValidateUniqueJSONMembers(file.Content); err != nil {
		return false, fmt.Errorf("%s: %w", hooksPath, err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(file.Content, &document); err != nil {
		return false, NativeError(CodeInvalidNativeEvent, "decode %s: %v", hooksPath, err)
	}
	_, exists := document["version"]
	return !exists, nil
}
