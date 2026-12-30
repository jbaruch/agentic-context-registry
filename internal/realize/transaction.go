package realize

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Mode selects dry-run, normal application, or drift-check behavior.
type Mode string

const (
	ModeDryRun Mode = "dry-run"
	ModeApply  Mode = "apply"
	ModeCheck  Mode = "check"
)

// Finalizer persists the planned ledger and any related project state. It must
// be transactional itself: returning an error means it left persistent state
// unchanged. Filesystem changes are rolled back when it fails. It runs under
// the project claim and must not start another project transaction. Use
// RunStateFiles to persist dependency state with the native outputs.
type Finalizer func(Ledger) error

// StateFile is project state journaled with native outputs.
// State paths bypass adapter target validation but remain subject to the same
// before-image journal and atomic writer as native outputs.
type StateFile struct {
	Path    string
	Content []byte
	Mode    uint32
	// Before fields bind preparation to the exact state read by the caller.
	BeforeExists  bool
	BeforeContent []byte
	BeforeMode    uint32
	// AfterApply renders checkout evidence after native renames establish the
	// final file metadata, or before journaling when the native plan has no
	// changes. The root is borrowed for the duration of the callback. Only the
	// local applied receipt may use it.
	AfterApply func(*os.Root) ([]byte, error)
	// AppliedReceiptState uses the same deferred write with native mkdir evidence.
	afterApplyWithDirectories func(*os.Root, []directoryBinding) ([]byte, error)
}

// StateFinalizer prepares project state from the planned ledger before apply.
// The applied receipt may defer rendering until native writes finish.
type StateFinalizer func(Ledger) ([]StateFile, error)

// beforeApplyClaim lets tests coordinate a rival before authoritative planning.
var beforeApplyClaim = func() {}

// Engine owns planning and transactional application.
type Engine struct {
	retry       string
	planner     *Planner
	claimOps    *transactionClaimOps
	checkInputs func() error
}

// NewEngine constructs the production realization engine.
func NewEngine() *Engine {
	return &Engine{planner: NewPlanner()}
}

// WithInputCheck returns an engine scoped to one realization. Apply verifies
// the read-only inputs after planning and again before committing the journal.
func (engine Engine) WithInputCheck(check func() error) *Engine {
	engine.checkInputs = check
	return &engine
}

// WithRecoveryCommand supplies the calling application's scoped retry.
func (engine Engine) WithRecoveryCommand(retry string) *Engine {
	engine.retry = retry
	return &engine
}

// WithExclusionCleanupPreview includes stale worktree blocks in a read-only plan.
func (engine Engine) WithExclusionCleanupPreview() *Engine {
	planner := *engine.planner
	planner.previewCleanup = true
	engine.planner = &planner
	return &engine
}

func newEngine(planner *Planner) *Engine {
	return &Engine{planner: planner}
}

// Run plans complete adapter intents and executes the selected mode. retained
// is forwarded verbatim to Planner.Plan; see its contract for the optional
// ledger of targets owned outside this invocation.
func (engine *Engine) Run(projectDirectory string, current Ledger, intents []Intent, mode Mode, finalize Finalizer, retained ...Ledger) (Plan, error) {
	return engine.run(context.Background(), projectDirectory, current, Ledger{}, intents, mode, finalize, nil, nil, retained...)
}

// RunStateFiles prepares state bytes before applying anything so native
// outputs, agents.yaml, and registry.lock share one crash-recoverable journal.
// applied supplies comparison evidence separately from authoritative current
// ownership. An empty ledger supplies no additional acceptable prior tuples.
func (engine *Engine) RunStateFiles(ctx context.Context, projectDirectory string, current, applied Ledger, intents []Intent, mode Mode, finalize StateFinalizer, retained ...Ledger) (Plan, error) {
	return engine.run(ctx, projectDirectory, current, applied, intents, mode, nil, finalize, nil, retained...)
}

// ApplyStateFilesWithVendorTrees promotes new vendor packages in the same
// transaction as native outputs and state. Callers compile from verified
// source packages before the trees exist at their persistent destinations.
// planVendors runs under the mutation claim after recovery, which can remove
// trees that were present earlier.
func (engine *Engine) ApplyStateFilesWithVendorTrees(ctx context.Context, projectDirectory string, current, applied Ledger, intents []Intent, finalize StateFinalizer, planVendors func() (VendorTreeChanges, error), retained ...Ledger) (Plan, error) {
	return engine.run(ctx, projectDirectory, current, applied, intents, ModeApply, nil, finalize, planVendors, retained...)
}

