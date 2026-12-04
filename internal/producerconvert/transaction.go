package producerconvert

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"syscall"
)

// transactionHooks are deterministic fault/race boundaries, never CLI options.
type transactionHooks struct{ Before func(string, string) error }

func (h transactionHooks) call(phase, name string) error {
	if h.Before != nil {
		return h.Before(phase, name)
	}
	return nil
}

// IncompleteRollbackError identifies outputs that could not be restored and
// the directory retaining their recovery data. Cause is the apply failure.
type IncompleteRollbackError struct {
	Cause           error
	AffectedOutputs []string
	BackupDirectory string
	failures        error
}

func (e *IncompleteRollbackError) Error() string {
	return fmt.Sprintf("rollback incomplete for %q; inspect retained backups in %q: %v", e.AffectedOutputs, e.BackupDirectory, e.failures)
}

func (e *IncompleteRollbackError) Unwrap() error { return e.Cause }

// Apply commits exactly the prepared delta after rechecking all source bytes
// and modes. The private transaction directory is an exclusive claim and holds
// before-images until commit. Recovery faults retain it and name the paths.
func (p Plan) Apply() (Report, error) { return p.apply(transactionHooks{}) }

func (p Plan) apply(hooks transactionHooks) (report Report, err error) {
	report = p.Report
	report.DryRun = false
	report.Wrote = false
	receiptOnly := p.upgradeFrom != 0
	if receiptOnly {
		report.Current = false
		report.Changes = []Change{}
		report.Notes = []string{}
	}
	if p.Report.Current && p.receipt == nil {
		return report, nil
	}
	if p.root == "" || p.receipt == nil || len(p.Report.Blockers) != 0 {
		return report, refuse("invalid_plan", "plan", "prepare a successful complete conversion before applying")
	}
	root, err := os.OpenRoot(p.root)
	if err != nil {
		return report, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	if err = hooks.call("validate", ""); err != nil {
		return report, err
	}
	if err = p.verifyBefore(root); err != nil {
		return report, err
	}
	if err = validateOutputModes(p.changes); err != nil {
		return report, err
	}
	if receiptOnly {
		if _, err = verifyLegacyReceipt(root, ReceiptPath, p.changes[0]); err != nil {
			return report, err
		}
	} else {
		if _, err := root.Lstat(ReceiptPath); err == nil {
			return report, refuse("receipt_conflict", ReceiptPath, "receipt appeared after planning; rerun the command")
		} else if !errors.Is(err, fs.ErrNotExist) {
			return report, err
		}
	}
	if err = root.Mkdir(transactionPath, 0o700); err != nil {
		return report, fmt.Errorf("claim exclusive %s: %w", transactionPath, err)
	}
	retain := false
	defer func() {
		if !retain {
			if e := root.RemoveAll(transactionPath); e != nil {
				err = errors.Join(err, fmt.Errorf("remove transaction staging %s: %w", transactionPath, e))
			}
		}
	}()
	changes := append([]Change(nil), p.changes...)
	stagedReceipt := path.Join(transactionPath, "receipt.json")
	var originalReceipt, stagedReceiptInfo fs.FileInfo
	if receiptOnly {
		c := p.changes[0]
		if err = hooks.call("stage", ReceiptPath); err != nil {
			return report, err
		}
		mode := fs.FileMode(c.AfterMode & 0o777)
		if c.AfterMode&0o4000 != 0 {
			mode |= fs.ModeSetuid
		}
		if c.AfterMode&0o2000 != 0 {
			mode |= fs.ModeSetgid
		}
		if c.AfterMode&0o1000 != 0 {
			mode |= fs.ModeSticky
		}
		if err = writeExclusive(root, stagedReceipt, p.receipt, mode); err != nil {
			return report, fmt.Errorf("stage %s with mode %04o: %w", ReceiptPath, c.AfterMode, err)
		}
		if err = hooks.call("write", ReceiptPath); err != nil {
			return report, err
		}
		if err = p.verifyBefore(root); err != nil {
			return report, err
		}
		stagedReceiptInfo, err = root.Lstat(stagedReceipt)
		if err != nil {
			return report, fmt.Errorf("inspect staged %s (expected regular file with mode %04o): %w", ReceiptPath, c.AfterMode, err)
		}
		if observed := receiptMode(stagedReceiptInfo.Mode()); !stagedReceiptInfo.Mode().IsRegular() || observed != c.AfterMode {
			return report, refuse("unsupported_file_mode", ReceiptPath, fmt.Sprintf("expected a staged regular file with mode %04o, observed mode %04o (type %s); retain the original receipt and retry on a filesystem that preserves its mode", c.AfterMode, observed, stagedReceiptInfo.Mode().Type()))
		}
		originalReceipt, err = verifyLegacyReceipt(root, ReceiptPath, c)
		if err != nil {
			return report, err
		}
		if !preservesReceiptOwnership(originalReceipt, stagedReceiptInfo) {
			return report, refuse("unsupported_file_mode", ReceiptPath, "cannot preserve the receipt owner or required group on the staged receipt; retain the original receipt and retry where staging preserves the required ownership")
		}
	} else {
		changes = append(changes, makeChange(ReceiptPath, fileState{}, p.receipt, 0o600, false, false))
		// A readable journal plus synced before-images survive an interruption. An
		// interrupted claim refuses on the next invocation; it is never overwritten.
		for i, c := range changes {
			if c.Operation != "create" {
				if err = writeExclusive(root, stageName("before", i), []byte(c.Before), fs.FileMode(c.BeforeMode)); err != nil {
					return report, err
				}
			}
			if c.Operation != "remove" {
				if err = writeExclusive(root, stageName("after", i), []byte(c.After), fs.FileMode(c.AfterMode)); err != nil {
					return report, err
				}
			}
		}
		if err = writeExclusive(root, stagedReceipt, p.receipt, 0o600); err != nil {
			return report, err
		}
		if err = p.verifyBefore(root); err != nil {
			return report, err
		}
	}
	type progress struct {
		index          int
		moved, created bool
	}
	applied := []progress{}
	rollback := func(cause error) error {
		var failures []error
		var affected []string
		recordFailure := func(name string, failure error) {
			affected = append(affected, name)
			failures = append(failures, failure)
		}
		for i := len(applied) - 1; i >= 0; i-- {
			done := applied[i]
			if !done.created && !done.moved {
				continue
			}
			c := changes[done.index]
			if e := hooks.call("rollback", c.Path); e != nil {
				recordFailure(c.Path, fmt.Errorf("rollback %s: %w", c.Path, e))
				continue
			}
			if e := checkParents(root, c.Path); e != nil {
				recordFailure(c.Path, fmt.Errorf("rollback %s: %w", c.Path, e))
				continue
			}
			if done.created {
				current, e := readState(root, c.Path)
				if e != nil || current.Digest != digest([]byte(c.After)) || current.Mode != c.AfterMode {
					recordFailure(c.Path, fmt.Errorf("rollback %s: output changed; preserve it and restore its before-image manually (read error: %v)", c.Path, e))
					continue
				}
				if e := root.Remove(c.Path); e != nil {
					recordFailure(c.Path, fmt.Errorf("rollback remove %s: %w", c.Path, e))
					continue
				}
			}
			if done.moved {
				saved := stageName("original", done.index)
				var e error
				if receiptOnly {
					e = restoreClaimedReceipt(root, saved)
				} else {
					e = root.Link(saved, c.Path)
				}
				if e != nil {
					recordFailure(c.Path, fmt.Errorf("rollback restore %s from %s without replacing the destination: %w", c.Path, saved, e))
				}
			}
		}
		if len(failures) > 0 {
			retain = true
			return &IncompleteRollbackError{
				Cause: cause, AffectedOutputs: affected,
				BackupDirectory: path.Join(p.root, transactionPath), failures: errors.Join(failures...),
			}
		}
		return cause
	}
	for i, c := range changes {
		if err = hooks.call("edit", c.Path); err != nil {
			return report, rollback(err)
		}
		if err = checkParents(root, c.Path); err != nil {
			return report, rollback(err)
		}
		if !receiptOnly {
			current, readErr := readState(root, c.Path)
			if c.Operation == "create" {
				if !errors.Is(readErr, fs.ErrNotExist) {
					return report, rollback(refuse("source_changed", c.Path, "planned new path is occupied; rerun the dry-run"))
				}
			} else if readErr != nil || current.Digest != digest([]byte(c.Before)) || current.Mode != c.BeforeMode {
				return report, rollback(refuse("source_changed", c.Path, "source bytes or mode changed after planning; rerun the dry-run"))
			}
		}
		done := progress{index: i}
		if c.Operation != "create" {
			if err = root.Rename(c.Path, stageName("original", i)); err != nil {
				return report, rollback(fmt.Errorf("save original %s: %w", c.Path, err))
			}
			done.moved = true
		}
		applied = append(applied, done)
		if done.moved {
			savedName := stageName("original", i)
			if receiptOnly {
				// Verify the claimed inode, not another read of the live path.
				// Rollback restores the claimed object without replacing a later save.
				saved, e := verifyLegacyReceipt(root, savedName, c)
				if e != nil || !os.SameFile(originalReceipt, saved) || !preservesReceiptOwnership(saved, stagedReceiptInfo) {
					return report, rollback(refuse("source_changed", c.Path, "receipt changed at the write boundary; rerun the dry-run"))
				}
			} else {
				saved, e := readState(root, savedName)
				if e != nil || saved.Digest != digest([]byte(c.Before)) || saved.Mode != c.BeforeMode {
					return report, rollback(refuse("source_changed", c.Path, "source changed at the write boundary; rerun the dry-run"))
				}
			}
		}
		if c.Operation != "remove" {
			staged, phase := stageName("after", i), "write"
			if receiptOnly {
				staged, phase = stagedReceipt, "install"
			}
			if err = hooks.call(phase, c.Path); err != nil {
				return report, rollback(err)
			}
			if err = checkParents(root, c.Path); err != nil {
				return report, rollback(err)
			}
			if err = root.Link(staged, c.Path); err != nil {
				return report, rollback(fmt.Errorf("exclusive create %s: %w", c.Path, err))
			}
			applied[len(applied)-1].created = true
		}
	}
	if receiptOnly {
		report.Current = true
		report.Wrote = true
		report.Changes = changes
		report.Notes = []string{fmt.Sprintf("Upgraded %s from schema %d to %d.", ReceiptPath, p.upgradeFrom, currentReceiptVersion)}
		return report, hooks.call("commit", ReceiptPath)
	}
	if err = hooks.call("commit", ""); err != nil {
		return report, rollback(err)
	}
	current, e := snapshot(root, p.options.PackageRoot, nil)
	if e != nil {
		return report, rollback(e)
	}
	if !matches(p.after, current) {
		return report, rollback(refuse("source_changed", p.root, "source changed during application; retry from a stable checkout"))
	}
	if err = p.verifyCheckoutProofs(root, current); err != nil {
		return report, rollback(err)
	}
	report.Wrote = true
	return report, nil
}

func restoreClaimedReceipt(root *os.Root, saved string) error {
	info, err := root.Lstat(saved)
	if err != nil {
		return err
	}
	if info.IsDir() {
		// Directories cannot be hard linked. A normal rename could replace an
		// empty directory, so retain the claim if an exclusive rename fails.
		return restoreReceiptDirectory(root, path.Base(saved))
	}
	// Link preserves the object itself (including a symlink), not its target.
	return root.Link(saved, ReceiptPath)
}

// Receipt deltas use POSIX modes rather than Go's high-bit chmod flags.
func receiptMode(mode fs.FileMode) uint32 {
	value := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		value |= 0o4000
	}
	if mode&fs.ModeSetgid != 0 {
		value |= 0o2000
	}
	if mode&fs.ModeSticky != 0 {
		value |= 0o1000
	}
	return value
}

