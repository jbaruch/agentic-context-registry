package realize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"io/fs"
	"os"
	"path"
	"reflect"
	"slices"
	"sort"
	"strings"
)

// Planner produces a deterministic, precondition-bound realization plan.
type Planner struct {
	git gitInspector
}

// NewPlanner constructs the production planner.
func NewPlanner() *Planner {
	return &Planner{git: commandGitInspector{}}
}

func newPlanner(git gitInspector) *Planner {
	return &Planner{git: git}
}

// Plan compares complete adapter intents with the ownership ledger and project.
// Intents are the complete desired target set; omitted generated-only targets are
// removed, while omitted shared targets conflict rather than risking user data.
//
// retained is variadic so every existing caller keeps compiling unchanged: omit
// it for the default (nothing retained), or pass exactly one ledger of targets
// owned outside this invocation — an --agent subset's omitted agents. A
// retained target is never planned, never removed, and never enters the next
// ledger; it participates only in the local Git-exclusion set, so scoping the
// ledger cannot un-exclude another agent's generated outputs. Passing more than
// one ledger is rejected before any planning, rather than silently discarding
// every ledger after the first.
func (planner *Planner) Plan(projectDirectory string, current Ledger, intents []Intent, retained ...Ledger) (Plan, error) {
	root, err := OpenProjectRoot(projectDirectory)
	if err != nil {
		return Plan{}, err
	}
	defer root.Close()
	return planner.plan(context.Background(), root, current, Ledger{}, intents, nil, retained...)
}

