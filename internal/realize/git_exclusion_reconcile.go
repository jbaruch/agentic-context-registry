package realize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

type gitFenceRepository struct {
	common, info gitFenceDirectory
	registration gitFenceRegistration
}

func (claim *gitExclusionClaim) repository(project *os.Root, layout gitLayout) (gitFenceRepository, error) {
	if err := layout.verifyExclusion(project, claim.root); err != nil {
		return gitFenceRepository{}, err
	}
	locked, err := transactionFileInfo(claim.directory)
	if err != nil {
		return gitFenceRepository{}, gitMetadata("inspect the locked Git exclusion directory", gitExclude, "", err)
	}
	if !layout.info.matches(locked) {
		return gitFenceRepository{}, gitMetadata("verify the locked Git exclusion directory", gitExclude, gitChanged, nil)
	}
	repo := gitFenceRepository{common: layout.common, info: layout.info}
	if layout.linked {
		repo.registration = gitFenceRegistration{layout.private, layout.worktreeID}
		if !repo.registration.valid(layout.common.Path) {
			return gitFenceRepository{}, gitMetadata("verify Git worktree registration", gitRegistration, gitInvalid, nil)
		}
		if err := layout.verifyBacklink(project); err != nil {
			return gitFenceRepository{}, err
		}
	}
	return repo, nil
}

func (layout gitLayout) verifyBacklink(project *os.Root) (err error) {
	defer func() {
		if bindingErr := verifyGitProject(project); bindingErr != nil {
			err = bindingErr
		}
	}()
	const operation = "verify Git worktree registration"
	admin, err := os.OpenRoot(layout.private.Path)
	if err != nil {
		return gitMetadata(operation, gitRegistration, "", err)
	}
	defer admin.Close()
	info, err := rootTransactionInfo(admin, ".")
	if err != nil {
		return gitMetadata(operation, gitRegistration, "", err)
	}
	if !layout.private.matches(info) {
		return gitMetadata(operation, gitRegistration, gitChanged, nil)
	}
	backlink, err := snapshotFileLimit(admin, "gitdir", 64<<10)
	if err != nil {
		return gitMetadata(operation, gitRegistration, "", err)
	}
	name := strings.TrimSuffix(string(backlink.content), "\n")
	if name == "" || strings.ContainsAny(name, "\x00\r\n") {
		return gitMetadata(operation, gitRegistration, gitInvalid, nil)
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(layout.private.Path, name)
	}
	registered, err := namedTransactionLstat(name)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
			return gitMetadata(operation, gitRegistration, gitStale, err)
		}
		return gitMetadata(operation, gitRegistration, "", err)
	}
	if !registered.Mode().IsRegular() || !layout.marker.matches(registered) {
		return gitMetadata(operation, gitRegistration, gitStale, nil)
	}
	return layout.verify(project)
}

func (registration gitFenceRegistration) valid(common string) bool {
	if registration == (gitFenceRegistration{}) {
		return true // Primary worktree, with no linked registration to reconcile.
	}
	name := filepath.Base(registration.Path)
	if !validFenceDirectory(registration.gitFenceDirectory) || !fenceBasename(name) ||
		filepath.Dir(registration.Path) != filepath.Join(common, "worktrees") {
		return false
	}
	identity, ok := strings.CutPrefix(registration.WorktreeID, "linked:"+name+":")
	parts := strings.Split(identity, ":")
	if !ok || len(parts) != 3 {
		return false
	}
	_, deviceErr := strconv.ParseInt(parts[0], 10, 64)
	inode, inodeErr := strconv.ParseUint(parts[1], 10, 64)
	_, stampErr := strconv.ParseInt(parts[2], 10, 64)
	return deviceErr == nil && inodeErr == nil && inode != 0 && stampErr == nil
}

func (fence gitExclusionFence) checkRepository(repo gitFenceRepository) error {
	if repo.common != fence.Common || repo.info != fence.Info {
		return diagnostic.WithAdvice(errors.New("Git recovery record belongs to a different repository or exclusion directory"), "preserve it and restore the original Git metadata before retrying")
	}
	return nil
}

