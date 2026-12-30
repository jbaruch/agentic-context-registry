package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// UninstallResult reports one removed dependency and the realization pass that
// removed its owned artifacts.
type UninstallResult struct {
	contents          *cli.PackageContents
	Source            string                         `json:"source"`
	Changed           bool                           `json:"changed"`
	Removed           *dependency.LockedDependency   `json:"removed,omitempty"`
	Agents            []string                       `json:"agents"`
	Plan              realize.Plan                   `json:"plan"`
	VendorTreeRemoval *realize.VendorTreeRemovalPlan `json:"vendorTreeRemoval,omitempty"`
	Remaining         []string                       `json:"remaining,omitempty"`
	Notices           []adapter.Notice               `json:"notices,omitempty"`

	// unselected names the ledger's agents when agents.yaml selects none, so
	// a --lock-only follow-up can name what plain realize would not select.
	unselected []string
}

var errUninstallRolledBack = errors.New("rolled back the interrupted transaction. Uninstall was not applied. Rerun your original 'acr uninstall' command with the same arguments")

// RemainingPackagesError reports that re-rendering the packages surviving an
// uninstall needs sources this run could not reach. Only the last dependency
// can be uninstalled fully offline.
type RemainingPackagesError struct {
	Source    string
	Remaining int
	retry     string
	Err       error
}

// Error names the sources the operator has to reach and the command to retry.
func (err *RemainingPackagesError) Error() string       { return err.message(false) }
func (err *RemainingPackagesError) TextMessage() string { return err.message(true) }
func (err *RemainingPackagesError) message(human bool) string {
	return diagnostic.Messagef(human, "cannot re-render the %d package(s) that remain after uninstalling %s: %v\nwith access to those sources, run %s",
		err.Remaining, err.Source, err.Err, err.retry)
}

// Unwrap exposes the materialization failure.
func (err *RemainingPackagesError) Unwrap() error {
	return err.Err
}

// Uninstall drops one declaration and its lock row, then realizes the pruned
// state. Removal is the planner's ordinary work: a generated-only target the
// pruned intent set no longer wants is deleted, and a shared target keeps its
// other owners and loses only this package's entries. A vendor tree is
// cleaned up only after the journal commits the dependency prune.
//
// Removal keys on the declaration, never on a ledger source match: the
// session-start hook is contributed under this repository's own source, so
// matching ledger entries by source would delete the freshness hook of any
// project that also declares it.
//
// Uninstall accepts no --agent. It realizes across the union of the declared
// agents and every agent recorded in the ownership ledger, so a narrowed
// selection cannot leave another agent's outputs behind.
func (service *Service) Uninstall(ctx context.Context, projectDirectory, source string, dryRun bool) (UninstallResult, error) {
	return service.uninstall(ctx, projectDirectory, source, dryRun, false)
}