func (planner *Planner) plan(ctx context.Context, projectRoot *os.Root, current, applied Ledger, intents []Intent, exclusion *gitExclusionClaim, retained ...Ledger) (Plan, error) {
	current = canonicalLedger(current)
	if err := ValidateLedger(current); err != nil {
		return Plan{}, err
	}
	retainedLedger, err := resolveRetained(retained)
	if err != nil {
		return Plan{}, err
	}
	comparison, _, err := RootComparisonLedger(projectRoot, current, applied)
	if err != nil {
		return Plan{}, err
	}
	comparisonByPath := make(map[string]Target, len(comparison.Targets))
	for _, target := range comparison.Targets {
		comparisonByPath[target.Path] = target
	}

	intentByPath := make(map[string]Intent, len(intents))
	paths := make([]string, 0, len(intents)+len(current.Targets))
	for _, intent := range intents {
		if err := ValidateRealizationPath(intent.Path); err != nil {
			return Plan{}, fmt.Errorf("intent path: %w", err)
		}
		if intent.Owner != OwnerCoordinator || ValidateSharedSurfacePath(intent.Path) != nil {
			if err := ValidateTargetLocation(projectRoot, intent.Path); err != nil {
				return Plan{}, fmt.Errorf("intent path: %w", err)
			}
		}
		if _, exists := intentByPath[intent.Path]; exists {
			return Plan{}, diagnostic.WithAdvice(fmt.Errorf("adapter emitted target %q more than once", intent.Path), "combine its owned entries before planning")
		}
		intentByPath[intent.Path] = intent
		paths = append(paths, intent.Path)
	}
	currentByPath := make(map[string]Target, len(current.Targets))
	for _, target := range current.Targets {
		if target.Owner != OwnerCoordinator {
			if err := ValidateTargetLocation(projectRoot, target.Path); err != nil {
				return Plan{}, fmt.Errorf("ledger path: %w", err)
			}
		}
		currentByPath[target.Path] = target
		if _, exists := intentByPath[target.Path]; !exists {
			paths = append(paths, target.Path)
		}
	}
	retainedPaths := make([]string, 0, len(retainedLedger.Targets))
	for _, target := range retainedLedger.Targets {
		if target.Owner != OwnerCoordinator {
			if err := ValidateTargetLocation(projectRoot, target.Path); err != nil {
				return Plan{}, fmt.Errorf("retained ledger path: %w", err)
			}
		}
		if _, planned := intentByPath[target.Path]; planned {
			return Plan{}, diagnostic.WithAdvice(fmt.Errorf("retained target %q is also an adapter intent", target.Path), "scope the ledger before planning")
		}
		if _, owned := currentByPath[target.Path]; owned {
			return Plan{}, diagnostic.WithAdvice(fmt.Errorf("retained target %q is also in the compared ownership ledger", target.Path), "scope the ledger before planning")
		}
		retainedPaths = append(retainedPaths, target.Path)
	}
	sort.Strings(paths)
	inspected := paths
	if len(retainedPaths) != 0 {
		inspected = append(append([]string(nil), paths...), retainedPaths...)
		sort.Strings(inspected)
	}
	gitState, err := planner.git.Inspect(ctx, projectRoot, inspected)
	if err != nil {
		return Plan{}, err
	}

	plan := Plan{NextLedger: Ledger{SchemaVersion: CurrentLedgerSchemaVersion}}
	var indexed map[string]bool
	seen := make(map[string]struct{}, len(intents))
	for _, targetPath := range paths {
		if _, already := seen[targetPath]; already {
			continue
		}
		seen[targetPath] = struct{}{}
		intent, wanted := intentByPath[targetPath]
		previous, owned := currentByPath[targetPath]
		snapshot, err := snapshotFile(projectRoot, targetPath)
		if err != nil {
			return Plan{}, err
		}
		compared := comparisonByPath[targetPath]
		unmodified := snapshot.exists && snapshot.hash == compared.OutputHash && uint32(snapshot.mode.Perm()) == compared.Mode
		if owned && unmodified && (previous.OutputHash != compared.OutputHash || previous.Mode != compared.Mode) {
			if plan.receiptCompared == nil {
				plan.receiptCompared = make(map[string]bool)
			}
			plan.receiptCompared[targetPath] = true
		}
		if !wanted {
			planner.planOmitted(&plan, previous, snapshot, gitState.tracked[targetPath] && !retiredCopies(ctx)[targetPath], unmodified)
			continue
		}
		action := intent.Action
		if action == "" {
			action = ActionEnsure
		}
		switch action {
		case ActionPreserve:
			if owned {
				plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
				if !unmodified {
					plan.addConflict(targetPath, previous.Ownership, "cannot preserve an owned target that is missing or changed since the ledger was written")
					continue
				}
			}
			plan.Operations = append(plan.Operations, Operation{
				Kind: OperationPreserve, Path: targetPath, BeforeHash: snapshot.hash,
				OwnershipBefore: ownershipBefore(owned, previous), OwnershipAfter: ownershipBefore(owned, previous),
				Reason: "adapter explicitly preserved the current target",
			})
		case ActionRemove:
			if !owned {
				if snapshot.exists {
					plan.addConflict(targetPath, OwnershipUnmanaged, "refusing to remove a target absent from the ownership ledger")
				}
				continue
			}
			if previous.Ownership == OwnershipShared {
				planner.planSharedRemoval(&plan, previous, intent, snapshot, gitState.tracked[targetPath])
			} else {
				planner.planRemoval(&plan, previous, intent, snapshot, gitState.tracked[targetPath], unmodified)
			}
		case ActionEnsure:
			if !owned && snapshot.exists && (intent.Ownership == OwnershipGenerated ||
				slices.ContainsFunc(intent.Entries, func(e Entry) bool { return e.ArtifactKind == ArtifactStructuredEntry })) {
				// List the index once so recovery can detect aliases anywhere in the project.
				if indexed == nil {
					indexed, err = RootTrackedPaths(ctx, projectRoot, []string{"."})
					if err != nil {
						return Plan{}, err
					}
				}
				exact, err := ExactTargetSpelling(projectRoot, targetPath, indexed)
				if err != nil {
					return Plan{}, err
				}
				if !exact {
					plan.addAdvisedConflict(targetPath, OwnershipUnmanaged, "existing path has different spelling", "move the conflicting file before retrying realization")
					continue
				}
			}
			planner.planEnsure(&plan, previous, owned, intent, snapshot, unmodified)
		default:
			return Plan{}, fmt.Errorf("intent for %q has unsupported action %q", targetPath, action)
		}
	}

	plan.NextLedger = canonicalLedger(plan.NextLedger)
	if err := planner.planGitExclusions(ctx, projectRoot, gitState, &plan, retainedLedger, exclusion); err != nil {
		return Plan{}, err
	}
	plan.NextLedger = canonicalLedger(plan.NextLedger)
	if err := ValidateLedger(plan.NextLedger); err != nil {
		return Plan{}, fmt.Errorf("planned ownership ledger is invalid: %w", err)
	}
	plan.LedgerChanged = !reflect.DeepEqual(current, plan.NextLedger)
	sort.SliceStable(plan.Operations, func(left, right int) bool {
		if plan.Operations[left].Path == plan.Operations[right].Path {
			return plan.Operations[left].Kind < plan.Operations[right].Kind
		}
		return plan.Operations[left].Path < plan.Operations[right].Path
	})
	return plan, nil
}