// Git preserves the administrative slot on worktree move. Its absence from
// the same common directory, where we observed it at publication, is needed
// in addition to the original project no longer identifying the owner.
// These observations do not prove physical removal of the worktree.
func (fence gitExclusionFence) registrationAbsent(repo gitFenceRepository) (bool, error) {
	if fence.Registration == (gitFenceRegistration{}) {
		return false, nil
	}
	root, err := os.OpenRoot(repo.common.Path)
	if err != nil {
		return false, gitMetadata("reopen the Git worktree registry", gitRegistration, "", err)
	}
	defer root.Close()
	common, err := rootTransactionInfo(root, ".")
	if err != nil {
		return false, gitMetadata("verify the Git worktree registry", gitRegistration, "", err)
	}
	if !repo.common.matches(common) {
		return false, diagnostic.WithAdvice(errors.New("Git worktree registry changed"), "keep Git metadata stable and retry")
	}
	registry, err := rootTransactionInfo(root, "worktrees")
	if err == nil && !registry.IsDir() {
		return false, diagnostic.WithAdvice(errors.New("Git worktree registry is not a real directory"), "repair the Git metadata before retrying")
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, gitMetadata("inspect the Git worktree registry", gitRegistration, "", err)
	}
	if err == nil {
		slot := path.Join("worktrees", filepath.Base(fence.Registration.Path))
		if registration, err := rootTransactionInfo(root, slot); err == nil {
			if !registration.IsDir() {
				return false, diagnostic.WithAdvice(errors.New("the recorded Git registration is not a real directory"), "repair the Git metadata before retrying")
			}
			// Even a reused slot cannot prove absence. Never mistake an edited
			// or corrupt registration for Git having removed the owner.
			if !fence.Registration.matches(registration) {
				return false, diagnostic.WithAdvice(errors.New("the recorded Git registration no longer matches the recorded owner"), "resolve the registration discrepancy before retrying")
			}
			commondir, err := rootTransactionInfo(root, path.Join(slot, "commondir"))
			if err != nil {
				return false, gitMetadata("verify the recorded Git registration", gitCommonMarker, "", err)
			}
			id, err := gitWorktreeIdentity(fence.Registration.Path, true, commondir)
			if err != nil || id != fence.Registration.WorktreeID {
				return false, diagnostic.WithAdvice(errors.New("the recorded Git registration no longer has the recorded worktree identity"), "repair the registration before retrying")
			}
			return false, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return false, gitMetadata("inspect the recorded Git registration", gitRegistration, "", err)
		}
		// Git retains the slot name on move. A directory with the same
		// identity under another name contradicts absence rather than proving it.
		slots, err := root.Open("worktrees")
		if err != nil {
			return false, gitMetadata("open the Git worktree registry", gitRegistration, "", err)
		}
		defer slots.Close()
		current, err := slots.Stat()
		if err != nil || !sameTransactionFile(registry, current) {
			return false, diagnostic.WithAdvice(errors.New("Git worktree registry changed"), "keep Git metadata stable and retry")
		}
		for {
			entries, err := slots.ReadDir(64)
			if err != nil && !errors.Is(err, io.EOF) {
				return false, gitMetadata("read the Git worktree registry", gitRegistration, "", err)
			}
			for _, entry := range entries {
				discrepancy := diagnostic.WithAdvice(errors.New("the recorded Git registration slot or directory identity still exists"), "resolve the registration discrepancy before retrying")
				if filepath.Base(slot) == entry.Name() {
					return false, discrepancy
				}
				if !entry.IsDir() {
					continue
				}
				info, statErr := rootTransactionInfo(root, path.Join("worktrees", entry.Name()))
				if statErr != nil {
					return false, gitMetadata("inspect a Git worktree registration", gitRegistration, "", statErr)
				}
				if fence.Registration.matches(info) {
					return false, discrepancy
				}
			}
			if errors.Is(err, io.EOF) {
				break
			}
		}
	}
	project, err := namedTransactionLstat(fence.Project.Path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, gitMetadata("inspect the recorded Git exclusion owner", gitWorktree, "", err)
	}
	if fence.Project.matches(project) || !project.IsDir() && !project.Mode().IsRegular() {
		return false, diagnostic.WithAdvice(errors.New("the recorded project may still exist but its Git registration is missing"), "locate the owner and restore its registration")
	}
	return true, nil
}

const exclusionRetirementPrefix = ".retiring-exclusion-"

const (
	draftRetirementDetail = "draft retirement proof cannot certify durable rollback"
	draftRetirementAdvice = "preserve the recovery record and any journal and refer it to the Factory judge"
)

func fenceJournalExists(root *os.Root, name string) (bool, error) {
	journal := path.Join(transactionDirectory, name)
	if err := ValidateParentDirectories(root, journal); err != nil {
		return false, err
	}
	info, err := rootTransactionInfo(root, journal)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, gitMetadata("inspect the Git exclusion journal", gitFence, "", err)
	}
	if !info.IsDir() {
		return false, diagnostic.WithAdvice(errors.New("expected a real Git exclusion journal directory"), "preserve the records and restore the original journal before retrying")
	}
	return true, nil
}

