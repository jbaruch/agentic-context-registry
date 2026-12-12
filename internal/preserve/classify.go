package preserve

import (
	"bytes"
	"fmt"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const CodeOwnershipConflict = "ownership_conflict"

func classifyTarget(target adapter.SharedTarget, unmanaged [][]byte) (realize.Ownership, bool, error) {
	hasUnmanaged := nonEmptyFragments(unmanaged)
	if target.Observed == nil {
		if target.Previous != nil {
			return "", false, conflict(CodeOwnershipConflict, target.Path, "ledger-owned target is missing")
		}
		return realize.OwnershipGenerated, false, nil
	}
	if target.Previous == nil {
		if len(target.Observed.Content) == 0 {
			return "", false, conflict(CodeOwnershipConflict, target.Path, "existing zero-byte target cannot provide a preservation proof")
		}
		return realize.OwnershipShared, false, nil
	}
	switch target.Previous.Ownership {
	case realize.OwnershipGenerated:
		if hasUnmanaged {
			return realize.OwnershipShared, true, nil
		}
		return realize.OwnershipGenerated, false, nil
	case realize.OwnershipShared:
		if target.ExplicitDemotion {
			if hasUnmanaged {
				return "", false, conflict(CodeOwnershipConflict, target.Path, "explicit demotion requires zero unmanaged bytes or entries")
			}
			return realize.OwnershipGenerated, false, nil
		}
		return realize.OwnershipShared, false, nil
	default:
		return "", false, fmt.Errorf("%s: %s: unsupported previous ownership %q", CodeOwnershipConflict, target.Path, target.Previous.Ownership)
	}
}

func nonEmptyFragments(fragments [][]byte) bool {
	for _, fragment := range fragments {
		if len(fragment) != 0 {
			return true
		}
	}
	return false
}

// whollyGenerated reports whether an existing target with no ledger holds
// exactly what ACR renders for the same contributions into a missing file.
// That is a generated file whose ledger was lost, so it is generated-only, not
// shared. The comparison is against a full render because the unmanaged
// fragments of a preservation proof need not list every unowned construct.
func whollyGenerated(target adapter.SharedTarget, render func(adapter.SharedTarget) (adapter.SharedCompilation, error)) bool {
	if target.Previous != nil || target.Observed == nil {
		return false
	}
	fresh, err := render(adapter.SharedTarget{Path: target.Path})
	return err == nil && fresh.Candidate != nil && bytes.Equal(fresh.Candidate.Content, target.Observed.Content)
}