// ExactTargetSpelling checks all path components and excludes tracked aliases
// before recovering ownership of a file outside the current ledger.
func ExactTargetSpelling(root *os.Root, target string, tracked map[string]bool) (bool, error) {
	if exact, err := hasExactPath(root, target); err != nil || !exact {
		return false, err
	}
	// Git can check out an indexed alias into an existing, correctly named directory.
	info, err := root.Lstat(target)
	if err != nil {
		return false, fmt.Errorf("check spelling of %q: %w", target, err)
	}
	for indexed := range tracked {
		if indexed == target {
			continue
		}
		alias, err := root.Lstat(indexed)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("inspect tracked alias %q: %w", indexed, err)
		}
		if os.SameFile(info, alias) {
			return false, nil
		}
	}
	return true, nil
}

func hasExactPath(root *os.Root, target string) (bool, error) {
	dir := "."
	for part := range strings.SplitSeq(target, "/") {
		entries, err := fs.ReadDir(root.FS(), dir)
		if err != nil {
			return false, fmt.Errorf("check spelling of %q: %w", target, err)
		}
		if !slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == part }) {
			return false, nil
		}
		dir = path.Join(dir, part)
	}
	return true, nil
}

const editedGenerated = "managed generated output was modified"

// UnownedModeConflict checks the mode before adopting an existing file.
// An unspecified mode preserves the live permissions.
func (intent Intent) UnownedModeConflict(mode uint32) string {
	if intent.Mode == 0 || mode == intent.Mode {
		return ""
	}
	if mode&0o111 != intent.Mode&0o111 || intent.Owner == OwnerCoordinator {
		return fmt.Sprintf("mode %04o differs from expected %04o", mode, intent.Mode)
	}
	return ""
}

