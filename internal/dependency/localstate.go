package dependency

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func stateChanged(path string) error {
	return fmt.Errorf("project dependency state changed concurrently at %s; retry against current state", path)
}

func matchesStateFile(expected realize.StateFile, current fileSnapshot) bool {
	return current.exists == expected.BeforeExists && uint32(current.mode.Perm()) == expected.BeforeMode &&
		bytes.Equal(current.contents, expected.BeforeContent)
}

// CheckRootStateFiles compares the pair with exact images from a previous
// read or write. Callers hold the project claim when this gates a mutation.
func CheckRootStateFiles(project *os.Root, expected []realize.StateFile) error {
	if _, err := validateStateDirectory(project); err != nil {
		return err
	}
	for _, file := range expected {
		current, err := snapshotFile(project, file.Path)
		if err != nil {
			return err
		}
		if !matchesStateFile(file, current) {
			return stateChanged(file.Path)
		}
	}
	return nil
}

func checkClaimedState(project *os.Root, before []realize.StateFile) (err error) {
	release, err := realize.ClaimRootStateMutation(project)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	return CheckRootStateFiles(project, before)
}

func prepareStateWrites(before []realize.StateFile, state State) ([]realize.StateFile, error) {
	projectData, lockData, err := MarshalState(state)
	if err != nil {
		return nil, err
	}
	files := append([]realize.StateFile(nil), before...)
	files[0].Content, files[0].Mode = projectData, 0o644
	files[1].Content, files[1].Mode = lockData, 0o644
	return files, nil
}

// PublishedStateFiles turns the exact images a write published into
// preconditions for a later compensation.
func PublishedStateFiles(writes []realize.StateFile) []realize.StateFile {
	images := make([]realize.StateFile, len(writes))
	for i, file := range writes {
		images[i] = realize.StateFile{Path: file.Path, BeforeExists: true, BeforeContent: file.Content, BeforeMode: file.Mode}
	}
	return images
}

// WriteRootStateFrom commits an ordinary state write only if the opened
// checkout still has the pair that informed the write. A disjoint journal is
// left to its owner. The returned images bind any subsequent compensation.
func WriteRootStateFrom(project *os.Root, before []realize.StateFile, state State) (_ []realize.StateFile, err error) {
	return writeClaimedStateFrom(project, before, state, func() (func() error, error) {
		return realize.ClaimRootStateMutation(project)
	})
}

// WriteClaimedRootStateFrom compares the exact state images and refuses even
// a disjoint pending journal. Use it when a state write belongs to a vendor
// transition rather than a standalone state-only operation.
func WriteClaimedRootStateFrom(project *realize.ProjectClaim, before []realize.StateFile, state State) ([]realize.StateFile, error) {
	return writeClaimedStateFrom(project.Root(), before, state, project.ClaimStateMutation)
}

func writeClaimedStateFrom(project *os.Root, before []realize.StateFile, state State, claim func() (func() error, error)) (_ []realize.StateFile, err error) {
	files, err := prepareStateWrites(before, state)
	if err != nil {
		return nil, err
	}
	release, err := claim()
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, release()) }()
	if err := writeRootStateWith(project, files[0].Content, files[1].Content, before, writeStateFile); err != nil {
		return nil, err
	}
	return PublishedStateFiles(files), nil
}

func stateFileEdits(before []realize.StateFile, state State) ([]realize.FileTransactionEdit, error) {
	files, err := prepareStateWrites(before, state)
	if err != nil {
		return nil, err
	}
	edits := make([]realize.FileTransactionEdit, len(files))
	for i, file := range files {
		edits[i] = realize.FileTransactionEdit{
			Path: file.Path, Operation: "splice", Before: file.BeforeContent, BeforeMode: file.BeforeMode,
			BeforeAbsent: !file.BeforeExists, After: file.Content, AfterMode: file.Mode,
		}
	}
	return edits, nil
}

func writeExpectedLocalState(ctx context.Context, project *os.Root, before []realize.StateFile, state State) error {
	edits, err := stateFileEdits(before, state)
	if err != nil {
		return err
	}
	if err := realize.ApplyRootFileTransaction(ctx, project, edits); err != nil {
		var conflict *realize.FileTransactionConflictError
		if errors.As(err, &conflict) {
			return errors.Join(stateChanged(conflict.Path), err)
		}
		return fmt.Errorf("write local dependency state: %w", err)
	}
	return nil
}
