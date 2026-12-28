package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/lockpolicy"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const appliedPath = ".agents/.acr-applied.json"
const appliedIgnorePath = ".agents/.gitignore"

// checkoutEvidence keeps the local before-image and the comparison it supports.
// An unusable receipt leaves the committed lock as the comparison baseline.
type checkoutEvidence struct {
	records, bound realize.Ledger
	file           realize.StateFile
	comparison     realize.Ledger
	eligible       realize.Ledger
	problem        string
}

func readCheckoutEvidence(ctx context.Context, root *os.Root, committed realize.Ledger, mode realize.Mode) (checkoutEvidence, error) {
	evidence := checkoutEvidence{comparison: committed, eligible: realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}}
	if err := refuseTrackedApplied(ctx, root); err != nil {
		return evidence, err
	}
	file, exists, err := realize.ReadRootStateFile(root, appliedPath)
	evidence.file = file
	if err != nil {
		var oversized *realize.FileTooLargeError
		if !errors.As(err, &oversized) {
			return evidence, err
		}
		if mode != realize.ModeCheck && mode != realize.ModeDryRun {
			return evidence, diagnostic.WithAdvice(diagnostic.WithAdvice(err, "back up/remove the named local receipt and retry 'acr realize'"), "preserve .agents/registry.lock")
		}
	} else if !exists {
		evidence.problem = appliedPath + " is missing last-applied evidence"
		return evidence, nil
	} else {
		evidence.records, evidence.bound, err = realize.AppliedReceiptEvidence(root, file.Content)
		if err == nil {
			var comparison, eligible realize.Ledger
			comparison, eligible, err = realize.RootComparisonLedger(root, committed, evidence.bound)
			if err == nil {
				evidence.comparison, evidence.eligible = comparison, eligible
				return evidence, nil
			}
		}
	}
	evidence.problem = fmt.Sprintf("%s is unusable last-applied evidence (%v)", appliedPath, err)
	return evidence, nil
}

// Capability checks and realization compare against the same verified hooks
// when lock-only resolution has restored versions without a native ledger.
func (evidence *checkoutEvidence) recoverHooks(root *os.Root, snapshot adapter.Snapshot, packages []adapter.Package, agents []string) (realize.Ledger, error) {
	previous, err := checkoutHookLedger(snapshot, evidence.records, evidence.bound, packages, agents)
	if err != nil {
		return realize.Ledger{}, err
	}
	evidence.comparison, evidence.eligible, err = realize.RootComparisonLedger(root, previous, evidence.bound)
	return previous, err
}

func generatedLedger(ledger realize.Ledger) realize.Ledger {
	generated := realize.Ledger{SchemaVersion: ledger.SchemaVersion}
	for _, target := range ledger.Targets {
		if target.Ownership == realize.OwnershipGenerated {
			generated.Targets = append(generated.Targets, target)
		}
	}
	return generated
}

func refuseTrackedApplied(ctx context.Context, root *os.Root) error {
	tracked, err := realize.TrackedPathAliases(ctx, root, appliedPath)
	if err != nil {
		return err
	}
	receiptInfo, receiptErr := root.Stat(appliedPath)
	if receiptErr != nil && !errors.Is(receiptErr, os.ErrNotExist) {
		return realize.WrapProjectAccessError(fmt.Sprintf("inspect applied receipt %q", appliedPath), receiptErr)
	}
	for indexed := range tracked {
		normalized := path.Clean(indexed)
		if !strings.EqualFold(normalized, appliedPath) {
			continue
		}
		info, err := root.Stat(normalized)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return realize.WrapProjectAccessError(fmt.Sprintf("inspect potential tracked receipt alias %q", indexed), err)
		}
		// Hardlink detection is best effort, limited to receipt-name candidates;
		// unrelated tracked paths must not require a full-index metadata scan.
		alias := receiptErr == nil && err == nil && os.SameFile(receiptInfo, info)
		// A missing potential alias cannot establish that creating the reserved
		// spelling is safe on this filesystem. Refuse without changing the index.
		if normalized == appliedPath || alias || receiptErr != nil || err != nil {
			return diagnostic.WithAdvice(fmt.Errorf("%s is tracked by Git", indexed), fmt.Sprintf("run 'git rm --cached -- %s' to keep last-applied evidence local, then retry 'acr realize'", indexed))
		}
	}
	return nil
}

func appliedIgnore(before realize.StateFile, exists bool) realize.StateFile {
	content := append([]byte(nil), before.Content...)
	// Require a canonical rule after every unescaped negation while preserving
	// existing bytes. Append a separator after an unterminated line if needed.
	// ACR's own lock negation names another file and cannot re-include the receipt.
	found := false
	for _, line := range strings.Split(string(content), "\n") {
		if strings.HasPrefix(line, "!") && strings.TrimSuffix(line, "\r") != lockpolicy.CommitRule {
			found = false
		} else if strings.TrimRight(strings.TrimSuffix(line, "\r"), " ") == "/.acr-applied.json" {
			found = true
		}
	}
	if !found {
		if len(content) != 0 && content[len(content)-1] != '\n' {
			content = append(content, '\n')
		}
		content = append(content, []byte("/.acr-applied.json\n")...)
	}
	mode := before.Mode
	if !exists {
		mode = 0o644
	}
	before.Content, before.Mode = content, mode
	return before
}
