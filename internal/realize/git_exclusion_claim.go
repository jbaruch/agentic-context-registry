package realize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const (
	gitExclusionJournal      = "acr-exclusion-journal"
	gitExclusionFenceVersion = 2
	// Older shared-claim readers cannot recognize the committed cleanup
	// journal name. They must refuse its fence before checking for the owner.
	vendorCleanupFenceVersion = 3
	// Base64 expansion for the existing target and receipt limits, plus
	// directory paths and record fields.
	maxGitExclusionFenceBytes = (maxTargetBytes+maxGitExcludeReceiptBytes+2)*4/3 + (64 << 10)
	gitExclusionMetadata      = "Git exclusion metadata"
)

const movedGitRecoveryGuidance = "If Git metadata moved with the checkout, use 'acr check --project PATH' at the moved owner only to diagnose whether a journal is pending. Preserve any journal and recovery record. Return the same checkout and its Git metadata to the original location without overwriting a replacement, retry the interrupted mutating command there, and run 'acr check' afterward. If you cannot safely restore that location, preserve both trees and the records."

// The claim is stable across atomic replacements of exclude. Hold
// its lock from the exclusion snapshot through commit or rollback. The
// journal fence keeps siblings out after a crash releases the flock, until the
// owning project recovers or an operator reconciles a removed worktree.
type gitExclusionClaim struct {
	root           *os.Root
	directory      *os.File
	lockFile       *os.File
	checkWorktrees func() error
	layout         gitLayout
	hasJournal     bool
	preparing      *gitExclusionFence
	probeOnly      bool
}

var errGitExclusionNeedsRecovery = errors.New("Git recovery record needs guarded handling")

type gitExclusionFence struct {
	SchemaVersion int                  `json:"schema_version"`
	Project       gitFenceDirectory    `json:"project"`
	Common        gitFenceDirectory    `json:"common"`
	Info          gitFenceDirectory    `json:"info"`
	Journal       string               `json:"journal"`
	Registration  gitFenceRegistration `json:"registration,omitzero"`
	Exclude       *gitFenceImage       `json:"exclude"`
	Receipt       *gitFenceImage       `json:"receipt"`
	Retirement    string               `json:"retirement,omitempty"`

	draftRetirement bool // Derived on read, never persisted.
}