func (engine *Engine) run(ctx context.Context, projectDirectory string, current, applied Ledger, intents []Intent, mode Mode, legacy Finalizer, stateFinalizer StateFinalizer, planVendors func() (VendorTreeChanges, error), retained ...Ledger) (_ Plan, err error) {
	root, err := OpenProjectRoot(projectDirectory)
	if err != nil {
		return Plan{}, err
	}
	defer root.Close()
	return engine.runRoot(ctx, root, nil, current, applied, intents, mode, legacy, stateFinalizer, planVendors, retained...)
}

// RunRootStateFiles keeps planning, recovery and publication in the checkout
// whose state and native instructions supplied these intents.
func (engine *Engine) RunRootStateFiles(ctx context.Context, root *os.Root, current, applied Ledger, intents []Intent, mode Mode, finalize StateFinalizer, retained ...Ledger) (Plan, error) {
	return engine.runRoot(ctx, root, nil, current, applied, intents, mode, nil, finalize, nil, retained...)
}

// ApplyRootStateFilesWithVendorTrees binds the vendor changes to the same
// opened checkout as the state and native targets.
func (engine *Engine) ApplyRootStateFilesWithVendorTrees(ctx context.Context, root *os.Root, current, applied Ledger, intents []Intent, finalize StateFinalizer, planVendors func() (VendorTreeChanges, error), retained ...Ledger) (Plan, error) {
	return engine.runRoot(ctx, root, nil, current, applied, intents, ModeApply, nil, finalize, planVendors, retained...)
}

// ApplyClaimed uses the same live project and claim that guarded authorized
// recovery and the construction of the apply inputs. A fully converged plan
// needs no journal claim.
func (engine *Engine) ApplyClaimed(ctx context.Context, project *ProjectClaim, current, applied Ledger, intents []Intent, finalize StateFinalizer, planVendors func() (VendorTreeChanges, error), retained ...Ledger) (Plan, error) {
	if err := project.check(); err != nil {
		return Plan{}, err
	}
	return engine.runRoot(ctx, project.Root(), project, current, applied, intents, ModeApply, nil, finalize, planVendors, retained...)
}

// ApplyClaimedVendorState publishes dependency state and uninstall cleanup
// without planning native outputs or touching Git exclusions.
func (engine *Engine) ApplyClaimedVendorState(ctx context.Context, project *ProjectClaim, files []StateFile, removal VendorTreeRemovalPlan) (err error) {
	if len(files) != 2 || files[0].Path != "agents.yaml" || files[1].Path != ".agents/registry.lock" {
		return errors.New("vendor state transaction requires agents.yaml and .agents/registry.lock")
	}
	claim, err := project.claimJournal(ctx, engine.claimOps)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	if _, err := inspectTransactionDirectory(claim.project.Name(), claim.directory); err != nil {
		return err
	}
	if err := cleanStagingTransactions(claim); err != nil {
		return err
	}
	root := project.Root()
	vendors, err := removal.JournalCleanup(root)
	if err != nil {
		return err
	}
	plan := Plan{}
	if err := appendStateOperations(root, &plan, func(Ledger) ([]StateFile, error) { return files, nil }, claim, len(vendors.Cleanups) != 0); err != nil {
		return err
	}
	return engine.applyPlanJournaled(ctx, plan, Ledger{}, nil, vendors, claim)
}