func (planner *Planner) planEnsure(plan *Plan, previous Target, owned bool, intent Intent, snapshot fileSnapshot, unmodified bool) {
	if len(intent.Content) > maxTargetBytes {
		plan.addConflict(intent.Path, ownershipBefore(owned, previous), fmt.Sprintf("rendered target exceeds %d MiB", maxTargetBytes>>20))
		if owned {
			plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
		}
		return
	}
	mode := intent.Mode
	if mode == 0 {
		mode = 0o644
		if snapshot.exists {
			mode = uint32(snapshot.mode.Perm())
		}
	}
	// Recovery proofs are bound to the exact file the compiler inspected.
	recoverable := intent.RecoverGenerated && intent.ObservedHash == snapshot.hash
	next := Target{
		Path: intent.Path, Owner: intent.Owner, Mode: mode, Ownership: intent.Ownership,
		OutputHash: contentHash(intent.Content), Entries: append([]Entry(nil), intent.Entries...),
	}
	if owned && next.Ownership == OwnershipGenerated {
		next.Excluded = previous.Excluded
	}
	nextLedger := canonicalLedger(Ledger{SchemaVersion: CurrentLedgerSchemaVersion, Targets: []Target{next}})
	next = nextLedger.Targets[0]
	if err := ValidateLedger(nextLedger); err != nil {
		plan.addConflict(intent.Path, ownershipBefore(owned, previous), err.Error())
		if owned {
			plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
		}
		return
	}
	if !snapshot.exists {
		if next.Ownership == OwnershipShared || intent.ObservedHash != "" {
			plan.addAdvisedConflict(intent.Path, ownershipBefore(owned, previous), "target is missing", "review the deletion before retrying realization")
			if owned {
				plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
			}
			return
		}
		plan.NextLedger.Targets = append(plan.NextLedger.Targets, next)
		plan.Operations = append(plan.Operations, mutation(OperationCreate, previous, owned, snapshot, next, intent.Content, "create missing managed output"))
		return
	}

	if !owned {
		if reason := intent.UnownedModeConflict(uint32(snapshot.mode.Perm())); reason != "" {
			plan.addAdvisedConflict(intent.Path, OwnershipUnmanaged, reason, "move the file elsewhere and retry")
			return
		}
	}
	if !owned && intent.Owner == OwnerCoordinator && snapshot.hash != next.OutputHash {
		plan.addAdvisedConflict(intent.Path, OwnershipUnmanaged, "ACR does not own this shared skill file", "move it out of the shared skill tree and retry")
		return
	}

	if !owned && next.Ownership == OwnershipGenerated && (snapshot.hash == next.OutputHash || recoverable) {
		plan.NextLedger.Targets = append(plan.NextLedger.Targets, next)
		if snapshot.hash != next.OutputHash || uint32(snapshot.mode.Perm()) != next.Mode {
			plan.Operations = append(plan.Operations, mutation(OperationUpdate, previous, false, snapshot, next, intent.Content, "restore an adopted generated output"))
		}
		return
	}
	if !owned {
		if next.Ownership != OwnershipShared || !intent.ManagedIntact || intent.ObservedHash != snapshot.hash || !preserves(intent.Content, intent.PreservedContent) || hasUnpreservedContent(snapshot, intent) {
			plan.addConflict(intent.Path, OwnershipUnmanaged, "existing unmanaged target requires a shared merge bound to its observed hash and preserved unmanaged content")
			return
		}
		plan.NextLedger.Targets = append(plan.NextLedger.Targets, next)
		plan.Operations = append(plan.Operations, mutation(OperationMerge, previous, false, snapshot, next, intent.Content, "merge managed entries into an existing unmanaged target"))
		return
	}

	currentChanged := !unmodified
	if previous.Ownership == OwnershipShared {
		if !intent.ManagedIntact || intent.ObservedHash != snapshot.hash || !preserves(intent.Content, intent.PreservedContent) {
			plan.addConflict(intent.Path, previous.Ownership, "shared target merge is not bound to intact managed content and the exact observed file")
			plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
			return
		}
		if next.Ownership != OwnershipShared || !validSharedFragments(snapshot, intent) {
			plan.addConflict(intent.Path, previous.Ownership, "shared merge lacks a valid preservation proof for the observed unmanaged content")
			plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
			return
		}
	}
	if previous.Ownership == OwnershipGenerated && currentChanged {
		if !intent.ManagedIntact {
			plan.addAdvisedConflict(intent.Path, previous.Ownership, editedGenerated, "save your edits elsewhere and restore the generated files")
			plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
			return
		}
		if next.Ownership != OwnershipShared || intent.ObservedHash != snapshot.hash || !preserves(intent.Content, intent.PreservedContent) || hasUnpreservedContent(snapshot, intent) {
			plan.addConflict(intent.Path, previous.Ownership, "changed generated output must be promoted through a hash-bound merge that preserves unmanaged content")
			plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
			return
		}
	}

	operationKind := OperationUpdate
	reason := "update generated managed output"
	switch {
	case previous.Ownership == OwnershipGenerated && next.Ownership == OwnershipShared:
		operationKind = OperationPromote
		reason = "promote generated-only output after unmanaged content was detected"
	case previous.Ownership == OwnershipShared:
		operationKind = OperationMerge
		reason = "merge managed entries while preserving unmanaged content"
	}
	plan.NextLedger.Targets = append(plan.NextLedger.Targets, next)
	if snapshot.hash == next.OutputHash && uint32(snapshot.mode.Perm()) == next.Mode && reflect.DeepEqual(previous, next) {
		return
	}
	plan.Operations = append(plan.Operations, mutation(operationKind, previous, true, snapshot, next, intent.Content, reason))
}

