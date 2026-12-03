package realize

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"
)

const appliedReceiptPath = ".agents/.acr-applied.json"

// Vendor compensation leaves auxiliary changes alone unless the forward run
// discarded comparison evidence it needed. Save only those target generations
// and the forward receipt generation, so recovery never replaces another edit.
type journalAppliedRollback struct {
	Forward      fileGeneration            `json:"forward"`
	Targets      map[string]fileGeneration `json:"targets"`
	Compensating bool                      `json:"compensating,omitempty"`
}

func (proof *journalAppliedRollback) isCompensating() bool {
	return proof != nil && proof.Compensating
}

func (file appliedFile) generation() fileGeneration {
	return fileGeneration{Device: file.Device, Inode: file.Inode, Size: file.Size,
		Mtime: time.Unix(file.ModSeconds, file.ModNanos).UnixNano(), Ctime: time.Unix(file.ChangeSeconds, file.ChangeNanos).UnixNano()}
}

func planAppliedRollback(root *os.Root, current Ledger, plan Plan, mutations []preparedOperation) *journalAppliedRollback {
	for _, mutation := range mutations {
		if mutation.operation.Path != appliedReceiptPath || !mutation.snapshot.exists {
			continue
		}
		data := mutation.snapshot.content
		bound, err := BoundAppliedReceipt(root, data)
		if err != nil || len(bound.Targets) == 0 {
			return nil // The same unreadable or stale receipt supplied no comparison evidence.
		}
		comparison, _, err := RootComparisonLedger(root, current, bound)
		if err != nil {
			return nil // Ambiguous evidence cannot be used for comparison or rebound.
		}
		compared := make(map[string]Target)
		for i, target := range comparison.Targets {
			before := current.Targets[i]
			if before.OutputHash != target.OutputHash || before.Mode != target.Mode {
				compared[target.Path] = target
			}
		}
		var receipt AppliedReceipt
		if err := json.Unmarshal(data, &receipt); err != nil {
			return nil // BoundAppliedReceipt already validated the receipt shape.
		}
		bindings := make(map[string]fileGeneration, len(receipt.Files))
		for _, file := range receipt.Files {
			bindings[file.Path] = file.generation()
		}
		proof := &journalAppliedRollback{Targets: make(map[string]fileGeneration)}
		for _, operation := range plan.Operations {
			target := compared[operation.Path]
			if stamp := bindings[operation.Path]; operation.Kind != OperationPreserve && operation.beforeExists &&
				operation.BeforeHash == target.OutputHash && operation.beforeMode == target.Mode && stamp != (fileGeneration{}) {
				proof.Targets[operation.Path] = stamp
			}
		}
		if len(proof.Targets) != 0 {
			return proof
		}
	}
	return nil
}

func restoreAppliedReceipt(owner *transactionClaim, journal *os.Root, manifest journalManifest) error {
	proof := manifest.AppliedRollback
	if !proof.isCompensating() {
		return nil
	}
	root := owner.project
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
	if unchanged, err := forwardUnchanged(); err != nil || !unchanged {
		return err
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
			return nil
		}
		matched := 0
		for i, previous := range receipt.Files {
			if stamp, ok := proof.Targets[previous.Path]; ok {
				live, ok := statAppliedFile(root, previous.Path)
				if !ok || live.generation() != stamp {
					// A file rename can succeed before the journal records its
					// new generation. Matching bytes cannot recover that proof.
					return fmt.Errorf("cannot verify restored file identity for %q; keep the file, receipt, and rollback journal intact and seek recovery assistance", previous.Path)
				}
				receipt.Files[i] = live
				matched++
			}
		}
		if matched != len(proof.Targets) {
			return errors.New("the previous receipt is missing required rollback bindings; keep the receipt and rollback journal intact and seek recovery assistance")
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