func (engine *Engine) runRoot(ctx context.Context, root *os.Root, project *ProjectClaim, current, applied Ledger, intents []Intent, mode Mode, legacy Finalizer, stateFinalizer StateFinalizer, planVendors func() (VendorTreeChanges, error), retained ...Ledger) (_ Plan, err error) {
	if mode != ModeDryRun && mode != ModeCheck && mode != ModeApply {
		return Plan{}, fmt.Errorf("unsupported realization mode %q", mode)
	}
	tesslManifest, err := liveTesslManifest(root)
	if err != nil {
		return Plan{}, err
	}
	if mode != ModeApply {
		notes, err := InspectRootTransactions(root)
		if err != nil {
			return Plan{}, err
		}
		plan, err := engine.planner.plan(ctx, root, current, applied, intents, nil, retained...)
		if err != nil {
			return Plan{}, err
		}
		plan.TransactionNotes = append(notes, plan.TransactionNotes...)
		if plan.HasConflicts() {
			return plan, engine.conflictError(plan, root.Name(), mode)
		}
		if stateFinalizer != nil {
			if err := appendStateOperations(root, &plan, stateFinalizer, nil, false); err != nil {
				return plan, err
			}
		}
		if tesslManifest {
			if err := ValidateTesslOwnedTargets(plan); err != nil {
				return plan, err
			}
		}
		if err := VerifyProjectRoot(root); err != nil {
			return plan, err
		}
		if mode == ModeCheck && plan.HasChanges() {
			return plan, &ChangesError{Plan: plan}
		}
		return plan, nil
	}

	if err := preflightEnginePaths(root, current, applied, intents, retained); err != nil {
		return Plan{}, err
	}

	prepare := func(claim *transactionClaim, exclusion *gitExclusionClaim) (Plan, VendorTreeChanges, error) {
		var vendors VendorTreeChanges
		if planVendors != nil {
			var err error
			if vendors, err = planVendors(); err != nil {
				return Plan{}, vendors, err
			}
		}
		plan, err := engine.planner.plan(ctx, root, current, applied, intents, exclusion, retained...)
		if err != nil {
			return Plan{}, vendors, err
		}
		if plan.HasConflicts() {
			return plan, vendors, engine.conflictError(plan, root.Name(), mode)
		}
		if stateFinalizer != nil {
			if err := appendStateOperations(root, &plan, stateFinalizer, claim, len(vendors.Cleanups) != 0); err != nil {
				return plan, vendors, err
			}
		}
		if tesslManifest {
			if err := ValidateTesslOwnedTargets(plan); err != nil {
				return plan, vendors, err
			}
		}
		if engine.checkInputs != nil {
			if err := engine.checkInputs(); err != nil {
				return plan, vendors, err
			}
		}
		return plan, vendors, nil
	}
	hasWork := func(plan Plan, vendors VendorTreeChanges) bool {
		return plan.HasChanges() || len(vendors.Installs) != 0 || len(vendors.Retirements) != 0 || len(vendors.Cleanups) != 0
	}

	beforeApplyClaim()
	scoped := project != nil
	if !scoped {
		project, err = claimUnscopedProject(ctx, root)
		if err != nil {
			return Plan{}, err
		}
		defer func() { err = errors.Join(err, project.Close()) }()
	} else if scaffold, idle := project.idleTransactions(); idle {
		probe := gitExclusionClaim{probeOnly: true}
		plan, vendors, err := prepare(nil, &probe)
		guarded := errors.Is(err, errGitExclusionNeedsRecovery)
		if guarded {
			err = nil
		} else if err == nil {
			guarded = hasWork(plan, vendors)
			if !guarded {
				named, stillIdle := project.idleTransactions()
				sameScaffold := scaffold == nil && named == nil ||
					os.SameFile(scaffold, named) && scaffold.ModTime().Equal(named.ModTime())
				guarded = !stillIdle || !sameScaffold
			}
			if !guarded {
				err = project.check()
				if err == nil && probe.root != nil {
					err = probe.layout.verifyExclusion(root, probe.root)
				}
			}
		}
		// Never take the journal claim underneath the shared Git lock.
		if err = errors.Join(err, probe.close()); err != nil || !guarded {
			return plan, err
		}
	}

	claim, err := project.claimJournal(ctx, engine.claimOps)
	if err != nil {
		return Plan{}, err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	if scoped {
		// Recovery was authorized and completed before loading the inputs. Do
		// not recover a journal that appeared afterward against this plan.
		if _, err := inspectTransactionDirectory(claim.project.Name(), claim.directory); err != nil {
			return Plan{}, err
		}
	} else if _, err := recoverPendingTransaction(ctx, claim); err != nil {
		return Plan{}, err
	}
	if err := cleanStagingTransactions(claim); err != nil {
		return Plan{}, err
	}
	plan, vendors, err := prepare(claim, &claim.exclusion)
	if err != nil {
		return plan, err
	}
	if err := claim.verifyProject(); err != nil || !hasWork(plan, vendors) {
		return plan, err
	}
	if legacy == nil && stateFinalizer == nil {
		return plan, errors.New("apply mode requires a transactional ledger finalizer")
	}
	if err := engine.applyPlanJournaled(ctx, plan, current, legacy, vendors, claim); err != nil {
		return plan, err
	}
	return plan, nil
}

func appendStateOperations(root *os.Root, plan *Plan, finalize StateFinalizer, claim *transactionClaim, bindCleanupLock bool) error {
	nativeChanges := plan.HasChanges()
	files, err := finalize(plan.NextLedger)
	if err != nil {
		return fmt.Errorf("prepare realization state: %w", err)
	}
	if claim != nil {
		if err := claim.verifyProject(); err != nil {
			return err
		}
	}
	seen := make(map[string]struct{}, len(files))
	for _, state := range files {
		state.Mode = NativeDataMode(state.Mode)
		afterApply := state.afterApplyWithDirectories
		if state.AfterApply != nil {
			afterApply = func(root *os.Root, _ []directoryBinding) ([]byte, error) { return state.AfterApply(root) }
		}
		if afterApply != nil && state.Path != appliedReceiptPath {
			return fmt.Errorf("deferred state content is only supported for the applied receipt")
		}
		if state.Path != "agents.yaml" && state.Path != ".agents/registry.lock" && state.Path != ".agents/.acr-applied.json" && state.Path != ".agents/.gitignore" {
			return fmt.Errorf("unsupported transactional state path %q", state.Path)
		}
		if _, exists := seen[state.Path]; exists {
			return fmt.Errorf("transactional state path %q is repeated", state.Path)
		}
		seen[state.Path] = struct{}{}
		// Inspect permissions before reading so refusal is deterministic even
		// when the process can read files with no permission bits set.
		if info, err := root.Lstat(state.Path); err == nil && info.Mode().IsRegular() && info.Mode().Perm() == 0 {
			return diagnostic.WithAdvice(fmt.Errorf("transactional state path %q has mode 000", state.Path), "deliberately restore readable permissions and retry realization")
		}
		snapshot, err := snapshotFile(root, state.Path)
		if err != nil {
			return WrapProjectAccessError(fmt.Sprintf("read transactional state path %q", state.Path), err)
		}
		if snapshot.exists && snapshot.mode.Perm() == 0 {
			return diagnostic.WithAdvice(fmt.Errorf("transactional state path %q has mode 000", state.Path), "deliberately restore readable permissions and retry realization")
		}
		if snapshot.exists != state.BeforeExists || !bytes.Equal(snapshot.content, state.BeforeContent) || uint32(snapshot.mode.Perm()) != state.BeforeMode {
			return diagnostic.WithAdvice(fmt.Errorf("%s changed while realization was preparing", state.Path), "retry the command against current checkout state")
		}
		if state.Mode == 0 || state.Mode > 0o777 {
			return fmt.Errorf("transactional state path %q has invalid mode %04o", state.Path, state.Mode)
		}
		if !nativeChanges && afterApply != nil {
			if claim != nil {
				if err := claim.verifyProject(); err != nil {
					return err
				}
			}
			state.Content, err = afterApply(root, nil)
			if err != nil {
				return fmt.Errorf("render realization state %q: %w", state.Path, err)
			}
			if claim != nil {
				if err := claim.verifyProject(); err != nil {
					return err
				}
			}
			afterApply = nil
		}
		afterHash := contentHash(state.Content)
		if afterApply == nil && snapshot.exists && snapshot.hash == afterHash && uint32(snapshot.mode.Perm()) == state.Mode {
			if bindCleanupLock && state.Path == ".agents/registry.lock" {
				plan.retainedCleanupLock = &cleanupLockProof{Hash: afterHash, Mode: state.Mode}
			}
			continue
		}
		kind := OperationCreate
		if snapshot.exists {
			kind = OperationUpdate
		}
		plan.Operations = append(plan.Operations, Operation{
			Kind: kind, Path: state.Path, BeforeHash: snapshot.hash, AfterHash: afterHash,
			Mode: state.Mode, content: append([]byte(nil), state.Content...),
			beforeExists: snapshot.exists, beforeMode: uint32(snapshot.mode.Perm()), stateFile: true,
			afterApply: afterApply,
		})
	}
	sort.SliceStable(plan.Operations, func(i, j int) bool {
		// Metadata evidence must observe every native write in this transaction.
		if (plan.Operations[i].afterApply != nil) != (plan.Operations[j].afterApply != nil) {
			return plan.Operations[j].afterApply != nil
		}
		// Install the local ignore rule before creating checkout evidence.
		if plan.Operations[i].Path == ".agents/.gitignore" || plan.Operations[j].Path == ".agents/.gitignore" {
			return plan.Operations[i].Path == ".agents/.gitignore" && plan.Operations[j].Path != ".agents/.gitignore"
		}
		if plan.Operations[i].Path == plan.Operations[j].Path {
			return plan.Operations[i].Kind < plan.Operations[j].Kind
		}
		return plan.Operations[i].Path < plan.Operations[j].Path
	})
	return nil
}

func (engine *Engine) conflictError(plan Plan, project string, mode Mode) error {
	var conflicts []Operation
	for _, operation := range plan.Operations {
		if operation.Kind == OperationConflict {
			conflicts = append(conflicts, operation)
		}
	}
	retry := engine.retry
	if retry == "" {
		var options []string
		if mode == ModeDryRun {
			options = []string{"--dry-run"}
		}
		retry = cli.ProjectCommand(project, append([]string{"acr", "realize"}, options...)...)
	}
	return &ConflictError{Operations: conflicts, retry: retry}
}

type operationWriter func(*os.Root, Operation) (bool, error)

type preparedOperation struct {
	operation Operation
	root      *os.Root
	path      string
	snapshot  fileSnapshot
}

type rootedDirectory struct {
	root     *os.Root
	path     string
	info     os.FileInfo
	identity directoryIdentity
}

type parentDirectoryCreator func(root *os.Root, filename string, capture bool) ([]rootedDirectory, error)

func resolveOperationLocation(projectRoot, exclusionRoot *os.Root, operation Operation) (*os.Root, string, error) {
	if !operation.GitExclusion || operation.physicalRoot == "" {
		return projectRoot, operation.Path, nil
	}
	if !filepath.IsAbs(operation.physicalRoot) || filepath.Clean(operation.physicalRoot) != operation.physicalRoot {
		return nil, "", fmt.Errorf("planned Git exclusion root %q is not a clean absolute path", operation.physicalRoot)
	}
	if err := ValidateTargetPath(operation.physicalPath); err != nil {
		return nil, "", fmt.Errorf("planned Git exclusion path: %w", err)
	}
	if exclusionRoot == nil || exclusionRoot.Name() != operation.physicalRoot {
		return nil, "", fmt.Errorf("planned Git exclusion directory %q has no matching transaction claim", operation.physicalRoot)
	}
	return exclusionRoot, operation.physicalPath, nil
}

func needsWrite(snapshot fileSnapshot, operation Operation) bool {
	return !snapshot.exists || snapshot.hash != operation.AfterHash || uint32(snapshot.mode.Perm()) != operation.Mode
}

func writeOperation(root *os.Root, operation Operation) (bool, error) {
	current, err := snapshotFile(root, operation.Path)
	if err != nil {
		return false, err
	}
	if !matchesBeforeState(operation, current) {
		return false, diagnostic.WithAdvice(fmt.Errorf("target changed immediately before %s", operation.Kind), "rerun realization")
	}
	if operation.remove {
		if err := root.Remove(operation.Path); err != nil {
			return false, err
		}
		return true, nil
	}
	if !operation.beforeExists && path.Ext(operation.Path) == ".py" {
		// Forward create path only: refuse when an adjacent unchecked-hash
		// bytecode cache is present, because no source-mtime change can
		// invalidate it. Recovery writes reach writeFileAtomic directly and
		// must not be blocked (the cache pre-existed the failed transaction).
		// Propagate unexpected inspection errors so the write fails closed.
		_, uncheckedCache, inspectErr := pycacheMaxPredecessorMtime(root, operation.Path)
		if inspectErr != nil {
			return false, inspectErr
		}
		if uncheckedCache != "" {
			return false, diagnostic.WithAdvice(fmt.Errorf("bytecode cache %q uses unchecked-hash invalidation", uncheckedCache), "delete it and retry")
		}
	}
	if err := replaceFileAtomic(root, operation.Path, operation.content, os.FileMode(operation.Mode), nil, operation.installedGeneration); err != nil {
		return false, err
	}
	return true, nil
}

func matchesBeforeState(operation Operation, snapshot fileSnapshot) bool {
	return snapshot.exists == operation.beforeExists && (!snapshot.exists || snapshot.hash == operation.BeforeHash && uint32(snapshot.mode.Perm()) == operation.beforeMode)
}

// transactionChtimes permits fault injection at the staged metadata boundary.
var transactionChtimes = (*os.Root).Chtimes

// transactionStagedModTime permits fixed staged-time injection.
var transactionStagedModTime = func(info os.FileInfo) time.Time { return info.ModTime() }

func writeFileAtomic(root *os.Root, filename string, content []byte, mode os.FileMode) error {
	return replaceFileAtomic(root, filename, content, mode, nil, nil)
}

// The exclusion transaction checks its claim inputs again at the rename and
// captures the generation of the replacement, not just matching live bytes.
func replaceFileAtomic(root *os.Root, filename string, content []byte, mode os.FileMode, beforeRename func() error, generation *fileGeneration) error {
	if err := ValidateParentDirectories(root, filename); err != nil {
		return err
	}
	directory := path.Dir(filename)
	if directory != "." {
		info, err := root.Lstat(directory)
		if err != nil {
			return fmt.Errorf("inspect parent directory for %q: %w", filename, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("parent %q must be a directory, not a symlink or special file", directory)
		}
	}
	var predecessorSecond int64 = -1
	if info, err := root.Lstat(filename); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return fmt.Errorf("destination %q must be a regular file, not a symlink or special file", filename)
		}
		if path.Ext(filename) == ".py" {
			predecessorSecond = info.ModTime().Unix()
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect destination %s: %w", diagnostic.Token(filename), diagnostic.PathCause(err))
	} else if path.Ext(filename) == ".py" {
		// Create path: advance timestamp past any predecessor timestamp-based
		// cache so CPython does not reuse stale bytecode. Unchecked-hash caches
		// are skipped here: writeOperation refuses them before reaching this
		// function on the forward path, and recovery bypasses that refusal.
		// Propagate unexpected inspection errors so an unguarded write fails
		// closed on both the forward and recovery paths.
		cacheSecond, _, cacheErr := pycacheMaxPredecessorMtime(root, filename)
		if cacheErr != nil {
			return cacheErr
		}
		if cacheSecond > 0 {
			predecessorSecond = cacheSecond
		}
	}
	temporaryName, err := transactionTemporaryName(directory)
	if err != nil {
		return err
	}
	temporary, err := createTransactionTemporary(root, temporaryName, mode.Perm())
	if err != nil {
		return fmt.Errorf("create temporary file for %s: %w", diagnostic.Token(filename), diagnostic.PathCause(err))
	}
	defer root.Remove(temporaryName)
	if err := prepareTransactionReplacement(root, filename, temporary, mode.Perm()); err != nil {
		temporary.Close()
		return fmt.Errorf("set temporary file permissions for %q: %w", filename, err)
	}
	written, err := temporary.Write(content)
	if err != nil {
		temporary.Close()
		return fmt.Errorf("write temporary file for %q: %w", filename, err)
	}
	if written != len(content) {
		temporary.Close()
		return fmt.Errorf("write temporary file for %q: %w", filename, io.ErrShortWrite)
	}
	if predecessorSecond >= 0 {
		staged, err := temporary.Stat()
		if err != nil {
			temporary.Close()
			return fmt.Errorf("inspect temporary file timestamp for %q: %w", filename, err)
		}
		// Timestamp bytecode caches compare whole seconds and size. Advance
		// every replacement, including mode changes and journal restoration,
		// so rapid updates cannot reuse an earlier generation's timestamp.
		// For the create path, predecessorSecond comes from an adjacent cache.
		minimumSecond := max(transactionStagedModTime(staged).Unix(), predecessorSecond+1)
		mtime := time.Unix(minimumSecond, 0)
		for attempt := 0; attempt < 4; attempt++ {
			if err := transactionChtimes(root, temporaryName, mtime, mtime); err != nil {
				temporary.Close()
				return fmt.Errorf("set temporary file timestamp for %q: %w", filename, err)
			}
			staged, err = transactionFileInfo(temporary)
			if err != nil {
				temporary.Close()
				return fmt.Errorf("verify temporary file timestamp for %q: %w", filename, err)
			}
			storedSecond := staged.ModTime().Unix()
			if storedSecond >= minimumSecond && storedSecond > predecessorSecond {
				break
			}
			if attempt == 3 {
				temporary.Close()
				return diagnostic.WithAdvice(fmt.Errorf("temporary file timestamp for %q = %s after 4 attempts, want at least second %d and greater than predecessor %d (last requested %s)", filename, staged.ModTime(), minimumSecond, predecessorSecond, mtime), "use a filesystem supporting advancing timestamps and retry")
			}
			// Coarse filesystems may round down. Advance by the observed
			// deficit, then verify the stored second again before rename.
			mtime = time.Unix(mtime.Unix()+max(1, mtime.Unix()-storedSecond), 0)
		}
	}
	if err := temporary.Sync(); err != nil {
		temporary.Close()
		return fmt.Errorf("sync temporary file for %q: %w", filename, err)
	}
	var staged os.FileInfo
	if generation != nil {
		// Keep the staged inode alive across rename and verify that the live
		// path names this exact replacement before binding any ownership.
		defer func() { temporary.Close() }()
		temporary, err = replacementIdentity(root, temporaryName, temporary)
		if err != nil {
			return fmt.Errorf("bind staged replacement for %q: %w", filename, err)
		}
		staged, err = transactionFileInfo(temporary)
		if err != nil {
			return fmt.Errorf("identify staged replacement for %q: %w", filename, err)
		}
	} else if err := temporary.Close(); err != nil {
		return fmt.Errorf("close temporary file for %q: %w", filename, err)
	}
	if beforeRename != nil {
		if err := beforeRename(); err != nil {
			return err
		}
	}
	if err := root.Rename(temporaryName, filename); err != nil {
		return fmt.Errorf("replace destination %s: %w", diagnostic.Token(filename), diagnostic.PathCause(err))
	}
	if generation != nil {
		installed, err := transactionFileInfo(temporary)
		if err != nil {
			return fmt.Errorf("inspect renamed replacement for %q: %w", filename, err)
		}
		live, err := rootTransactionInfo(root, filename)
		if err != nil {
			return fmt.Errorf("identify installed replacement for %q: %w", filename, err)
		}
		stamp := fileGenerationOf(installed)
		if !sameTransactionFile(installed, live) || staged.Size() != live.Size() || !staged.ModTime().Equal(live.ModTime()) ||
			staged.Mode() != live.Mode() || stamp != fileGenerationOf(live) {
			return diagnostic.WithAdvice(fmt.Errorf("installed replacement for %q changed during write", filename), "keep it stable and retry")
		}
		*generation = stamp
	}
	return nil
}

func transactionTemporaryName(directory string) (string, error) {
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return "", fmt.Errorf("generate transaction temporary name: %w", err)
	}
	return path.Join(directory, ".acr-realize-"+hex.EncodeToString(random[:])), nil
}

