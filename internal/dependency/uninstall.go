package dependency

import (
	"fmt"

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

// RecoverRealization records verified ownership alongside resolved versions.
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