func pendingFenceJournal(root *os.Root, id string) (string, error) {
	canonical, err := fenceJournalExists(root, id)
	if err != nil {
		return "", err
	}
	committedName := committedVendorPrefix + id
	committed, err := fenceJournalExists(root, committedName)
	if err != nil {
		return "", err
	}
	switch {
	case canonical && committed:
		return "", diagnostic.WithAdvice(errors.New("both rollback and committed vendor cleanup journals exist"), "preserve both and restore the original records before retrying")
	case canonical:
		return id, nil
	case committed:
		return committedName, nil
	default:
		return "", nil
	}
}

// decideFence is the shared ownership decision. Ordinary acquisition may
// recover a verified live owner, but only explicit reconciliation can discard
// the terminal proof after that linked registration is gone.
func (claim *gitExclusionClaim) decideFence(ctx context.Context, selected *os.Root, recoveryID string, fence gitExclusionFence, original fileSnapshot, reconcile bool) error {
	const pendingOwner = "recover the pending journal in its owning project. Use 'git worktree list' to locate the owner and retry the interrupted mutating command only in the verified owning project. If Git registered a move, retry at that owner's new location"
	busy := func(err error) error {
		return claim.fenceRefused(original, "cannot release the claim", err)
	}
	repo, err := claim.repository(selected, claim.layout)
	if err != nil {
		return busy(err)
	}
	if err := fence.checkRepository(repo); err != nil {
		return claim.fenceBusy(original, err.Error()+". "+movedGitRecoveryGuidance)
	}
	owner, worktree, err := claim.fenceOwner(ctx, selected, fence, repo)
	if err != nil {
		return busy(err)
	}
	if owner != nil {
		ownerPath, survivor := claim.layout.project.path, ""
		if owner != selected {
			defer owner.Close()
			ownerPath = fence.Project.Path
			if repo.registration != fence.Registration {
				survivor = claim.layout.project.path
			}
		}
		pending, err := pendingFenceJournal(owner, fence.Journal)
		if err != nil {
			return busy(err)
		}
		staged, err := fenceJournalExists(owner, exclusionRetirementPrefix+fence.Journal)
		if err != nil {
			return busy(err)
		}
		switch {
		case pending != "" && (fence.Retirement != "" || staged):
			return claim.fenceBusy(original, "live journal contradicts retirement evidence", "preserve the journal and recovery record and restore the original records before retrying")
		case pending != "":
			if !reconcile && owner == selected && recoveryID == fence.Journal {
				claim.hasJournal = true
				return nil
			}
			return claim.fenceBusy(original, pendingOwner+". In that project, run '"+cli.ProjectCommand(ownerPath, "acr", "realize")+"'")
		case fence.draftRetirement && !staged:
			return claim.fenceBusy(original, draftRetirementDetail, draftRetirementAdvice)
		case fence.Retirement != "" && !staged:
			return claim.fenceBusy(original, "Already prepared. The linked worktree still exists.",
				removalSteps(ownerPath, worktree, survivor, original.hash)...)
		case staged:
			return claim.fenceBusy(original, "Preparation was interrupted.", "run "+cli.ProjectCommand(ownerPath, "acr", "prepare-exclusion"))
		case reconcile:
			return claim.fenceBusy(original, "the owning project is still live", "retry the interrupted mutating command only in the verified owning project")
		default:
			// Normal commit/rollback can have retired its journal
			// before retiring its fence. Confirm and sync in the live owner.
			if err := syncRootDirectory(owner, transactionDirectory); err != nil && !errors.Is(err, os.ErrNotExist) {
				return busy(gitMetadata("sync the Git exclusion journal parent before releasing the recovery record", gitFence, "", err))
			}
			if err := verifyGitProject(owner); err != nil {
				return busy(err)
			}
			if owner != selected {
				if err := verifyGitProject(selected); err != nil {
					return busy(err)
				}
			}
			if err := claim.checkExactFence(original); err != nil {
				return busy(err)
			}
			return claim.clearJournal()
		}
	}
	if fence.draftRetirement {
		return claim.fenceBusy(original, draftRetirementDetail, draftRetirementAdvice)
	}
	const unverifiedRegistration = "cannot verify whether the recorded Git registration is absent"
	const registeredOwner = "use 'git worktree list' to locate the matching checkout and retry only in the verified owning project"
	absent, err := fence.registrationAbsent(repo)
	if err != nil {
		return claim.fenceRefused(original, unverifiedRegistration, err, "preserve the journal and recovery record")
	}
	if !absent {
		if fence.Registration == (gitFenceRegistration{}) {
			return claim.fenceBusy(original, "could not verify the primary owning project. "+movedGitRecoveryGuidance)
		}
		if fence.Retirement == "" {
			return claim.fenceBusy(original, pendingOwner)
		}
		return claim.fenceBusy(original, "the recorded Git registration still exists", registeredOwner)
	}
	if fence.Retirement == "" {
		return claim.fenceBusy(original, "the recorded Git registration is absent and ACR has no terminal retirement proof", "preserve the journal and recovery record. Locate the matching checkout or, if possible, restore it and its Git metadata from a trustworthy backup. Retry the interrupted mutating command only in the verified owning project")
	}
	if !reconcile {
		if _, err := claim.verifyFenceBefore(fence, false); err != nil {
			return busy(err)
		}
		return claim.fenceBusy(original, "Git removed the prepared worktree", "run "+reconcileCommand(original.hash, claim.layout.project.path))
	}
	before, err := claim.verifyFenceBefore(fence, true)
	if err != nil {
		return busy(err)
	}
	if err := claim.sync(); err != nil {
		return busy(err)
	}
	if err := claim.layout.resample(ctx, selected); err != nil {
		return busy(err)
	}
	repo, err = claim.repository(selected, claim.layout)
	if err != nil {
		return busy(err)
	}
	if err := fence.checkRepository(repo); err != nil {
		return busy(err)
	}
	absent, err = fence.registrationAbsent(repo)
	if err != nil {
		return claim.fenceRefused(original, unverifiedRegistration, err, "preserve the journal and recovery record")
	}
	if !absent {
		return claim.fenceBusy(original, "the recorded Git registration reappeared", registeredOwner)
	}
	after, err := claim.verifyFenceBefore(fence, false)
	if err != nil {
		return busy(err)
	}
	for i := range before {
		if !matchesGitSnapshot(before[i], after[i]) {
			return claim.fenceBusy(original, "the shared files changed while removing the recovery record", "keep them stable and retry")
		}
	}
	if err := claim.checkExactFence(original); err != nil {
		return busy(err)
	}
	return claim.clearJournal()
}

