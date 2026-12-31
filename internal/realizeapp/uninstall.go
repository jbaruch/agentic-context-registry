package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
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
	hasOwnership      bool
	contents          *cli.PackageContents
	Source            string                         `json:"source"`
	Changed           bool                           `json:"changed"`
	Removed           *dependency.LockedDependency   `json:"removed,omitempty"`
	Agents            []string                       `json:"agents"`
	Plan              realize.Plan                   `json:"plan"`
	VendorTreeRemoval *realize.VendorTreeRemovalPlan `json:"vendorTreeRemoval,omitempty"`
	Notices           []adapter.Notice               `json:"notices,omitempty"`

	// unselected names the ledger's agents when agents.yaml selects none, so
	// a --lock-only follow-up can name what plain realize would not select.
	unselected []string
	// outputs reports files still holding this package's output after
	// --lock-only; hooks reports whether any of them registers a hook.
	outputs bool
	hooks   bool
	// followUp lists the repairs the surviving declarations need after --lock-only.
	followUp string
}

var errUninstallRolledBack = errors.New("rolled back the interrupted transaction. Uninstall was not applied. Rerun the original uninstall command with the same arguments")

// RemainingPackagesError reports that re-rendering the packages surviving an
// uninstall needs sources this run could not reach. Only the last dependency
// can be uninstalled fully offline.
type RemainingPackagesError struct {
	Source    string
	Remaining int
	project   string
	Err       error
}

// Error names the sources the operator has to reach and the command to retry.
func (err *RemainingPackagesError) Error() string       { return err.message(false) }
func (err *RemainingPackagesError) TextMessage() string { return err.message(true) }
func (err *RemainingPackagesError) message(human bool) string {
	return diagnostic.Messagef(human, "cannot re-render the %d package(s) that remain after uninstalling %s: %v\nre-run `%s` with access to those sources",
		err.Remaining, err.Source, err.Err, cli.ProjectCommand(err.project, "acr", "uninstall", err.Source))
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
	return service.uninstall(ctx, cli.Invocation{Command: cli.CommandUninstall, ProjectDirectory: projectDirectory, Source: source, DryRun: dryRun})
}

// A lock-only uninstall leaves owned artifacts and their ledger for a later realization.
func (service *Service) uninstall(ctx context.Context, invocation cli.Invocation) (_ UninstallResult, err error) {
	projectDirectory, source := invocation.ProjectDirectory, invocation.Source
	dryRun, lockOnly := invocation.DryRun, invocation.LockOnly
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
	if !dryRun && runtime.GOOS != "windows" {
		project, err = realize.ClaimRootProjectContext(ctx, root)
		if err != nil {
			return UninstallResult{}, err
		}
		defer func() { err = errors.Join(err, project.Close()) }()
	}
	state, before, loadErr := dependency.LoadRootStateForEdit(root)
	if loadErr == nil {
		if err := dependency.CheckWindowsProjectState(state); err != nil {
			return UninstallResult{}, err
		}
	}
	missingLock := loadErr == nil && !before[1].BeforeExists
	// A lock rebuilt without realization pins versions but records no outputs.
	// That is fine until the package's generated files are on disk anyway.
	unrecorded := loadErr == nil && !missingLock && state.Lock.Realization == nil && outputsOnDisk(root, source)
	if missingLock || unrecorded || loadErr != nil && !dependency.LockMatchesRollbackProject(root) {
		if errors.Is(loadErr, dependency.ErrMissingProjectWithLock) {
			return UninstallResult{}, loadErr
		}
		if loadErr != nil {
			state.Project, err = dependency.LoadProject(root.Name())
			if err != nil {
				return UninstallResult{}, loadErr
			}
		}
		return UninstallResult{}, uninstallLockError(ctx, root.Name(), state.Project, source, loadErr, unrecorded)
	}
	if runtime.GOOS == "windows" {
		if err := dependency.CheckWindowsProjectTransactions(root); err != nil {
			return UninstallResult{}, err
		}
	} else if dryRun {
		if _, err := realize.InspectRootTransactions(root); err != nil {
			return UninstallResult{}, err
		}
	} else {
		rolledBack, err := recoverBeforeUninstall(ctx, project, scheme, lockOnly)
		if rolledBack {
			return UninstallResult{}, errors.Join(errUninstallRolledBack, err)
		}
		if err != nil {
			return UninstallResult{}, err
		}
	}
	if loadErr != nil {
		return UninstallResult{}, loadErr
	}
	pruned, removed, err := dependency.PruneDependency(state, source)
	if err != nil {
		return UninstallResult{}, err
	}
	localSource := slices.ContainsFunc(state.Project.Dependencies, func(d dependency.Declaration) bool {
		return d.Source == source && d.Requested == dependency.RequestedLocal
	})
	removal := uninstallRecovery{source: source}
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
			result, runErr = service.uninstallState(ctx, root, project, before, invocation, scheme, state, pruned, removed, &removal)
			return runErr
		})
	} else {
		result, err = service.uninstallState(ctx, root, project, before, invocation, scheme, state, pruned, removed, &removal)
	}
	if err == nil && !dryRun {
		result.Notices = append(result.Notices, directoryNotices(removal.cleanup.Prune(project))...)
		if lockOnly {
			result.followUp = dependency.RecoveryAdvice(cli.RecoveryProject(ctx, invocation.ProjectDirectory), pruned)
		}
	}
	return result, err
}

