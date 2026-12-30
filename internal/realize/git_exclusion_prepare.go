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

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// removalSteps uses the verified project for its lock and the worktree root for Git.
func removalSteps(project, worktree, survivor, digest string) []string {
	root := diagnostic.SingleQuote(worktree)
	lock := diagnostic.SingleQuote(filepath.Join(project, transactionLockPath))
	return []string{
		"Before removal, inspect tracked, untracked and ignored files:",
		"  git -C " + root + " status --short --ignored --untracked-files=all",
		"Save any files you need outside the worktree, including ignored files. Git can delete them during removal.",
		"If the idle lock remains, stop ACR mutations. Create a private backup directory outside the worktree and set BACKUP_DIR to its absolute path, then run:",
		"  mv -i " + lock + " \"${BACKUP_DIR:?set BACKUP_DIR}/idle-lock\"",
		"From a surviving checkout, if you want to remove this worktree, run:",
		"  git worktree remove " + root,
		"After removal, run from that checkout:",
		"  " + reconcileCommand(digest, survivor),
	}
}

func reconcileCommand(digest, survivor string) string {
	if survivor == "" {
		// The caller will select a surviving checkout after removing this one.
		return "acr reconcile-exclusion " + diagnostic.ShellQuote(digest)
	}
	return cli.ProjectCommand(survivor, "acr", "reconcile-exclusion", digest)
}