func (planner *Planner) planOmitted(plan *Plan, previous Target, snapshot fileSnapshot, tracked, unmodified bool) {
	if previous.Ownership == OwnershipShared {
		plan.addConflict(previous.Path, previous.Ownership, "shared target removal requires an adapter-rendered intent that removes only recorded entries")
		plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
		return
	}
	planner.planRemoval(plan, previous, Intent{}, snapshot, tracked, unmodified)
}

// removesWholeFile reports whether an adapter's removal leaves nothing of an
// unedited generated file. Git still has it, and an empty CLAUDE.md or
// AGENTS.md serves no one.
func removesWholeFile(snapshot fileSnapshot, previous Target, intent Intent) bool {
	return previous.Ownership == OwnershipGenerated && intent.Action == ActionRemove && len(intent.Entries) == 0 &&
		intent.ManagedIntact && intent.ObservedHash == snapshot.hash &&
		!hasNonEmptyFragment(intent.PreservedContent) && len(bytes.TrimSpace(intent.Content)) == 0
}

func (planner *Planner) planRemoval(plan *Plan, previous Target, intent Intent, snapshot fileSnapshot, tracked, unmodified bool) {
	if !snapshot.exists {
		if previous.Ownership == OwnershipGenerated {
			plan.absentGenerated = append(plan.absentGenerated, previous.Path)
		}
		return
	}
	if previous.Ownership == OwnershipGenerated && len(previous.Entries) == 1 && previous.Entries[0].ArtifactKind == ArtifactFile &&
		previous.OutputHash != previous.Entries[0].ManagedHash {
		plan.addAdvisedConflict(previous.Path, previous.Ownership, fmt.Sprintf("refusing to remove managed output %s: its recorded managedHash %s disagrees with its recorded outputHash %s", previous.Path, previous.Entries[0].ManagedHash, previous.OutputHash), "review the file and its recorded ownership, or delete the file yourself, and retry")
		plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
		return
	}
	if tracked && unmodified && !removesWholeFile(snapshot, previous, intent) {
		retained := snapshot.content
		reason := "drop ownership while retaining a tracked target"
		if intent.Action == ActionRemove {
			if len(intent.Entries) != 0 ||
				(intent.Ownership != OwnershipShared && intent.Ownership != OwnershipUnmanaged) ||
				!intent.ManagedIntact || intent.ObservedHash != snapshot.hash ||
				!hasNonEmptyFragment(intent.PreservedContent) ||
				!preserves(intent.Content, intent.PreservedContent) || hasUnpreservedContent(snapshot, intent) ||
				(intent.Mode != 0 && intent.Mode != uint32(snapshot.mode.Perm())) {
				plan.addConflict(previous.Path, previous.Ownership, "tracked generated target removal requires a hash-bound nonempty preservation proof")
				plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
				return
			}
			retained = intent.Content
			reason = "remove managed content while retaining a tracked target"
		}
		plan.Operations = append(plan.Operations, Operation{
			Kind: OperationRemove, Path: previous.Path, OwnershipBefore: previous.Ownership,
			OwnershipAfter: OwnershipUnmanaged, BeforeHash: snapshot.hash, AfterHash: contentHash(retained),
			Reason: reason, Mode: uint32(snapshot.mode.Perm()),
			content: append([]byte(nil), retained...), beforeExists: true, beforeMode: uint32(snapshot.mode.Perm()),
		})
		return
	}
	if !unmodified {
		if intent.Action == ActionRemove && len(intent.Entries) == 0 &&
			(intent.Ownership == OwnershipShared || intent.Ownership == OwnershipUnmanaged) &&
			intent.ManagedIntact && intent.ObservedHash == snapshot.hash &&
			hasNonEmptyFragment(intent.PreservedContent) &&
			preserves(intent.Content, intent.PreservedContent) && !hasUnpreservedContent(snapshot, intent) &&
			(intent.Mode == 0 || intent.Mode == uint32(snapshot.mode.Perm())) {
			plan.Operations = append(plan.Operations, Operation{
				Kind: OperationRemove, Path: previous.Path, OwnershipBefore: previous.Ownership,
				OwnershipAfter: OwnershipUnmanaged, BeforeHash: snapshot.hash, AfterHash: contentHash(intent.Content),
				Reason: "remove managed entries while retaining newly added unmanaged content", Mode: uint32(snapshot.mode.Perm()),
				content: append([]byte(nil), intent.Content...), beforeExists: true, beforeMode: uint32(snapshot.mode.Perm()),
			})
			return
		}
		cause, advice := modifiedRemovalReason(previous, snapshot)
		plan.addAdvisedConflict(previous.Path, previous.Ownership, cause, advice)
		plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
		return
	}
	plan.Operations = append(plan.Operations, Operation{
		Kind: OperationRemove, Path: previous.Path, OwnershipBefore: previous.Ownership,
		OwnershipAfter: OwnershipUnmanaged, BeforeHash: snapshot.hash, Reason: "remove output proven to be wholly tool-owned",
		remove: true, beforeExists: true, beforeMode: uint32(snapshot.mode.Perm()),
	})
}