func verifyLegacyReceipt(root *os.Root, name string, change Change) (fs.FileInfo, error) {
	data, info, err := readRegular(root, name)
	if err != nil || !bytes.Equal(data, []byte(change.Before)) || receiptMode(info.Mode()) != change.BeforeMode {
		return nil, refuse("source_changed", ReceiptPath, "receipt bytes, mode or regular-file status changed after planning; rerun the dry-run")
	}
	return info, nil
}

func preservesReceiptOwnership(original, staged fs.FileInfo) bool {
	// Ownership grants control regardless of mode. Group identity matters when
	// setgid selects it or a different group would change who gets which bits.
	mode := staged.Mode()
	perms := mode.Perm()
	preserveGroup := mode&fs.ModeSetgid != 0 || (perms>>3)&0o7 != perms&0o7
	before, beforeOK := original.Sys().(*syscall.Stat_t)
	after, afterOK := staged.Sys().(*syscall.Stat_t)
	return beforeOK && afterOK && before.Uid == after.Uid && (!preserveGroup || before.Gid == after.Gid)
}

// An excluded selection and its retired manifests may be invisible to the
// output walk. Check confinement and absence without opening either manifest.
func verifyHistoricalSelection(root *os.Root, selected string) error {
	if err := checkParents(root, path.Join(selected, "placeholder")); err != nil {
		return err
	}
	for _, marker := range []string{".tessl-plugin/plugin.json", "tile.json"} {
		name := path.Join(selected, marker)
		if err := checkParents(root, name); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		if _, err := root.Lstat(name); err == nil {
			return refuse("receipt_conflict", name, "retired producer manifest reappeared; restore the converted output before rerunning this migration")
		} else if !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("inspect retired producer manifest %s: %w", name, err)
		}
	}
	return nil
}