// uninstall is Uninstall with --lock-only: lockOnly stops after the pruned
// agents.yaml and lock, leaving the owned artifacts and their ledger for a
// later 'acr realize' to remove.
func (service *Service) uninstall(ctx context.Context, projectDirectory, source string, dryRun, lockOnly bool) (_ UninstallResult, err error) {
	scheme, err := dependency.SourceScheme(source)
	if err != nil {
		return UninstallResult{}, err
	}
	root, err := realize.OpenProjectRoot(projectDirectory)
	if err != nil {
		return UninstallResult{}, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	var project *realize.ProjectClaim
	if runtime.GOOS == "windows" {
		if err := dependency.CheckWindowsProjectTransactions(root); err != nil {
			return UninstallResult{}, err
		}
	} else if dryRun {
		if _, err := realize.InspectRootTransactions(root); err != nil {
			return UninstallResult{}, err
		}
	} else {
		project, err = realize.ClaimRootProjectContext(ctx, root)
		if err != nil {
			return UninstallResult{}, err
		}
		defer func() { err = errors.Join(err, project.Close()) }()
		if _, err := root.Lstat(dependency.LockFilename); !errors.Is(err, os.ErrNotExist) {
			if err != nil {
				return UninstallResult{}, err
			}
			rolledBack, err := recoverBeforeUninstall(ctx, project, scheme, lockOnly)
			if rolledBack {
				return UninstallResult{}, errors.Join(errUninstallRolledBack, err)
			}
			if err != nil {
				return UninstallResult{}, err
			}
		}
	}
	state, before, err := dependency.LoadRootStateFiles(root)
	if err != nil {
		return UninstallResult{}, err
	}
	if err := dependency.CheckWindowsProjectState(state); err != nil {
		return UninstallResult{}, err
	}
	index := slices.IndexFunc(state.Project.Dependencies, func(d dependency.Declaration) bool { return d.Source == source })
	if index < 0 {
		return UninstallResult{}, &dependency.NotDeclaredError{Source: source}
	}
	localSource := state.Project.Dependencies[index].Requested == dependency.RequestedLocal
	removal := uninstallRecovery{source: source}
	if !before[1].BeforeExists {
		return missingLockUninstall(ctx, root, state, state.Project.Dependencies[index], dryRun, lockOnly)
	}
	pruned, removed, err := dependency.PruneDependency(state, source)
	if err != nil {
		return UninstallResult{}, err
	}
	if runtime.GOOS == "windows" {
		// Validate surviving packages before creating a persistent Git claim.
		if err := service.checkWindowsPackages(ctx, pruned); err != nil {
			return UninstallResult{}, err
		}
		if !dryRun {
			project, err = realize.ClaimRootProjectContext(ctx, root)
			if err != nil {
				return UninstallResult{}, err
			}
			defer func() { err = errors.Join(err, project.Close()) }()
			if err := dependency.CheckRootStateFiles(root, before); err != nil {
				return UninstallResult{}, err
			}
			if err := dependency.CheckWindowsProjectTransactions(root); err != nil {
				return UninstallResult{}, err
			}
		}
	}
	var result UninstallResult
	if localSource && !dryRun {
		err = dependency.ChangeLocalRemoval(projectDirectory, source, func() error {
			var runErr error
			result, runErr = service.uninstallState(ctx, root, project, before, dryRun, lockOnly, scheme, state, pruned, removed, &removal)
			return runErr
		})
	} else {
		result, err = service.uninstallState(ctx, root, project, before, dryRun, lockOnly, scheme, state, pruned, removed, &removal)
	}
	if err == nil && !dryRun {
		for _, note := range removal.cleanup.Prune(project) {
			result.Notices = append(result.Notices, adapter.Notice{Code: note.Code, Path: note.Path, Message: note.Message})
		}
	}
	if err == nil {
		deferred := result.Plan.NextLedger
		if lockOnly || dryRun {
			deferred, err = realize.DecodeLedger(state.Lock.Realization)
		}
		if err == nil {
			result.Remaining, err = remainingOutputs(root, source, deferred)
		}
		if err != nil {
			status := "Uninstall updated the dependency files."
			if dryRun {
				status = "Nothing was written."
			}
			err = fmt.Errorf("%s Could not check for remaining native output: %w", status, err)
		}
	}
	return result, err
}

func missingLockUninstall(ctx context.Context, root *os.Root, state dependency.State, declaration dependency.Declaration, dryRun, lockOnly bool) (UninstallResult, error) {
	source := declaration.Source
	result := UninstallResult{Source: source}
	var err error
	result.Remaining, err = remainingOutputs(root, source, realize.Ledger{})
	if err != nil {
		return result, fmt.Errorf("nothing was written; the lock is missing and ACR could not inspect native outputs: %w", err)
	}
	project := cli.RecoveryProject(ctx, root.Name())
	message := "Nothing was written. The lock is missing." + remainingMessage(result.Remaining)
	if _, cause := realize.InspectRootTransactions(root); cause != nil {
		failure := dependency.StateTransactionCLIError(cause)
		if failure == nil {
			return result, fmt.Errorf("%s\n%w", message, cause)
		}
		failure.Message = message + "\n" + failure.Message
		var pending *realize.PendingTransactionError
		if errors.As(cause, &pending) {
			failure.Message += "\nRestore the reviewed lock before finishing the pending transaction:\n" + cli.ProjectCommand(project, "acr", "realize")
		}
		failure.TextMessage = failure.Message
		return result, failure
	}
	retry := cli.UninstallRetry(ctx, root.Name(), source, dryRun, lockOnly)
	pins := dependency.MissingTesslPins(state)
	if len(pins) > 1 {
		message += "\nInstallation cannot rebuild multiple missing reviewed Tessl pins in one pass: " + strings.Join(pins, ", ") + ". Restore the reviewed " + dependency.LockFilename + " from a backup, then run:\n" + retry
	} else {
		install := []string{"acr", "install"}
		if len(pins) == 1 {
			install = append(install, pins[0])
		} else if runtime.GOOS == "windows" {
			install = append(install, source+"@"+declaration.Requested)
		}
		message += "\nRebuild the lock, then retry:\n" + cli.ProjectCommand(project, install...) + "\n" + retry
		message += "\nHave a backup? Restore the reviewed " + dependency.LockFilename + " instead, then retry."
	}
	message += "\nIf installation is blocked (offline, missing package, or conflicting files) and no backup is available, remove the declaration from agents.yaml and clean up the matching native items manually."
	return result, cli.NewActionableError(cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Message: message})
}