func (claim *gitExclusionClaim) verifyFenceBefore(fence gitExclusionFence, sync bool) ([2]fileSnapshot, error) {
	var snapshots [2]fileSnapshot
	targets := [...]struct {
		name  string
		image *gitFenceImage
	}{{"exclude", fence.Exclude}, {gitExcludeReceipt, fence.Receipt}}
	for i, target := range targets {
		if target.image == nil {
			continue
		}
		current, err := snapshotFile(claim.root, target.name)
		if err != nil {
			return snapshots, gitMetadata("read the Git exclusion before-state", gitComponent("info/"+target.name), "", err)
		}
		if current.exists != target.image.Exists || uint32(current.mode) != target.image.Mode ||
			!bytes.Equal(current.content, target.image.Bytes) {
			return snapshots, diagnostic.WithAdvice(fmt.Errorf("info/%s does not match the recorded original state", target.name), "preserve the live files and resolve the exact bytes and mode or original absence as described in docs/realization.md")
		}
		if sync && current.exists {
			if err := syncMatchedFile(claim.root, target.name, current.mode, current.generation, current.security); err != nil {
				return snapshots, gitMetadata("sync the Git exclusion before-state", gitComponent("info/"+target.name), "", err)
			}
		}
		current.content = nil
		snapshots[i] = current
	}
	return snapshots, nil
}

// ErrNoPendingExclusion reports that the shared record is already absent.
var ErrNoPendingExclusion = errors.New("there is no pending recovery record here")

// ReconcileGitExclusion retires only the named terminal fence after verifying
// that its linked registration is absent and the shared before-state is intact.
func ReconcileGitExclusion(ctx context.Context, projectDirectory, fenceHash string) (err error) {
	if !validHash(fenceHash) {
		return errors.New("supply the sha256: digest of the reviewed Git recovery record")
	}
	project, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return WrapProjectAccessError("open project directory for recovery record removal", err)
	}
	defer project.Close()
	layout, err := requireGitLayout(ctx, project)
	if errors.Is(err, errGitInfoAbsent) {
		return ErrNoPendingExclusion
	}
	if err != nil {
		return err
	}
	var claim gitExclusionClaim
	defer func() {
		if closeErr := claim.close(); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
	}()
	if err := claim.lock(ctx, project, layout); err != nil {
		return err
	}
	fence, original, err := readGitExclusionFence(claim.root)
	if err != nil {
		return claim.fenceRefused(original, "cannot read the claim", err)
	}
	if !original.exists {
		return ErrNoPendingExclusion
	}
	if original.hash != fenceHash {
		return claim.fenceBusy(original, "the supplied digest does not match the current recovery record", "retry the blocked command to get the current digest")
	}
	return claim.decideFence(ctx, project, "", fence, original, true)
}