func uninstallLockError(ctx context.Context, root string, project dependency.Project, source string, cause error, unrecorded bool) error {
	index := slices.IndexFunc(project.Dependencies, func(d dependency.Declaration) bool { return d.Source == source })
	if index < 0 {
		return &dependency.NotDeclaredError{Source: source}
	}
	retry := cli.RecoveryCommand(ctx, cli.CommandUninstall, nil)
	status := "is missing"
	if cause != nil {
		status = "cannot be used"
	} else if unrecorded {
		status = "records no generated files"
	}
	lines := []any{"Nothing was written. The lock " + status + ". ACR can't tell which files and hooks it owns. Registered hooks can still run."}
	if cause != nil {
		lines = append(lines, cause.Error())
	}
	if committedLock(ctx, root, project, source) {
		lines = append(lines, "The lock is committed in Git. Restore it, then retry:", cli.GitCommand(root, "restore", "--source=HEAD", "--", dependency.LockFilename), retry)
		return cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true, Cause: cause}.WithMessage("%s"+strings.Repeat("\n%s", len(lines)-1), lines...)
	}
	if cause != nil {
		lines = append(lines, "If the lock is damaged, move it aside before rebuilding it.")
	}
	if len(project.Agents) == 0 {
		lines = append(lines, "No agents are selected. If this package had native outputs, reselect the original agents in agents.yaml before rebuilding the lock.")
	}
	var operand string
	pins := dependency.MissingTesslPins(project)
	if len(pins) > 1 {
		lines = append(lines, "Restore the reviewed "+dependency.LockFilename+" from backup for "+strings.Join(pins, ", ")+", then retry:")
	} else {
		if len(pins) == 1 {
			operand = pins[0]
		} else if runtime.GOOS == "windows" {
			operand = source + "@" + project.Dependencies[index].Requested
		}
		install := []string{"acr", "install"}
		if operand != "" {
			install = append(install, operand)
		}
		lines = append(lines, "Rebuild the lock, then retry:", cli.ProjectCommand(cli.RecoveryProject(ctx, root), install...))
	}
	lines = append(lines, retry)
	return cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true, Cause: cause}.WithMessage("%s"+strings.Repeat("\n%s", len(lines)-1), lines...)
}