func recoverBeforeUninstall(ctx context.Context, project *realize.ProjectClaim, scheme dependency.Scheme, lockOnly bool) (bool, error) {
	root := project.Root()
	images, committed, err := realize.RootRecoveryBeforeImages(root, dependency.ProjectFilename, dependency.LockFilename)
	if err != nil {
		return false, err
	}
	if committed != nil {
		return false, project.FinishCommittedVendorCleanup(ctx, committed.ID)
	}
	if images == nil {
		if scheme == dependency.SchemeVendor {
			return false, project.CleanTransactionStaging(ctx)
		}
		return false, nil
	}
	// Check before staging our own revocation and while the project claim
	// still binds the journal we will recover.
	if err := dependency.AuthorizePendingRootRecovery(root); err != nil {
		return false, err
	}
	if len(images) == 0 && scheme != dependency.SchemeVendor {
		if lockOnly {
			return false, nil
		}
		// A state-only write leaves an unrelated journal alone. Since neither
		// state file is in the journal, it is safe to load state to select this path.
		state, _, err := dependency.LoadRootStateFiles(root)
		if err != nil {
			return false, err
		}
		agents, shared, err := coveredAgents(state)
		if err != nil || len(agents) == 0 && !shared {
			return false, err
		}
	}
	return project.Recover(ctx)
}

func (service *Service) uninstallState(ctx context.Context, root *os.Root, project *realize.ProjectClaim, before []realize.StateFile, dryRun, lockOnly bool, scheme dependency.Scheme, state, pruned dependency.State, removed *dependency.LockedDependency, removal *uninstallRecovery) (UninstallResult, error) {
	source := removal.source
	var vendorRemoval *realize.VendorTreeRemovalPlan
	if scheme == dependency.SchemeVendor {
		identity, err := dependency.ParseVendorSource(source)
		if err != nil {
			return UninstallResult{}, err
		}
		vendorPath := fmt.Sprintf(".agents/vendor/%s/%s", identity.Workspace, identity.Package)
		plan, err := realize.PlanRootVendorTreeRemoval(root, vendorPath)
		if err != nil {
			return UninstallResult{}, err
		}
		vendorRemoval = &plan
	}
	agents, shared, err := coveredAgents(state)
	if err != nil {
		return UninstallResult{}, err
	}
	var unselected []string
	if lockOnly {
		if len(state.Project.Agents) == 0 {
			unselected = agents
		}
		agents = []string{}
	}
	result := UninstallResult{Source: source, Changed: !reflect.DeepEqual(state, pruned), Removed: removed, Agents: agents, VendorTreeRemoval: vendorRemoval, unselected: unselected}
	if lockOnly || len(agents) == 0 && !shared {
		// No adapter work is needed. Publish the prune and any vendor cleanup
		// intent without rendering, writing a receipt, or inspecting Git.
		if dryRun {
			return result, nil
		}
		if vendorRemoval != nil {
			files, err := service.uninstallStateFiles(before, state, settledState(pruned))
			if err != nil {
				return UninstallResult{}, err
			}
			if err := service.engine.ApplyClaimedVendorState(ctx, project, files, *vendorRemoval); err != nil {
				return UninstallResult{}, err
			}
			return result, nil
		}
		// The direct writer rechecks the observed state and permits a disjoint journal.
		if err := project.Close(); err != nil {
			return UninstallResult{}, err
		}
		_, err := service.writeState(ctx, root, before, settledState(pruned))
		if err != nil {
			return UninstallResult{}, err
		}
		return result, nil
	}

	mode := realize.ModeApply
	if dryRun {
		mode = realize.ModeDryRun
	}
	removal.vendor = vendorRemoval
	realized, err := service.runRootStateFrom(ctx, root, state, before, pruned, agents, mode, project, nil, removal, nil)
	if err != nil {
		var materialization *MaterializationError
		if errors.As(err, &materialization) {
			return UninstallResult{}, &RemainingPackagesError{Source: source, Remaining: len(pruned.Lock.Dependencies), Err: materialization.Err, retry: cli.UninstallRetry(ctx, root.Name(), source, dryRun, lockOnly)}
		}
		return UninstallResult{}, err
	}
	result.contents = realized.PackageContents
	result.Plan, result.Notices = realized.Plan, realized.Notices
	result.Changed = result.Changed || realized.Plan.HasChanges()
	return result, nil
}

// uninstallRecovery permits removal without rendering when a locked survivor
// cannot run on the current OS. It does not waive materialization failures.
type uninstallRecovery struct {
	source  string
	vendor  *realize.VendorTreeRemovalPlan
	cleanup realize.DirectoryCleanup
}

