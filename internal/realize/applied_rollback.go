package realize

import (
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"

	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"
)

const appliedReceiptPath = ".agents/.acr-applied.json"

// Vendor compensation leaves auxiliary changes alone unless the forward run
// discarded comparison evidence it needed. Save only those target generations
// and the forward receipt generation, so recovery never replaces another edit.
type journalAppliedRollback struct {
	Forward      fileGeneration            `json:"forward"`
	Targets      map[string]fileGeneration `json:"targets"`                // Compared paths, including those without a file mutation.
	ReceiptPaths map[string]string         `json:"receiptPaths,omitempty"` // Only when the original receipt used a different path.
	Compensating bool                      `json:"compensating,omitempty"`
}

func (proof *journalAppliedRollback) isCompensating() bool {
	return proof != nil && proof.Compensating
}

func (proof *journalAppliedRollback) receiptPath(target string) string {
	if original, ok := proof.ReceiptPaths[target]; ok {
		return original
	}
	return target
}

func (file appliedFile) generation() fileGeneration {
	return fileGeneration{Device: file.Device, Inode: file.Inode, Size: file.Size,
		Mtime: time.Unix(file.ModSeconds, file.ModNanos).UnixNano(), Ctime: time.Unix(file.ChangeSeconds, file.ChangeNanos).UnixNano()}
}

func planAppliedRollback(root *os.Root, current Ledger, plan Plan, mutations []preparedOperation) (*journalAppliedRollback, error) {
	if len(plan.receiptCompared) == 0 {
		return nil, nil
	}
	preparedTargets := make(map[string]fileSnapshot)
	var data []byte
	for _, mutation := range mutations {
		name := mutation.operation.Path
		if name == appliedReceiptPath {
			data = mutation.snapshot.content
		}
		if plan.receiptCompared[name] {
			preparedTargets[name] = mutation.snapshot
		}
	}
	if data == nil && len(preparedTargets) == 0 {
		// Neither the receipt nor any of its compared targets will change.
		return nil, nil
	}
	unresolved := func(err error) error {
		return fmt.Errorf("%w: %w", diagnostic.WithAdvice(errors.New("cannot prepare last-applied rollback evidence"), "keep the targets and receipt intact and retry against current checkout state"), err)
	}
	bound, err := BoundAppliedReceipt(root, data)
	if err != nil {
		return nil, unresolved(err)
	}
	// The planner sees eligible evidence normalized to the lock spelling.
	// Resolve the original receipt paths with the same comparison rules before
	// mutating anything, and bind them to the current target generations.
	receiptPaths := make(map[string]string)
	comparison, _, err := rootComparisonLedger(root, current, bound, receiptPaths)
	if err != nil {
		return nil, unresolved(err)
	}
	var receipt AppliedReceipt
	if err := json.Unmarshal(data, &receipt); err != nil {
		return nil, unresolved(err)
	}
	bindings := make(map[string]fileGeneration, len(receipt.Files))
	for _, file := range receipt.Files {
		bindings[file.Path] = file.generation()
	}
	tuples := make(map[string]Target, len(receiptPaths))
	for _, target := range comparison.Targets {
		if receiptPaths[target.Path] != "" {
			tuples[target.Path] = target
		}
	}
	proof := &journalAppliedRollback{Targets: make(map[string]fileGeneration), ReceiptPaths: make(map[string]string)}
	for _, name := range slices.Sorted(maps.Keys(plan.receiptCompared)) {
		original, target := receiptPaths[name], tuples[name]
		stamp := bindings[original]
		snapshot, prepared := preparedTargets[name]
		if !prepared {
			// An ownership-only operation may have no mutation snapshot.
			snapshot, err = snapshotFile(root, name)
			if err != nil {
				return nil, unresolved(err)
			}
		}
		if stamp == (fileGeneration{}) || stamp != snapshot.generation ||
			snapshot.hash != target.OutputHash || uint32(snapshot.mode.Perm()) != target.Mode {
			return nil, unresolved(fmt.Errorf("cannot verify the original receipt binding for %q", name))
		}
		proof.Targets[name] = stamp
		if original != name {
			proof.ReceiptPaths[name] = original
		}
	}
	return proof, nil
}