// PrepareExclusionRemoval returns the verified next steps only after durable cleanup.
func PrepareExclusionRemoval(ctx context.Context, projectDirectory string, authorize func(string) error) (message string, err error) {
	project, err := claimProject(ctx, projectDirectory)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, project.Close()) }()
	projectClaim, err := project.claimJournal(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, projectClaim.Close()) }()
	claim := &projectClaim.exclusion
	layout, err := requireGitLayout(ctx, projectClaim.project)
	var metadata *GitMetadataError
	if errors.As(err, &metadata) && (metadata.reason == gitNoWorktree || metadata.reason == gitBare) {
		return "", diagnostic.WithAdvice(errors.New("this directory is outside a Git worktree"), "run acr prepare-exclusion only in the linked worktree that reported an interrupted update")
	}
	if errors.Is(err, errGitInfoAbsent) {
		return unpreparedProject(projectClaim)
	}
	if err != nil {
		return "", err
	}
	if err := claim.lock(ctx, projectClaim.project, layout); err != nil {
		return "", err
	}
	fence, original, err := readGitExclusionFence(claim.root)
	if err != nil {
		return "", claim.fenceRefused(original, "cannot read the claim", err)
	}
	if !original.exists {
		return unpreparedProject(projectClaim)
	}
	if fence.Registration == (gitFenceRegistration{}) {
		return "", claim.fenceBusy(original, "preparation requires the linked worktree that owns the recovery record")
	}
	verifyOwner := func() error {
		repo, err := claim.repository(projectClaim.project, layout)
		if err != nil {
			return err
		}
		if err := fence.checkRepository(repo); err != nil {
			return err
		}
		if !fence.Project.matches(layout.project.info) || repo.registration != fence.Registration {
			return diagnostic.WithAdvice(errors.New("preparation requires the matching owner and its original Git registration"), "locate or restore them before retrying")
		}
		return nil
	}
	if err := verifyOwner(); err != nil {
		return "", claim.fenceRefused(original, "cannot verify the original owner", err)
	}
	parent := filepath.Join(projectDirectory, transactionDirectory)
	canonicalDir := filepath.Join(parent, fence.Journal)
	stagedName := exclusionRetirementPrefix + fence.Journal
	retiredDir := filepath.Join(parent, stagedName)
	cleanupName := ".staging-complete-" + fence.Journal
	cleanupDir := filepath.Join(parent, cleanupName)

	live, err := pendingFenceJournal(projectClaim.project, fence.Journal)
	if err != nil {
		return "", claim.fenceBusy(original, err.Error())
	}
	canonical := live == fence.Journal
	staged, err := fenceJournalExists(projectClaim.project, stagedName)
	if err != nil {
		return "", claim.fenceBusy(original, err.Error())
	}
	cleanup, err := fenceJournalExists(projectClaim.project, cleanupName)
	if err != nil {
		return "", claim.fenceBusy(original, err.Error())
	}
	if cleanup && (canonical || staged) {
		evidenceDir := retiredDir
		if canonical {
			evidenceDir = canonicalDir
		}
		return "", claim.fenceBusy(original, fmt.Sprintf("conflicting journal directories %q and %q", evidenceDir, cleanupDir), "preserve both and restore the original records before retrying")
	}
	if canonical && (fence.Retirement != "" || staged) {
		return "", claim.fenceBusy(original, fmt.Sprintf("live journal %q contradicts retirement evidence at %q or in the recovery record", canonicalDir, retiredDir), "preserve the original records before retrying")
	}
	_, err = inspectTransactionDirectory(projectClaim.project.Name(), projectClaim.directory)
	var pending *PendingTransactionError
	if err != nil && !(canonical && errors.As(err, &pending) && pending.ID == fence.Journal) {
		return "", err
	}
	if !canonical && !staged && fence.Retirement == "" {
		if cleanup {
			return "", claim.fenceBusy(original, fmt.Sprintf("cleanup directory %q lacks terminal retirement proof", cleanupDir), "preserve it and restore the original records before retrying")
		}
		return "", claim.fenceBusy(original, fmt.Sprintf("the matching journal is missing at %q and %q", canonicalDir, retiredDir), "restore it before preparing this worktree for removal")
	}
	if !canonical && !staged && fence.draftRetirement {
		return "", claim.fenceBusy(original, draftRetirementDetail, draftRetirementAdvice+fmt.Sprintf(" (matching journal absent at %q and %q)", canonicalDir, retiredDir))
	}
	if canonical || staged {
		journalDir := retiredDir
		if canonical {
			journalDir = canonicalDir
		}
		manifestPath := filepath.Join(journalDir, journalManifestFilename)
		manifest, err := loadJournalAt(manifestPath, fence.Journal)
		if err != nil {
			return "", fmt.Errorf("%w: %w", diagnostic.WithAdvice(fmt.Errorf("read journal evidence at %q", manifestPath), "preserve the owner, its Git registration, journal and recovery record and refer to the Factory judge if original journal evidence is unavailable"), err)
		}
		if !fence.matchesJournal(manifest) {
			return "", claim.fenceBusy(original, fmt.Sprintf("journal %q does not agree with the recorded original files", manifestPath), "restore the original records before retrying")
		}
		if canonical {
			if err := authorize(projectDirectory); err != nil {
				return "", err
			}
			claim.hasJournal, claim.preparing = true, &fence
			if err := recoverJournal(ctx, projectClaim, fence.Journal); err != nil {
				return "", err
			}
			staged = true
		} else {
			// Both an unsealed stage and a visible proof may be left by
			// an interrupted attempt. Neither permits replaying writes.
			projectRoot, err := os.OpenRoot(projectDirectory)
			if err != nil {
				return "", WrapProjectAccessError("open project directory to verify retired rollback", err)
			}
			verifyErr := verifyAndSyncOwnerRollback(projectRoot, stagedName, manifest)
			if err := errors.Join(verifyErr, projectRoot.Close()); err != nil {
				return "", fmt.Errorf("verify and sync staged rollback in %q: %w", retiredDir, err)
			}
			if _, err := claim.verifyFenceBefore(fence, true); err != nil {
				return "", claim.fenceBusy(original, err.Error())
			}
			if err := claim.sync(); err != nil {
				return "", err
			}
			if err := journalDirectorySync(parent); err != nil {
				return "", fmt.Errorf("sync retired exclusion journal in %q before publishing proof: %w", parent, err)
			}
		}
	} else if _, err := claim.verifyFenceBefore(fence, true); err != nil {
		return "", claim.fenceBusy(original, err.Error())
	}
	digest := original.hash
	sealing := fence.Retirement == "" || fence.draftRetirement
	revalidate := func() error {
		if err := layout.resample(ctx, projectClaim.project); err != nil {
			return err
		}
		if err := verifyOwner(); err != nil {
			return err
		}
		if _, err := inspectTransactionDirectory(projectClaim.project.Name(), projectClaim.directory); err != nil {
			return err
		}
		if staged {
			exists, err := fenceJournalExists(projectClaim.project, stagedName)
			if err != nil {
				return err
			}
			if !exists {
				return diagnostic.WithAdvice(fmt.Errorf("the retired journal at %q disappeared before publication", retiredDir), "restore it before retrying")
			}
		}
		if _, err := claim.verifyFenceBefore(fence, false); err != nil {
			return err
		}
		return claim.checkExactFence(original)
	}
	if sealing {
		fence.SchemaVersion = gitExclusionFenceVersion
		fence.Retirement, err = fence.retirementDigest(false)
		if err != nil {
			return "", fmt.Errorf("bind Git exclusion retirement proof: %w", err)
		}
		encoded, err := json.Marshal(fence)
		if err != nil {
			return "", fmt.Errorf("encode Git exclusion retirement proof: %w", err)
		}
		if len(encoded) > maxGitExclusionFenceBytes {
			return "", diagnostic.WithAdvice(errors.New("Git exclusion retirement proof exceeds the record size limit"), "preserve the original recovery record")
		}
		if err := replaceFileAtomic(claim.root, gitExclusionJournal, encoded, 0o600, revalidate, nil); err != nil {
			return "", claim.fenceBusy(original, fmt.Sprintf("publish Git exclusion retirement proof: %v", err))
		}
		digest = contentHash(encoded)
		transactionRenameHook("exclusion-retirement-proof")
	} else if err := revalidate(); err != nil {
		return "", claim.fenceBusy(original, err.Error())
	}
	if err := claim.sync(); err != nil {
		return "", err
	}
	if staged {
		// Proof is durable. Keep the evidence intact until the rename to
		// disposable residue is durable too, so retries never need a
		// manifest that recursive deletion may already have removed.
		exists, err := fenceJournalExists(projectClaim.project, cleanupName)
		if err != nil {
			return "", claim.fenceBusy(original, err.Error())
		}
		if exists {
			return "", claim.fenceBusy(original, fmt.Sprintf("conflicting journal directories %q and %q", retiredDir, cleanupDir), "preserve both and restore the original records before retrying")
		}
		if err := journalRename(retiredDir, cleanupDir); err != nil {
			return "", fmt.Errorf("rename retired exclusion journal %q for cleanup at %q: %w", retiredDir, cleanupDir, err)
		}
		cleanup = true
	}
	if cleanup {
		if err := journalDirectorySync(parent); err != nil {
			return "", fmt.Errorf("sync transaction parent %q before removing cleanup directory %q: %w", parent, cleanupDir, err)
		}
		if err := os.RemoveAll(cleanupDir); err != nil {
			return "", fmt.Errorf("remove retired exclusion journal cleanup directory %q: %w", cleanupDir, err)
		}
	}
	if err := journalDirectorySync(parent); err != nil {
		return "", fmt.Errorf("sync transaction parent %q to confirm exclusion journal cleanup: %w", parent, err)
	}
	status := "Rolled back the interrupted update."
	if !sealing {
		status = "Already prepared. There is no update left to roll back."
	}
	return status + "\n" + strings.Join(removalSteps(layout.project.path, filepath.Dir(layout.marker.path), "", digest), "\n"), nil
}

func unpreparedProject(claim *transactionClaim) (string, error) {
	if _, err := inspectTransactionDirectory(claim.project.Name(), claim.directory); err != nil {
		return "", err
	}
	return "There is no interrupted update here to prepare. Nothing was written.", nil
}

func (fence gitExclusionFence) matchesJournal(manifest journalManifest) bool {
	if manifest.ID != fence.Journal {
		return false
	}
	for _, entry := range manifest.Entries {
		if !entry.GitExclusion || entry.ExclusionEdit == nil {
			continue
		}
		if entry.PhysicalRoot != fence.Info.Path || entry.BeforeExists != fence.Exclude.Exists ||
			entry.BeforeSize != int64(fence.Exclude.Size) || entry.BeforeHash != fence.Exclude.Hash || entry.BeforeMode != fence.Exclude.Mode {
			return false
		}
		receipt := entry.ExclusionEdit.Receipt
		if fence.Receipt == nil || receipt == nil {
			return fence.Receipt == nil && receipt == nil
		}
		return fence.Receipt.Exists == (len(receipt.Before) != 0) && uint32(receipt.BeforeMode) == fence.Receipt.Mode &&
			bytes.Equal(receipt.Before, fence.Receipt.Bytes)
	}
	return false
}