// outputsOnDisk reports whether the project holds files under the package's
// reserved native names, or a managed instruction block for it. A compact
// name carries only a digest, so any compact name of the source's scheme
// counts: without a ledger ACR cannot tell whose it is.
func outputsOnDisk(root *os.Root, source string) bool {
	prefix, err := adapter.NativeArtifactFilename(source, "", "")
	if err != nil {
		return false
	}
	compact := ""
	const digestLength = 64
	if long, err := adapter.NativeArtifactFilename(source, strings.Repeat("x", realize.MaxNativeComponentBytes), ""); err == nil && len(long) <= realize.MaxNativeComponentBytes {
		compact = long[:len(long)-digestLength]
	}
	compacted := func(name string) bool {
		digest, ok := strings.CutPrefix(name, compact)
		return compact != "" && ok && len(digest) >= digestLength && strings.Trim(digest[:digestLength], "0123456789abcdef") == ""
	}
	for _, host := range []string{"AGENTS.md", "CLAUDE.md"} {
		if content, err := root.ReadFile(host); err == nil && strings.Contains(string(content), " source="+source+" ") {
			return true
		}
	}
	found := errors.New("found")
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return nil
		case entry.IsDir() && (entry.Name() == ".git" || entry.Name() == "node_modules"):
			return fs.SkipDir
		case entry.IsDir() && name != "." && isCheckout(root, name):
			return fs.SkipDir
		case strings.HasPrefix(entry.Name(), prefix) || compacted(entry.Name()):
			return found
		}
		return nil
	})
	return errors.Is(err, found)
}

// isCheckout reports a nested clone or worktree, whose files are its own.
func isCheckout(root *os.Root, directory string) bool {
	_, err := root.Lstat(directory + "/.git")
	return err == nil
}

// committedLock reports whether HEAD holds a lock that agrees with agents.yaml
// and pins source, so a restore is known to recover what uninstall needs.
func committedLock(ctx context.Context, root string, project dependency.Project, source string) bool {
	contents, err := realize.RunInspectionGit(ctx, root, "git show", "show", "HEAD:./"+dependency.LockFilename)
	return err == nil && dependency.LockImageFits(project, contents, source)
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
		state, _, err := dependency.LoadRootStateForEdit(root)
		if err != nil {
			return false, err
		}
		agents, shared, err := state.CoveredAgents()
		if err != nil || len(agents) == 0 && !shared {
			return false, err
		}
	}
	return project.Recover(ctx)
}

func (service *Service) uninstallState(ctx context.Context, root *os.Root, project *realize.ProjectClaim, before []realize.StateFile, invocation cli.Invocation, scheme dependency.Scheme, state, pruned dependency.State, removed *dependency.LockedDependency, removal *uninstallRecovery) (UninstallResult, error) {
	source := removal.source
	dryRun, lockOnly := invocation.DryRun, invocation.LockOnly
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
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return UninstallResult{}, err
	}
	receipt, _, err := realize.ReadRootStateFile(root, appliedPath)
	if err != nil {
		return UninstallResult{}, err
	}
	if err := checkReceiptCoverage(ctx, root, receipt, state, ledger); err != nil {
		return UninstallResult{}, err
	}
	agents, shared, err := pruned.CoveredAgents()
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
	result.hasOwnership = state.Lock.Realization != nil
	if lockOnly && invocation.Output != cli.OutputJSON {
		for _, target := range ledger.Targets {
			for _, entry := range target.Entries {
				if removedEntry(entry, source, false) {
					result.hooks = result.hooks || entry.ArtifactKind == realize.ArtifactStructuredEntry
					result.outputs = true
					break
				}
			}
		}
	}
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
	realized, err := service.runRootStateFrom(ctx, root, state, before, pruned, agents, mode, project, nil, removal, &invocation)
	if err != nil {
		var materialization *MaterializationError
		if errors.As(err, &materialization) {
			return UninstallResult{}, &RemainingPackagesError{project: cli.RecoveryProject(ctx, root.Name()), Source: source, Remaining: len(pruned.Lock.Dependencies), Err: materialization.Err}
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
	projectData, err = dependency.PreserveSelectionEdit(before[0].BeforeContent, projectData)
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
