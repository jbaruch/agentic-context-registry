package adapter

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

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
		// Let compilation compare invalid JSON against the proposed config.
		if _, comparing := project.(projectionSnapshot); comparing && !json.Valid(file.Content) {
			return true, nil
		}
		return false, fmt.Errorf("%s: %w", hooksPath, err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(file.Content, &document); err != nil {
		return false, NativeError(CodeInvalidNativeEvent, "decode %s: %v", hooksPath, err)
	}
	_, exists := document["version"]
	return !exists, nil
}