func (p Plan) verifyBefore(root *os.Root) error {
	var paths map[string]bool
	if p.upgradeFrom != 0 {
		if selected := p.options.PackageRoot; snapshotExclusion(selected) != "" {
			if err := verifyHistoricalSelection(root, selected); err != nil {
				return err
			}
		}
		paths = legacySnapshotPaths(p.before)
	}
	current, err := snapshot(root, p.options.PackageRoot, paths)
	if err != nil {
		return err
	}
	if !matches(p.before, current) {
		return refuse("source_changed", root.Name(), "source bytes, modes or paths changed since planning; rerun the dry-run")
	}
	return p.verifyCheckoutProofs(root, current)
}

func (p Plan) verifyCheckoutProofs(root *os.Root, current tree) error {
	if err := p.verifyGitignore(root, current); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(p.absentCheckoutPaths)) {
		absent, err := absentCheckoutOperand(root, name)
		if err != nil || !absent {
			return refuse("source_changed", name, "descriptive directory operand is no longer provably unique in the checkout; rerun the dry-run")
		}
	}
	if err := p.verifyPythonDescriptivePublication(root); err != nil {
		return err
	}
	return p.verifyExampleIndex(root)
}

func (p Plan) verifyPythonDescriptivePublication(root *os.Root) error {
	if len(p.pythonDescriptiveFiles) == 0 {
		return nil
	}
	selected := p.options.PackageRoot
	packageRoot := filepath.Join(root.Name(), filepath.FromSlash(selected))
	paths := slices.Sorted(maps.Keys(p.pythonDescriptiveFiles))
	visible, fromGit, err := publishableSkillFiles(context.Background(), packageRoot, paths)
	if err != nil {
		return err
	}
	if p.skillListingFromGit && !fromGit {
		return refuse("source_changed", selected, "Git publication evidence for descriptive Python references is no longer available; rerun the dry-run")
	}
	for _, name := range paths {
		if _, ok := slices.BinarySearch(visible, name); !ok {
			return refuse("source_changed", path.Join(selected, name), "descriptive Python reference publication input is no longer visible to Git; rerun the dry-run")
		}
	}
	return nil
}