func restoreAppliedReceipt(owner *transactionClaim, journal *os.Root, manifest journalManifest) error {
	proof := manifest.AppliedRollback
	if !proof.isCompensating() {
		return nil
	}
	root := owner.project
	// Always verify the checkpoints, even when the receipt is no longer ours
	// to replace. Matching bytes do not prove an unrecorded restore.
	restored := make(map[string]appliedFile, len(proof.Targets))
	for _, target := range slices.Sorted(maps.Keys(proof.Targets)) {
		stamp := proof.Targets[target]
		original := proof.receiptPath(target)
		if err := ValidateParentDirectories(root, target); err != nil {
			return fmt.Errorf("%w: %w", diagnostic.WithAdvice(fmt.Errorf("cannot verify restored file identity for %q", target), "keep the file, receipt, and rollback journal intact and seek recovery assistance"), err)
		}
		live, ok := statAppliedFile(root, target)
		if !ok || live.generation() != stamp {
			return diagnostic.WithAdvice(fmt.Errorf("cannot verify restored file identity for %q", target), "keep the file, receipt, and rollback journal intact and seek recovery assistance")
		}
		if original != target {
			if err := ValidateParentDirectories(root, original); err != nil {
				return fmt.Errorf("%w: %w", diagnostic.WithAdvice(fmt.Errorf("cannot verify restored receipt path %q for %q", original, target), "keep the files, receipt, and rollback journal intact and seek recovery assistance"), err)
			}
			live, ok = statAppliedFile(root, original)
			if !ok || live.generation() != stamp {
				return diagnostic.WithAdvice(fmt.Errorf("cannot verify restored receipt path %q still identifies %q", original, target), "keep the files, receipt, and rollback journal intact and seek recovery assistance")
			}
		}
		restored[original] = live
	}
	// A checkpoint rename may be visible after its directory sync failed.
	if err := syncRootDirectory(journal, "."); err != nil {
		return fmt.Errorf("%w: %w", diagnostic.WithAdvice(errors.New("sync restored file identities before completing rollback"), "retry in the owning project"), err)
	}
	forwardUnchanged := func() (bool, error) {
		info, err := root.Lstat(appliedReceiptPath)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil // An independent removal is also an edit.
		}
		if err != nil {
			return false, err
		}
		return info.Mode().IsRegular() && fileGenerationOf(info) == proof.Forward, nil
	}
	for _, entry := range manifest.Entries {
		if entry.Path != appliedReceiptPath {
			continue
		}
		data, err := readRootJournalFile(journal, entry.BeforeImage)
		if err != nil || int64(len(data)) != entry.BeforeSize || contentHash(data) != entry.BeforeHash {
			return fmt.Errorf("before-image for %s is missing or corrupt", appliedReceiptPath)
		}
		var receipt AppliedReceipt
		if err := json.Unmarshal(data, &receipt); err != nil {
			return err
		}
		if checkout, ok := appliedCheckout(root); !ok || checkout != receipt.Checkout {
			return diagnostic.WithAdvice(errors.New("cannot verify the previous receipt checkout"), "keep the receipt and rollback journal intact and seek recovery assistance")
		}
		matched := 0
		for i, previous := range receipt.Files {
			if live, ok := restored[previous.Path]; ok {
				receipt.Files[i] = live
				matched++
			}
		}
		if matched != len(proof.Targets) {
			return diagnostic.WithAdvice(errors.New("the previous receipt is missing required rollback bindings"), "keep the receipt and rollback journal intact and seek recovery assistance")
		}
		if unchanged, err := forwardUnchanged(); err != nil || !unchanged {
			return err
		}
		data, err = json.MarshalIndent(receipt, "", "  ")
		if err != nil {
			return err
		}
		changed := errors.New("forward receipt no longer present")
		err = replaceFileAtomic(root, appliedReceiptPath, append(data, '\n'), os.FileMode(entry.BeforeMode), func() error {
			if err := owner.verifyProject(); err != nil {
				return err
			}
			unchanged, err := forwardUnchanged()
			if err == nil && !unchanged {
				return changed
			}
			return err
		}, nil)
		if errors.Is(err, changed) {
			return nil
		}
		return err
	}
	return fmt.Errorf("missing rollback entry for %s", appliedReceiptPath)
}