// modifiedRemovalReason explains why a managed output no longer wanted cannot
// be removed, naming the hash the ledger recorded for it. When only the mode
// changed it says so and how to restore it, because restoring the content
// would not clear the refusal.
func modifiedRemovalReason(previous Target, snapshot fileSnapshot) (cause, advice string) {
	label, recorded := "outputHash", previous.OutputHash
	if previous.Ownership == OwnershipGenerated && len(previous.Entries) == 1 &&
		previous.Entries[0].ArtifactKind == ArtifactFile && previous.Entries[0].ManagedHash != "" {
		label, recorded = "managedHash", previous.Entries[0].ManagedHash
	}
	if snapshot.hash == previous.OutputHash && uint32(snapshot.mode.Perm()) != previous.Mode {
		return fmt.Sprintf("refusing to remove managed output with a changed mode: %q still matches its recorded %s %s, but its mode changed from %04o to %04o", previous.Path, label, recorded, previous.Mode, uint32(snapshot.mode.Perm())), "restore the recorded mode or delete the file yourself, and retry"
	}
	if strings.HasPrefix(previous.Path, ".cursor/rules/") && strings.HasSuffix(previous.Path, ".mdc") {
		return "edited Cursor rule", editedCursorAdvice
	}
	return fmt.Sprintf("refusing to remove modified managed output: %s no longer matches its recorded %s %s", previous.Path, label, recorded), "review it, then restore the recorded content or delete the file yourself and retry"
}

