package dependency

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// NotDeclaredError reports a SOURCE argument naming a dependency that
// agents.yaml does not declare. An undeclared source is an invalid argument,
// so callers map it to a usage refusal rather than an operational failure.
type NotDeclaredError struct {
	Source string
}

// Error names the command that lists what is declared.
func (err *NotDeclaredError) Error() string       { return err.message(false) }
func (err *NotDeclaredError) TextMessage() string { return err.message(true) }
func (err *NotDeclaredError) message(human bool) string {
	const format = "dependency %s is not declared\nrun 'acr list' to see the declared dependencies"
	return diagnostic.Messagef(human, format, err.Source)
}

// PruneDependency removes one declaration, its rollback hold, its lock row, and
// that row's hold from state, returning the pruned state and the lock row it
// dropped. It performs no I/O and mutates nothing the caller passed in: the
// caller writes the result through the ordinary two-file transaction, where a
// half-prune cannot land because an orphaned lock row fails validation.
func PruneDependency(state State, source string) (State, *LockedDependency, error) {
	if _, err := SourceScheme(source); err != nil {
		return State{}, nil, err
	}
	index, declared := findDeclaration(state.Project.Dependencies, source)
	if !declared {
		return State{}, nil, &NotDeclaredError{Source: source}
	}
	pruned := cloneState(state)
	pruned.Project.Dependencies = append(pruned.Project.Dependencies[:index], pruned.Project.Dependencies[index+1:]...)
	var removed *LockedDependency
	if lockIndex, locked := findLock(pruned.Lock.Dependencies, source); locked {
		row := pruned.Lock.Dependencies[lockIndex]
		removed = &row
		pruned.Lock.Dependencies = append(pruned.Lock.Dependencies[:lockIndex], pruned.Lock.Dependencies[lockIndex+1:]...)
	}
	if err := validateState(pruned.Project, pruned.Lock); err != nil {
		return State{}, nil, diagnostic.WithAdvice(fmt.Errorf("pruning %s leaves invalid dependency state: %w", source, err), fmt.Sprintf("run 'acr install' to regenerate %s", LockFilename))
	}
	return pruned, removed, nil
}

// RecoverRealization stamps a reconstructed lock for the ownership it must
// carry, even when the receipt could not supply any package version rows.
func (lock *Lockfile) RecoverRealization(ledger realize.Ledger) error {
	encoded, err := realize.EncodeLedger(ledger)
	if err != nil {
		return err
	}
	lock.Realization = encoded
	lock.RealizationHash = ""
	lock.SchemaVersion, _ = requiredLockSchema(*lock, ledger.SchemaVersion)
	return nil
}

// RecoverIndexedLock validates the indexed lock against the live declarations
// without restoring it to the worktree.
func RecoverIndexedLock(ctx context.Context, root *os.Root, project Project) (State, error) {
	// Size and read the same immutable blob even if the index changes.
	oid, err := realize.RunInspectionGit(ctx, root.Name(), "identify indexed lock", "rev-parse", "--verify", ":./"+LockFilename)
	if err != nil {
		return State{}, err
	}
	object := strings.TrimSpace(string(oid))
	size, err := realize.RunInspectionGit(ctx, root.Name(), "size indexed lock", "cat-file", "-s", object)
	if err != nil {
		return State{}, err
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(size)), 10, 64)
	if err != nil {
		return State{}, err
	}
	if n > maxStateFileBytes {
		return State{}, fmt.Errorf("indexed lock exceeds 8 MiB")
	}
	data, err := realize.RunInspectionGit(ctx, root.Name(), "read indexed lock", "cat-file", "blob", object)
	if err != nil {
		return State{}, err
	}
	if err := realize.VerifyProjectRoot(root); err != nil {
		return State{}, err
	}

	var lock Lockfile
	if err := yaml.Unmarshal(data, &lock); err != nil {
		return State{}, err
	}
	if err := validateState(project, lock); err != nil {
		return State{}, err
	}
	if err := migrateState(&project, &lock); err != nil {
		return State{}, err
	}
	sortState(&project, &lock)
	return State{Project: project, Lock: lock}, nil
}