func removedEntry(entry realize.Entry, source string, sourceMode bool) bool {
	projectBlock := sourceMode && entry.Source == adapter.ProjectBlockSource &&
		entry.SourcePath == realize.ProjectInstructionsPath && entry.ArtifactKind == realize.ArtifactManagedBlock &&
		(entry.ArtifactID == "project-instructions" || entry.ArtifactID == "project-instructions-import")
	// These runtime entries serve the adapter's retained hook configuration.
	if entry.Source == adapter.HookTranslatorOwner.Source {
		switch entry.ArtifactID {
		case adapter.HookTranslatorOwner.ArtifactID, adapter.WindowsHookTranslatorOwner.ArtifactID:
			if entry.ArtifactKind == realize.ArtifactFile && entry.SourcePath == adapter.HookTranslatorOwner.SourcePath {
				return false
			}
		case "cursor-hooks-schema":
			if entry.Adapter == "cursor" && entry.ArtifactKind == realize.ArtifactStructuredEntry && entry.SourcePath == "internal/adapter/cursor/render.go" {
				return false
			}
		case "copilot-hook-config-version":
			if entry.Adapter == "copilot" && entry.ArtifactKind == realize.ArtifactStructuredEntry && entry.SourcePath == adapter.HookTranslatorOwner.SourcePath {
				return false
			}
		}
	}
	return entry.Source == source &&
		!projectBlock &&
		!(entry.Source == freshness.Source && entry.ArtifactID == freshness.ArtifactID && entry.SourcePath == freshness.SourcePath)
}

func scopeUninstallRecovery(scoped, carried, applied, appliedCarried realize.Ledger, source string, sourceMode bool) (realize.Ledger, realize.Ledger, realize.Ledger) {
	affected := realize.Ledger{SchemaVersion: scoped.SchemaVersion}
	keep := make(map[string]bool, len(scoped.Targets))
	for _, target := range scoped.Targets {
		if slices.ContainsFunc(target.Entries, func(entry realize.Entry) bool { return removedEntry(entry, source, sourceMode) }) {
			affected.Targets = append(affected.Targets, target)
		} else {
			keep[target.Path] = true
			carried.Targets = append(carried.Targets, target)
		}
	}
	for _, target := range applied.Targets {
		if keep[target.Path] {
			appliedCarried.Targets = append(appliedCarried.Targets, target)
		}
	}
	return affected, carried, appliedCarried
}

func planUninstallRecovery(ctx context.Context, snapshot adapter.Snapshot, affected realize.Ledger, source string, sourceMode bool) ([]realize.Intent, []adapter.Notice, error) {
	compiler := preserve.NewCompiler()
	var roots []string
	for _, target := range affected.Targets {
		if slices.ContainsFunc(target.Entries, func(entry realize.Entry) bool { return entry.ArtifactKind == realize.ArtifactManagedBlock }) {
			roots = append(roots, target.Path)
		}
	}
	if len(roots) != 0 {
		graph, err := compiler.DiscoverIncludeGraph(snapshot, roots, nil)
		if err != nil {
			return nil, nil, err
		}
		if err := graph.ValidateSelected(roots); err != nil {
			return nil, nil, err
		}
	}
	options := priorConfigOptions(affected)
	var intents []realize.Intent
	var notices []adapter.Notice
	for _, target := range affected.Targets {
		var retained []realize.Entry
		for _, entry := range target.Entries {
			if !removedEntry(entry, source, sourceMode) {
				retained = append(retained, entry)
			}
		}
		intent, targetNotices, err := adapter.CompilePackageRemoval(ctx, snapshot, compiler, target, retained, options[target.Path])
		if err != nil {
			return nil, nil, err
		}
		if intent != nil {
			intents = append(intents, *intent)
		}
		notices = append(notices, targetNotices...)
	}
	return intents, notices, nil
}

func (service *Service) uninstallStateFiles(before []realize.StateFile, live, next dependency.State) ([]realize.StateFile, error) {
	projectData, lockData, err := service.marshalState(next)
	if err != nil {
		return nil, err
	}
	files := append([]realize.StateFile(nil), before...)
	files[0].Content, files[0].Mode = projectData, 0o644
	files[1].Content, files[1].Mode = lockData, 0o644
	if files[1].BeforeExists && reflect.DeepEqual(next.Lock, live.Lock) {
		// A declaration-only prune need not rewrite the unchanged lock.
		files[1].Content, files[1].Mode = files[1].BeforeContent, files[1].BeforeMode
	}
	return files, nil
}

func settledState(state dependency.State) dependency.State {
	if policy, persist := freshness.Resolve(state.Project.Freshness, "", false); persist {
		state.Project.Freshness = string(policy)
	}
	return state
}

// coveredAgents includes configured agents and owners of existing outputs.
func coveredAgents(state dependency.State) ([]string, bool, error) {
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return nil, false, err
	}
	agents, shared := retainedOutputs(ledger)
	agents = append(agents, state.Project.Agents...)
	slices.Sort(agents)
	return slices.Compact(agents), shared, nil
}