func (planner *Planner) planSharedRemoval(plan *Plan, previous Target, intent Intent, snapshot fileSnapshot, tracked bool) {
	conflict := func(reason string) {
		plan.addConflict(previous.Path, previous.Ownership, reason)
		plan.NextLedger.Targets = append(plan.NextLedger.Targets, previous)
	}
	if !snapshot.exists {
		conflict("cannot remove managed entries from a missing shared target")
		return
	}
	if len(intent.Content) > maxTargetBytes {
		conflict(fmt.Sprintf("rendered target exceeds %d MiB", maxTargetBytes>>20))
		return
	}
	if len(intent.Entries) != 0 {
		conflict("final shared-target removal must not retain ownership entries")
		return
	}
	if intent.Ownership != "" && intent.Ownership != OwnershipUnmanaged {
		conflict("final shared-target removal must transition to unmanaged ownership")
		return
	}
	mode := uint32(snapshot.mode.Perm())
	if intent.Mode != 0 && intent.Mode != mode {
		conflict("final shared-target removal cannot change unmanaged file permissions")
		return
	}
	if !intent.ManagedIntact || intent.ObservedHash != snapshot.hash || !preserves(intent.Content, intent.PreservedContent) || !validSharedFragments(snapshot, intent) {
		conflict("shared target removal must be bound to the exact observed file, intact managed entries, and preserved unmanaged content")
		return
	}
	if intent.ManagedOnly && !tracked && len(bytes.TrimSpace(intent.Content)) == 0 {
		plan.Operations = append(plan.Operations, Operation{
			Kind: OperationRemove, Path: previous.Path, OwnershipBefore: previous.Ownership,
			OwnershipAfter: OwnershipUnmanaged, BeforeHash: snapshot.hash, Reason: "remove empty untracked shared target",
			remove: true, beforeExists: true, beforeMode: mode,
		})
		return
	}
	plan.Operations = append(plan.Operations, Operation{
		Kind: OperationRemove, Path: previous.Path, OwnershipBefore: previous.Ownership,
		OwnershipAfter: OwnershipUnmanaged, BeforeHash: snapshot.hash, AfterHash: contentHash(intent.Content),
		Reason: "remove final managed entries while preserving unmanaged content", Mode: mode,
		content: append([]byte(nil), intent.Content...), beforeExists: true, beforeMode: mode,
	})
}

// resolveRetained accepts the optional retained ledger described on Plan.
func resolveRetained(retained []Ledger) (Ledger, error) {
	switch len(retained) {
	case 0:
		return Ledger{SchemaVersion: BaselineLedgerSchemaVersion}, nil
	case 1:
		ledger := canonicalLedger(retained[0])
		if err := ValidateLedger(ledger); err != nil {
			return Ledger{}, fmt.Errorf("retained ownership ledger is invalid: %w", err)
		}
		return ledger, nil
	default:
		return Ledger{}, fmt.Errorf("planning accepts at most one retained ownership ledger, got %d", len(retained))
	}
}

func (plan *Plan) addConflict(targetPath string, before Ownership, reason string) {
	plan.Operations = append(plan.Operations, Operation{
		Kind: OperationConflict, Path: targetPath, OwnershipBefore: before,
		OwnershipAfter: before, Reason: reason,
	})
}

func (plan *Plan) addAdvisedConflict(targetPath string, before Ownership, cause, advice string) {
	plan.addConflict(targetPath, before, cause+"; "+advice)
	plan.Operations[len(plan.Operations)-1].Advice = advice
}

