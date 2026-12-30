package adapter

import (
	"encoding/json"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// OwnJSONHookVersion preserves a user-owned schema field while continuing
// to manage a version field already recorded in the ledger.
func OwnJSONHookVersion(project Snapshot, previous realize.Ledger, adapterID, hooksPath string, owner OwnerRef) (bool, error) {
	document, err := ReadHookObject(project, hooksPath)
	if err != nil {
		return false, err
	}
	_, exists := document["version"]
	return !exists || jsonHookVersionOwned(previous, adapterID, hooksPath, owner), nil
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

// ReadHookObject reads an optional JSON hook configuration before planning its entries.
func ReadHookObject(project Snapshot, path string) (map[string]json.RawMessage, error) {
	file, exists, err := readOptional(liveConfigSnapshot(project), path)
	if err != nil || !exists {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(file.Content, &fields); err != nil {
		return nil, BlockedOutputs{path: "invalid JSON hook config: " + err.Error()}
	}
	if err := ValidateUniqueJSONMembers(file.Content); err != nil {
		return nil, BlockedFile(path, err)
	}
	return fields, nil
}

// Config parsers must see a blocked entry even when generated-file comparison treats it as absent.
func liveConfigSnapshot(project Snapshot) Snapshot {
	if comparison, ok := project.(projectionSnapshot); ok {
		return comparison.Snapshot
	}
	return project
}