func (p Plan) verifyGitignore(root *os.Root, current tree) error {
	name, hidden, err := rootGitignore(root, current)
	if err != nil {
		return err
	}
	if hidden {
		return refuse("source_changed", ".gitignore", indexOnlyRootIgnoreReason)
	}
	if name != p.rootIgnore {
		return refuse("source_changed", ".gitignore", "effective root ignore file changed since planning; rerun the dry-run")
	}
	for _, change := range p.changes {
		if change.Path == name {
			// The commit check sees the installed file. Rebuild from its saved
			// preimage with fresh checkout facts, not from the installed rules.
			after, conflict, err := rewriteManagedGitignore(root, name, change.Before)
			if err != nil {
				return err
			}
			if conflict.Path != "" {
				return refuse("source_changed", conflict.Path, conflict.Reason)
			}
			if after != change.After {
				return refuse("source_changed", name, "effective Git ignore decisions changed since planning; rerun the dry-run")
			}
		}
	}
	return nil
}
func stageName(kind string, index int) string {
	return path.Join(transactionPath, fmt.Sprintf("%s-%06d", kind, index))
}
func writeExclusive(root *os.Root, name string, data []byte, mode fs.FileMode) (err error) {
	if err = checkParents(root, name); err != nil {
		return err
	}
	file, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if _, err = file.Write(data); err != nil {
		return err
	}
	// Some filesystems clear set-ID bits on write.
	if err = file.Chmod(mode); err != nil {
		return err
	}
	return file.Sync()
}