func (planner *Planner) planGitExclusions(ctx context.Context, root *os.Root, gitState gitContext, plan *Plan, retained Ledger, claim *gitExclusionClaim) error {
	if !gitState.enabled || skipsGitExclusion(ctx) {
		for index := range plan.NextLedger.Targets {
			plan.NextLedger.Targets[index].Excluded = false
		}
		return nil
	}
	var excluded []string
	for index := range plan.NextLedger.Targets {
		target := &plan.NextLedger.Targets[index]
		target.Excluded = target.Ownership == OwnershipGenerated && !gitState.tracked[target.Path]
		if target.Excluded {
			excluded = append(excluded, target.Path)
		}
	}
	// A retained target is owned outside this invocation and keeps its
	// exclusion: rewriting the block from the scoped ledger alone would expose
	// another agent's generated outputs as untracked files.
	for _, target := range retained.Targets {
		if target.Ownership == OwnershipGenerated && !gitState.tracked[target.Path] {
			excluded = append(excluded, target.Path)
		}
	}
	excludeRoot := root
	excludePath := gitExcludePath
	if gitState.layout.present() {
		opened, err := openGitExclusion(ctx, root, gitState.layout, claim)
		if err != nil {
			return err
		}
		if claim == nil {
			defer opened.Close()
		}
		excludeRoot, excludePath = opened, gitExcludeName
	}
	snapshot, updated, change, notes, err := gitState.planExcludeRewrite(ctx, excludeRoot, excludePath, excluded, claim, true)
	if err != nil {
		var markerErr *gitExcludeMarkerError
		if !errors.As(err, &markerErr) {
			return err
		}
		plan.addConflict(gitExcludePath, OwnershipShared, err.Error())
		return nil
	}
	plan.TransactionNotes = append(plan.TransactionNotes, notes...)
	if bytes.Equal(snapshot.content, updated) {
		return nil
	}
	physicalPath := ""
	if gitState.layout.present() {
		physicalPath = gitExcludeName
	} else {
		change = nil // A test inspector may use the project-local path.
	}
	mode := uint32(0o644)
	if snapshot.exists {
		mode = uint32(snapshot.mode.Perm())
	}
	plan.Operations = append(plan.Operations, Operation{
		Kind: OperationMerge, Path: gitExcludePath, OwnershipBefore: OwnershipShared,
		OwnershipAfter: OwnershipShared, BeforeHash: snapshot.hash, AfterHash: contentHash(updated),
		Reason: "synchronize local Git exclusions with generated-only ownership", GitExclusion: true,
		Mode: mode, content: updated, beforeExists: snapshot.exists, beforeMode: uint32(snapshot.mode.Perm()),
		physicalRoot: gitState.layout.info.Path, physicalPath: physicalPath,
		exclusionChange: change,
	})
	return nil
}

func mutation(kind OperationKind, previous Target, owned bool, snapshot fileSnapshot, next Target, content []byte, reason string) Operation {
	return Operation{
		Kind: kind, Path: next.Path, OwnershipBefore: ownershipBefore(owned, previous),
		OwnershipAfter: next.Ownership, BeforeHash: snapshot.hash, AfterHash: next.OutputHash,
		Reason: reason, Mode: next.Mode, content: append([]byte(nil), content...),
		beforeExists: snapshot.exists, beforeMode: uint32(snapshot.mode.Perm()),
	}
}

func ownershipBefore(owned bool, previous Target) Ownership {
	if owned {
		return previous.Ownership
	}
	return OwnershipUnmanaged
}

func preserves(rendered []byte, fragments [][]byte) bool {
	for _, fragment := range fragments {
		if len(fragment) != 0 && !bytes.Contains(rendered, fragment) {
			return false
		}
	}
	return true
}

// Only the compiler can distinguish an intact managed-only shared file
// from a missing preservation proof. Adoption and promotion need fragments.
func validSharedFragments(snapshot fileSnapshot, intent Intent) bool {
	if intent.ManagedOnly {
		return len(intent.PreservedContent) == 0
	}
	return !hasUnpreservedContent(snapshot, intent)
}

// hasUnpreservedContent closes the gaps where preserves is vacuously true for
// an empty PreservedContent or where a fragment was fabricated in the rendered
// output. A non-empty observed file must bind at least one non-empty fragment,
// and every such fragment must occur in the hash-bound observed content.
func hasUnpreservedContent(snapshot fileSnapshot, intent Intent) bool {
	if !snapshot.exists {
		return false
	}
	if !preserves(snapshot.content, intent.PreservedContent) {
		return true
	}
	return len(snapshot.content) != 0 && !hasNonEmptyFragment(intent.PreservedContent)
}

func hasNonEmptyFragment(fragments [][]byte) bool {
	for _, fragment := range fragments {
		if len(fragment) != 0 {
			return true
		}
	}
	return false
}