type gitFenceDirectory struct {
	Path   string `json:"path"`
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

type gitFenceRegistration struct {
	gitFenceDirectory
	WorktreeID string `json:"worktree_id"`
}

func (directory gitFenceDirectory) matches(info os.FileInfo) bool {
	device, inode, ok := filesystemIdentity(info)
	return ok && info.IsDir() && device == directory.Device && inode == directory.Inode
}

type gitFenceImage struct {
	Exists bool   `json:"exists"`
	Bytes  []byte `json:"bytes,omitempty"`
	Size   int    `json:"size,omitempty"`
	Hash   string `json:"hash,omitempty"`
	Mode   uint32 `json:"mode,omitempty"`
}

func fenceImage(snapshot fileSnapshot) *gitFenceImage {
	return &gitFenceImage{snapshot.exists, snapshot.content, len(snapshot.content), snapshot.hash, uint32(snapshot.mode)}
}

func (image *gitFenceImage) valid(limit int) bool {
	if !image.Exists {
		return len(image.Bytes) == 0 && image.Size == 0 && image.Hash == "" && image.Mode == 0
	}
	return image.Size == len(image.Bytes) && image.Size <= limit && image.Mode <= 0o777 && image.Hash == contentHash(image.Bytes)
}

func (claim *gitExclusionClaim) lock(ctx context.Context, project *os.Root, layout gitLayout) error {
	if claim.root != nil {
		if err := claim.layout.verifyExclusion(project, claim.root); err != nil {
			return err
		}
		if !claim.layout.matches(layout) {
			return gitMetadata(gitVerifyOperation, gitExclude, gitChanged, nil)
		}
		return nil
	}
	root, err := layout.openExclusion(project)
	if err != nil {
		return err
	}
	if err := preflightGitExclusionRoot(root); err != nil {
		return errors.Join(gitMetadata("verify Git exclusion filesystem", gitExclude, "", err), root.Close())
	}
	dir, err := root.Open(".")
	if err != nil {
		return errors.Join(gitMetadata("open Git exclusion claim", gitExclude, "", err), root.Close())
	}
	lock, err := lockExclusionDirectory(ctx, root, dir)
	if err != nil {
		return errors.Join(transactionLockError(gitExclusionMetadata, err), dir.Close(), root.Close())
	}
	if err := ctx.Err(); err != nil {
		return errors.Join(err, closeExclusionLock(lock), dir.Close(), root.Close())
	}
	if err := layout.verifyExclusion(project, root); err != nil {
		return errors.Join(err, closeExclusionLock(lock), dir.Close(), root.Close())
	}
	claim.root, claim.directory, claim.lockFile, claim.layout = root, dir, lock, layout
	return nil
}

func readGitExclusionFence(root *os.Root) (gitExclusionFence, fileSnapshot, error) {
	snapshot, err := snapshotFileLimit(root, gitExclusionJournal, maxGitExclusionFenceBytes)
	if err != nil {
		return gitExclusionFence{}, fileSnapshot{}, gitMetadata("read Git recovery record", gitFence, "", err)
	}
	if !snapshot.exists {
		return gitExclusionFence{}, snapshot, nil
	}
	malformed := diagnostic.WithAdvice(errors.New("invalid Git recovery record beside info/exclude"), "preserve it and restore the original valid private record before retrying")
	var header *struct {
		SchemaVersion int `json:"schema_version"`
	}
	if err := json.Unmarshal(snapshot.content, &header); err != nil || header == nil {
		return gitExclusionFence{}, snapshot, malformed
	}
	switch header.SchemaVersion {
	case 1, gitExclusionFenceVersion, vendorCleanupFenceVersion:
	default:
		return gitExclusionFence{}, snapshot, diagnostic.WithAdvice(fmt.Errorf("unsupported Git recovery record schema_version %d", header.SchemaVersion), "preserve it and use an ACR reader that supports the recorded version (for an unversioned draft, follow docs/realization.md)")
	}
	var fence gitExclusionFence
	if snapshot.mode != 0o600 || json.Unmarshal(snapshot.content, &fence) != nil ||
		fence.Retirement != "" && (fence.SchemaVersion != gitExclusionFenceVersion || fence.Registration == (gitFenceRegistration{})) ||
		!validFenceDirectory(fence.Project) || !validFenceDirectory(fence.Common) || !validFenceDirectory(fence.Info) ||
		!fenceBasename(fence.Journal) || strings.HasPrefix(fence.Journal, ".") ||
		!fence.Registration.valid(fence.Common.Path) || fence.Exclude == nil || !fence.Exclude.valid(maxTargetBytes) ||
		fence.Receipt != nil && (!fence.Receipt.valid(maxGitExcludeReceiptBytes) ||
			fence.Receipt.Exists && decodeGitSeparatorReceipt(fence.Receipt.Bytes) == (gitSeparatorReceipt{})) {
		return gitExclusionFence{}, snapshot, malformed
	}
	if fence.Retirement != "" {
		proof, err := fence.retirementDigest(false)
		if err != nil {
			return gitExclusionFence{}, snapshot, malformed
		}
		if proof != fence.Retirement {
			draft, err := fence.retirementDigest(true)
			if err != nil || draft != fence.Retirement {
				return gitExclusionFence{}, snapshot, malformed
			}
			fence.draftRetirement = true
		}
	}
	canonical, err := json.Marshal(fence)
	if err != nil || !bytes.Equal(canonical, snapshot.content) {
		return gitExclusionFence{}, snapshot, malformed
	}
	return fence, snapshot, nil
}

// Domain-separate proof from the draft that did not sync owner rollback.
// The draft digest is recognized only to keep its evidence fenced.
func (fence gitExclusionFence) retirementDigest(draft bool) (string, error) {
	fence.Retirement = ""
	record, err := json.Marshal(fence)
	if err != nil {
		return "", err
	}
	if !draft {
		record = append(record, "\nacr:durable-owner-rollback"...)
	}
	return contentHash(record), nil
}

func validFenceDirectory(directory gitFenceDirectory) bool {
	return filepath.IsAbs(directory.Path) && filepath.Clean(directory.Path) == directory.Path && directory.Inode != 0 &&
		!strings.ContainsAny(directory.Path, "\x00\r\n")
}

func fenceBasename(name string) bool {
	return ValidateTargetPath(name) == nil && filepath.Base(name) == name
}

func (claim *gitExclusionClaim) acquire(ctx context.Context, project *os.Root, layout gitLayout, recoveryID string) error {
	alreadyHeld := claim.root != nil
	if err := claim.lock(ctx, project, layout); err != nil || alreadyHeld {
		return err
	}
	if claim.probeOnly {
		if _, err := claim.root.Lstat(gitExclusionJournal); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return errGitExclusionNeedsRecovery
	}
	fence, snapshot, err := readGitExclusionFence(claim.root)
	if err != nil {
		return claim.fenceRefused(snapshot, "cannot read the claim", err)
	}
	if !snapshot.exists {
		return nil
	}
	return claim.decideFence(ctx, project, recoveryID, fence, snapshot, false)
}

func (claim *gitExclusionClaim) fenceBusy(snapshot fileSnapshot, detail string, advice ...string) error {
	busy := &TransactionBusyError{Path: gitExclusionMetadata, fence: true}
	if snapshot.hash != "" {
		detail = fmt.Sprintf("Git recovery record %s: %s", snapshot.hash, detail)
	}
	err := diagnostic.WithAdvice(busy, detail)
	for _, fix := range advice {
		err = diagnostic.WithAdvice(err, fix)
	}
	return err
}

func (claim *gitExclusionClaim) fenceRefused(snapshot fileSnapshot, detail string, err error, advice ...string) error {
	return fmt.Errorf("%w: %w", claim.fenceBusy(snapshot, detail, advice...), err)
}

// fenceOwner returns the selected root for its own journal or an open, verified
// recorded owner. The caller closes a separately opened owner.
func (claim *gitExclusionClaim) fenceOwner(ctx context.Context, selected *os.Root, fence gitExclusionFence, repo gitFenceRepository) (_ *os.Root, worktree string, err error) {
	info, err := rootTransactionInfo(selected, ".")
	if err != nil {
		return nil, "", gitMetadata("inspect Git exclusion owner", gitWorktree, "", err)
	}
	if fence.Project.matches(info) {
		if repo.registration != fence.Registration {
			return nil, "", gitMetadata("verify the owning project", gitRegistration, gitChanged, nil)
		}
		return selected, filepath.Dir(claim.layout.marker.path), nil
	}

	info, err = namedTransactionInfo(fence.Project.Path, false)
	if errors.Is(err, os.ErrNotExist) || err == nil && info.Mode().IsRegular() {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", gitMetadata("inspect recorded Git exclusion owner", gitWorktree, "", err)
	}
	if !info.IsDir() {
		return nil, "", diagnostic.WithAdvice(errors.New("recorded Git exclusion owner path contains a symlink or special file"), "preserve it and locate the matching owner")
	}
	if !fence.Project.matches(info) {
		return nil, "", nil
	}
	owner, err := os.OpenRoot(fence.Project.Path)
	if err != nil {
		return nil, "", gitMetadata("open the owning project", gitWorktree, "", err)
	}
	defer func() {
		if err != nil {
			owner.Close()
		}
	}()
	layout, err := requireGitLayout(ctx, owner)
	if err != nil {
		return nil, "", err
	}
	if !fence.Project.matches(layout.project.info) {
		return nil, "", gitMetadata("verify the owning project", gitWorktree, gitChanged, nil)
	}
	ownerRepo, err := claim.repository(owner, layout)
	if err != nil {
		return nil, "", err
	}
	if err := fence.checkRepository(ownerRepo); err != nil {
		return nil, "", err
	}
	if ownerRepo.registration != fence.Registration {
		return nil, "", gitMetadata("verify the owning project", gitRegistration, gitChanged, nil)
	}
	return owner, filepath.Dir(layout.marker.path), nil
}

func (claim *gitExclusionClaim) checkExactFence(original fileSnapshot) error {
	current, err := snapshotFileLimit(claim.root, gitExclusionJournal, maxGitExclusionFenceBytes)
	if err != nil {
		return err
	}
	if !matchesGitSnapshot(original, current) {
		return diagnostic.WithAdvice(errors.New("Git recovery record changed"), "review the current recovery record before retrying")
	}
	return nil
}

func (claim *gitExclusionClaim) publishJournal(ctx context.Context, manifest journalManifest, project *os.Root) error {
	for _, entry := range manifest.Entries {
		if !entry.GitExclusion {
			continue
		}
		if claim.root == nil || claim.root.Name() != entry.PhysicalRoot || entry.PhysicalPath != gitExcludeName || entry.ExclusionEdit == nil {
			return gitMetadata("verify the transaction claim", gitExclude, gitChanged, nil)
		}
		if err := ctx.Err(); err != nil {
			return gitMetadata("verify the Git exclusion journal owner", gitWorktree, "", err)
		}
		repo, err := claim.repository(project, claim.layout)
		if err != nil {
			return err
		}
		device, inode, ok := filesystemIdentity(claim.layout.project.info)
		owner := gitFenceDirectory{claim.layout.project.path, device, inode}
		if !ok || !validFenceDirectory(owner) {
			return gitMetadata("identify the Git exclusion journal owner", gitWorktree, gitInvalid, nil)
		}
		fence := gitExclusionFence{
			SchemaVersion: gitExclusionFenceVersion, Project: owner, Journal: manifest.ID,
			Common: repo.common, Info: repo.info, Registration: repo.registration,
		}
		if manifest.supportsVendorCleanup() {
			fence.SchemaVersion = vendorCleanupFenceVersion
		}
		before, err := snapshotFile(claim.root, "exclude")
		if err != nil {
			return err
		}
		if before.exists != entry.BeforeExists || before.hash != entry.BeforeHash || int64(len(before.content)) != entry.BeforeSize ||
			uint32(before.mode) != entry.BeforeMode || before.generation != entry.ExclusionEdit.BeforeGeneration {
			return diagnostic.WithAdvice(fmt.Errorf("%s changed before publishing the Git recovery record", gitExcludePath), "keep it stable and retry")
		}
		if before.exists {
			if err := preflightRollbackFile(claim.root, gitExcludeName, before.mode, before.generation, before.security); err != nil {
				return fmt.Errorf("preflight %s: %w", gitExcludePath, err)
			}
		}
		fence.Exclude = fenceImage(before)
		if receipt := entry.ExclusionEdit.Receipt; receipt != nil {
			before, err := snapshotFile(claim.root, gitExcludeReceipt)
			if err != nil {
				return err
			}
			if !matchesReceiptBefore(receipt, before) {
				return diagnostic.WithAdvice(fmt.Errorf("%s changed before publishing the Git recovery record", gitExcludeReceiptPath), "keep it stable and retry")
			}
			if before.exists {
				if err := preflightRollbackFile(claim.root, gitExcludeReceipt, before.mode, before.generation, before.security); err != nil {
					return fmt.Errorf("preflight %s: %w", gitExcludeReceiptPath, err)
				}
			}
			fence.Receipt = fenceImage(before)
		}
		encoded, err := json.Marshal(fence)
		if err != nil {
			return fmt.Errorf("encode Git recovery record: %w", err)
		}
		if len(encoded) > maxGitExclusionFenceBytes {
			return diagnostic.WithAdvice(fmt.Errorf("Git recovery record is too large"), fmt.Sprintf("reduce the size of %s and retry", gitExcludePath))
		}
		if err := replaceFileAtomic(claim.root, gitExclusionJournal, encoded, 0o600, func() error {
			if err := verifyGitProject(project); err != nil {
				return err
			}
			if _, err := claim.root.Lstat(gitExclusionJournal); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return err
				}
				return diagnostic.WithAdvice(errors.New("a recovery record appeared while preparing the transaction"), "preserve it and retry")
			}
			return nil
		}, nil); err != nil {
			return fmt.Errorf("publish Git recovery record: %w", err)
		}
		claim.hasJournal = true
		return claim.sync()
	}
	return nil
}

func (claim *gitExclusionClaim) clearJournal() error {
	if err := claim.root.Remove(gitExclusionJournal); err != nil {
		return fmt.Errorf("remove Git recovery record: %w", diagnostic.FilesystemCause(err))
	}
	claim.hasJournal = false
	transactionRenameHook(gitExclusionJournal)
	return claim.sync()
}

var gitExclusionDirectorySync = syncTransactionDirectory

func (claim *gitExclusionClaim) sync() error {
	if err := gitExclusionDirectorySync(claim.directory); err != nil {
		return fmt.Errorf("sync Git exclusion metadata: %w", diagnostic.FilesystemCause(err))
	}
	return nil
}

func (claim *gitExclusionClaim) close() error {
	if claim.root == nil {
		return nil
	}
	return errors.Join(closeExclusionLock(claim.lockFile), claim.directory.Close(), claim.root.Close())
}

func closeExclusionLock(lock *os.File) error {
	if lock == nil {
		return nil // Closing the Unix directory releases its lock.
	}
	return lock.Close()
}