func ensureParentDirectories(root *os.Root, filename string) ([]rootedDirectory, error) {
	return ensureTransactionParents(root, filename, false)
}

func ensureTransactionParents(root *os.Root, filename string, capture bool) ([]rootedDirectory, error) {
	return ensureParentDirectoriesWith(root, filename, capture, root.Mkdir)
}

func ensureParentDirectoriesWith(root *os.Root, filename string, capture bool, mkdir func(string, os.FileMode) error) ([]rootedDirectory, error) {
	var created []rootedDirectory
	directory := path.Dir(filename)
	if directory == "." {
		return nil, nil
	}
	current := ""
	for _, component := range strings.Split(directory, "/") {
		if current == "" {
			current = component
		} else {
			current = path.Join(current, component)
		}
		info, err := root.Lstat(current)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return created, fmt.Errorf("parent %q must be a directory, not a symlink or special file", current)
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return created, fmt.Errorf("inspect parent %s: %w", diagnostic.Token(current), diagnostic.PathCause(err))
		}
		if err := mkdir(current, 0o755); err != nil {
			if !errors.Is(err, os.ErrExist) {
				return created, fmt.Errorf("create parent %s: %w", diagnostic.Token(current), diagnostic.PathCause(err))
			}
			info, err = root.Lstat(current)
			if err != nil {
				return created, fmt.Errorf("inspect concurrently created parent %q: %w", current, err)
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return created, fmt.Errorf("concurrently created parent %q must be a directory, not a symlink or special file", current)
			}
			continue
		}
		info, err = rootTransactionInfo(root, current)
		if err != nil {
			return created, fmt.Errorf("inspect created parent %q: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return created, fmt.Errorf("created parent %q changed before inspection", current)
		}
		made := rootedDirectory{root: root, path: current, info: info}
		if capture && eligibleDirectory(current) {
			// Observe only after our mkdir succeeds. The name may still be
			// replaced by a noncooperating process before observation.
			id := inspectOwnedDirectory(root, current)
			if device, inode, ok := filesystemIdentity(info); ok && id.Device == device && id.Inode == inode {
				made.identity = id
			}
		}
		created = append(created, made)
	}
	return created, nil
}

// pycacheMaxPredecessorMtime inspects the __pycache__ directory adjacent to a
// new .py path. It returns the maximum recorded source mtime across all
// timestamp-based caches (bit-field 0) so the caller can advance the new file
// past that second. If any adjacent cache uses unchecked-hash invalidation
// (PEP 552 bit-field 1, which no source-mtime change can invalidate),
// uncheckedHashCache is set to its path; the caller decides whether to refuse
// or ignore. Unsupported or unrecognised headers are skipped. Unexpected I/O
// failures (not os.ErrNotExist) are returned as actionable errors so the
// caller can fail closed rather than silently permitting an unguarded write.
// The directory is scanned in batches to handle caches of any size.
func pycacheMaxPredecessorMtime(root *os.Root, filename string) (maxMtime int64, uncheckedHashCache string, err error) {
	stem := strings.TrimSuffix(path.Base(filename), ".py")
	parentDir := path.Dir(filename)
	cacheDir := "__pycache__"
	if parentDir != "." {
		cacheDir = parentDir + "/__pycache__"
	}
	cacheInfo, lstatErr := root.Lstat(cacheDir)
	if errors.Is(lstatErr, os.ErrNotExist) {
		return 0, "", nil
	}
	if lstatErr != nil {
		return 0, "", fmt.Errorf("inspect bytecode cache directory %q: %w", cacheDir, lstatErr)
	}
	if cacheInfo.Mode()&os.ModeSymlink != 0 || !cacheInfo.IsDir() {
		// __pycache__ is a symlink or non-directory; treat as absent.
		return 0, "", nil
	}
	dir, openErr := root.Open(cacheDir)
	if openErr != nil {
		return 0, "", fmt.Errorf("open bytecode cache directory %q: %w", cacheDir, openErr)
	}
	defer dir.Close()
	for {
		entries, readErr := dir.ReadDir(pycacheBatchSize)
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, stem+".") || !strings.HasSuffix(name, ".pyc") || !entry.Type().IsRegular() {
				continue
			}
			bitField, mtime, ok := readPYCHeader(root, cacheDir+"/"+name)
			if !ok {
				continue
			}
			switch bitField {
			case pycUncheckedHash:
				if uncheckedHashCache == "" {
					uncheckedHashCache = cacheDir + "/" + name
				}
			case pycTimestamp:
				if int64(mtime) > maxMtime {
					maxMtime = int64(mtime)
				}
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return 0, "", fmt.Errorf("scan bytecode cache directory %q: %w", cacheDir, readErr)
		}
	}
	return maxMtime, uncheckedHashCache, nil
}

const (
	pycacheBatchSize = 256 // ReadDir batch size for bounded iteration over __pycache__
	pycTimestamp     = 0   // PEP 552 bit-field 0: timestamp-based (default)
	pycUncheckedHash = 1   // PEP 552 bit-field 1: hash-based unchecked (dangerous)
)

// readPYCHeader reads the first 16 bytes of a CPython .pyc cache file and
// returns the PEP 552 bit-field and the recorded source mtime. ok is false
// when the file is too small, its magic lacks the CPython \r\n signature
// (bytes 2–3), or its bit-field value is not in the supported range 0–3.
func readPYCHeader(root *os.Root, filename string) (bitField, mtime uint32, ok bool) {
	f, err := root.OpenFile(filename, os.O_RDONLY, 0)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	var header [16]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		return 0, 0, false
	}
	// CPython magic: bytes 2–3 are always \r\n.
	if header[2] != '\r' || header[3] != '\n' {
		return 0, 0, false
	}
	bf := binary.LittleEndian.Uint32(header[4:8])
	if bf > 3 {
		return 0, 0, false // unsupported bit-field value, skip
	}
	return bf, binary.LittleEndian.Uint32(header[8:12]), true
}
