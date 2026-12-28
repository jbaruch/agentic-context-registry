package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"maps"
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
	Notices           []adapter.Notice               `json:"notices,omitempty"`

	// unselected names the ledger's agents when agents.yaml selects none, so
	// a --lock-only follow-up can name what plain realize would not select.
	unselected    []string
	recreatedLock bool
	keptHooks     []string
	effects       map[string]*uninstallEffects
}

var errUninstallRolledBack = errors.New("rolled back the interrupted transaction. Uninstall was not applied. Rerun your original 'acr uninstall' command with the same arguments")

// RemainingPackagesError reports that re-rendering the packages surviving an
// uninstall needs sources this run could not reach. Only the last dependency
// can be uninstalled fully offline.
type RemainingPackagesError struct {
	Source    string
	Remaining int
	Err       error
}

// Error names the sources the operator has to reach and the command to retry.
func (err *RemainingPackagesError) Error() string       { return err.message(false) }
func (err *RemainingPackagesError) TextMessage() string { return err.message(true) }
func (err *RemainingPackagesError) message(human bool) string {
	return diagnostic.Messagef(human, "cannot re-render the %d package(s) that remain after uninstalling %s: %v\nre-run 'acr uninstall %s' with access to those sources",
		err.Remaining, err.Source, err.Err, err.Source)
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
	return service.uninstall(ctx, cli.Invocation{ProjectDirectory: projectDirectory, Source: source, DryRun: dryRun})
}

// uninstall is Uninstall with --lock-only: lockOnly stops after the pruned
// agents.yaml and lock, leaving the owned artifacts and their ledger for a
// later 'acr realize' to remove.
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
	var cleanup func() error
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
		cleanup, err = recoverBeforeUninstall(ctx, project, scheme, lockOnly)
		if err != nil {
			return UninstallResult{}, err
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
	if !before[1].BeforeExists {
		if service.rebuildLock == nil {
			return UninstallResult{}, missingLockRefusal(source, "No dependency resolver is available")
		}
		resolved, err := service.rebuildLock(ctx, projectDirectory, state)
		if err != nil {
			return UninstallResult{}, lockRebuildError(err, state, invocation)
		}
		state = resolved
	}
	if state.Lock.Realization == nil {
		if err := loadUninstallOwnership(ctx, root, &state, source); err != nil {
			return UninstallResult{}, err
		}
		if err := dependency.CheckWindowsProjectState(state); err != nil {
			return UninstallResult{}, err
		}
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
	removal := uninstallRecovery{source: source}
	if err := verifyUninstallHooks(root, state, invocation); err != nil {
		return UninstallResult{}, err
	}
	if cleanup != nil {
		if err := cleanup(); err != nil {
			return UninstallResult{}, err
		}
	}
	if invocation.UninstallAgents != nil {
		pruned.Project.Agents = invocation.UninstallAgents(before[0].BeforeContent, state.Project.Agents)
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
	return result, err
}

func lockRebuildError(err error, state dependency.State, invocation cli.Invocation) error {
	reason := diagnostic.Escape(err.Error())
	if advice := diagnostic.AdviceText(err); advice != "" {
		reason, _, _ = strings.Cut(advice, "\n")
	}
	remedy := "Fix the resolution error, then run"
	code, exit := "dependency_operation_failed", cli.ExitOperational
	var pin *dependency.TesslPinRequiredError
	if errors.As(err, &pin) {
		reason = "missing reviewed content pins for " + strings.Join(dependency.MissingTesslPins(state), ", ")
		remedy = "Restore the reviewed " + dependency.LockFilename + ", then run"
		code, exit = "realization_conflict", cli.ExitConflict
	} else if local := dependency.LocalCLIError(err); local != nil {
		code = local.Code
	}
	return cli.NewActionableError(cli.Error{ExitCode: exit, Code: code, Cause: err,
		Message: fmt.Sprintf("Cannot rebuild %s: %s. Nothing was written.\n%s\n%s", dependency.LockFilename, reason, remedy, uninstallRetryCommand(invocation))})
}

func uninstallRetryCommand(invocation cli.Invocation) string {
	args := []string{invocation.Source}
	if invocation.LockOnly {
		args = append(args, "--lock-only")
	}
	if invocation.DryRun {
		args = append(args, "--dry-run")
	}
	if invocation.NonInteractive {
		args = append(args, "--non-interactive")
	}
	if invocation.Output == cli.OutputJSON {
		args = append(args, "--json")
	}
	if invocation.ProjectDirectory != "." {
		args = append(args, "--project", invocation.ProjectDirectory)
	}
	return adapter.ShellJoin("acr uninstall", args)
}

func recoverBeforeUninstall(ctx context.Context, project *realize.ProjectClaim, scheme dependency.Scheme, lockOnly bool) (func() error, error) {
	root := project.Root()
	images, committed, err := realize.RootRecoveryBeforeImages(root, dependency.ProjectFilename, dependency.LockFilename)
	if err != nil {
		return nil, err
	}
	if images == nil {
		var cleanup func() error
		switch {
		case committed != nil:
			cleanup = func() error { return project.FinishCommittedVendorCleanup(ctx, committed.ID) }
		case scheme == dependency.SchemeVendor:
			cleanup = func() error { return project.CleanTransactionStaging(ctx) }
		default:
			return nil, nil
		}
		// A missing lock must resolve before even abandoned staging is removed.
		if _, err := root.Lstat(dependency.LockFilename); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return cleanup, nil
			}
			return nil, err
		}
		return nil, cleanup()
	}
	// Check before staging our own revocation and while the project claim
	// still binds the journal we will recover.
	if err := dependency.AuthorizePendingRootRecovery(root); err != nil {
		return nil, err
	}
	if len(images) == 0 && scheme != dependency.SchemeVendor {
		if lockOnly {
			return nil, nil
		}
		// A state-only write leaves an unrelated journal alone. Since neither
		// state file is in the journal, it is safe to load state to select this path.
		state, _, err := dependency.LoadRootStateFiles(root)
		if err != nil {
			return nil, err
		}
		agents, shared, err := coveredAgents(state)
		if err != nil || len(agents) == 0 && !shared {
			return nil, err
		}
	}
	rolledBack, err := project.Recover(ctx)
	if rolledBack {
		return nil, errors.Join(errUninstallRolledBack, err)
	}
	return nil, err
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
	agents, shared, err := coveredAgents(pruned)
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
	result := UninstallResult{Source: source, recreatedLock: !before[1].BeforeExists, Changed: !reflect.DeepEqual(state, pruned), Removed: removed, Agents: agents, VendorTreeRemoval: vendorRemoval, unselected: unselected}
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
			return UninstallResult{}, &RemainingPackagesError{Source: source, Remaining: len(pruned.Lock.Dependencies), Err: materialization.Err}
		}
		return UninstallResult{}, err
	}
	if !dryRun {
		previous, err := realize.DecodeLedger(state.Lock.Realization)
		if err != nil {
			return UninstallResult{}, err
		}
		result.effects = uninstallEffectsByAgent(previous, realized.Plan, source)
		result.keptHooks = removal.keptHooks
	}
	result.contents = realized.PackageContents
	result.Plan, result.Notices = realized.Plan, realized.Notices
	result.Changed = result.Changed || realized.Plan.HasChanges()
	return result, nil
}

// uninstallRecovery permits removal without rendering when a locked survivor
// cannot run on the current OS. It does not waive materialization failures.
type uninstallRecovery struct {
	keptHooks []string
	source    string
	vendor    *realize.VendorTreeRemovalPlan
	cleanup   realize.DirectoryCleanup
}

func removedEntry(entry realize.Entry, source string, sourceMode bool) bool {
	return entry.Source == source && !builtinUninstallEntry(entry, sourceMode)
}

func builtinUninstallEntry(entry realize.Entry, sourceMode bool) bool {
	if entry.Source != adapter.ProjectBlockSource {
		return false
	}
	translator := entry.ArtifactKind == realize.ArtifactFile && entry.SourcePath == adapter.HookTranslatorOwner.SourcePath &&
		(entry.ArtifactID == adapter.HookTranslatorOwner.ArtifactID || entry.Adapter == "codex" && entry.ArtifactID == adapter.WindowsHookTranslatorOwner.ArtifactID)
	projectBlock := sourceMode &&
		entry.SourcePath == realize.ProjectInstructionsPath && entry.ArtifactKind == realize.ArtifactManagedBlock &&
		(entry.ArtifactID == "project-instructions" || entry.ArtifactID == "project-instructions-import")
	return projectBlock || translator || adapter.IsHookVersionEntry(entry) || adapter.IsBuiltinFreshnessHook(entry.Source, entry.ArtifactID, entry.SourcePath)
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

type uninstallEffects struct{ deleted, edited, kept []string }

func uninstallEffectsByAgent(previous realize.Ledger, plan realize.Plan, source string) map[string]*uninstallEffects {
	ops := map[string]realize.Operation{}
	for _, op := range plan.Operations {
		ops[op.Path] = op
	}
	result := map[string]*uninstallEffects{}
	for _, target := range previous.Targets {
		op, ok := ops[target.Path]
		if !ok || op.Kind == realize.OperationPreserve {
			continue
		}
		agents := map[string]bool{}
		for _, e := range target.Entries {
			if removedEntry(e, source, e.SourcePath == realize.ProjectInstructionsPath) {
				agents[e.Adapter] = true
			}
		}
		for agent := range agents {
			effects := result[agent]
			if effects == nil {
				effects = &uninstallEffects{}
				result[agent] = effects
			}
			switch {
			case op.DeletesFile():
				effects.deleted = append(effects.deleted, target.Path)
			case op.AfterHash != op.BeforeHash:
				effects.edited = append(effects.edited, target.Path)
			default:
				effects.kept = append(effects.kept, target.Path)
			}
		}
	}
	return result
}

// A state-only uninstall cannot deactivate a live hook. A full uninstall
// also needs ownership for registrations left on a formerly selected agent.
func verifyUninstallHooks(root *os.Root, state dependency.State, invocation cli.Invocation) error {
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return err
	}
	recorded := map[string][]realize.Entry{}
	for _, target := range ledger.Targets {
		recorded[target.Path] = target.Entries
	}
	snapshot := adapter.SnapshotFromRoot(root)
	agents := slices.Sorted(maps.Keys(nativeSurfaces))
	traces, err := nativeHookTraces(snapshot, agents, realize.ModeApply, ledger)
	if err != nil {
		return err
	}
	var dirs []string
	for _, agent := range agents {
		dirs = append(dirs, nativeSurfaces[agent].root+"/hooks")
	}
	files, err := nativeFileTraces(snapshot, dirs, realize.ModeApply)
	if err != nil {
		return err
	}
	builtin, _ := adapter.NativeArtifactName(freshness.Source, freshness.ArtifactID)
	var affected []string
	for _, trace := range append(traces, files...) {
		if trace.name == builtin || trace.runtimeCache {
			continue
		}
		matched := false
		departing := trace.from(invocation.Source)
		for _, e := range recorded[trace.path] {
			if traceMatchesEntry(trace, e) {
				matched = true
				departing = removedEntry(e, invocation.Source, true)
				break
			}
		}
		if (departing && (invocation.LockOnly || !matched)) || (!matched && compactArtifactName.MatchString(trace.name)) {
			affected = append(affected, trace.path)
		}
	}
	if len(affected) == 0 {
		return nil
	}
	slices.Sort(affected)
	paths := pathSummary(slices.Compact(affected))
	if invocation.LockOnly {
		invocation.LockOnly = false
		return cli.NewActionableError(cli.Error{ExitCode: cli.ExitConflict, Code: "realization_conflict",
			Message: "Lock-only removal would leave package hooks in " + paths + ". Nothing was written.\nRun " + uninstallRetryCommand(invocation) + " to remove the hooks and the declaration together."})
	}
	return missingLockRefusal(invocation.Source, "No ownership record verifies the hook in "+paths)
}

func packageHookFile(target realize.Target) bool {
	if target.Ownership != realize.OwnershipGenerated || len(target.Entries) != 1 {
		return false
	}
	entry := target.Entries[0]
	return strings.HasPrefix(target.Path, nativeSurfaces[entry.Adapter].root+"/hooks/") && adapter.NamespacedLedgerFile(target.Path, entry)
}

// A generated file in Git stays on disk when ownership ends. For a tracked
// hook config, splice its registrations so retaining the file deactivates them.
func spliceTrackedHookConfigs(ctx context.Context, root *os.Root, ledger *realize.Ledger, intents []realize.Intent) ([]realize.Intent, error) {
	var omitted []string
	for _, target := range ledger.Targets {
		if target.Ownership == realize.OwnershipGenerated && hasStructuredEntry(target.Entries) &&
			!slices.ContainsFunc(intents, func(i realize.Intent) bool { return i.Path == target.Path }) {
			omitted = append(omitted, target.Path)
		}
	}
	if len(omitted) == 0 {
		return intents, nil
	}
	tracked, err := realize.RootTrackedPaths(ctx, root, omitted)
	if err != nil {
		return nil, err
	}
	ledger.Targets = slices.Clone(ledger.Targets)
	options := priorConfigOptions(*ledger)
	for i, target := range ledger.Targets {
		if !tracked[target.Path] {
			continue
		}
		target.Ownership, target.Excluded = realize.OwnershipShared, false
		intent, _, err := adapter.CompilePackageRemoval(ctx, adapter.SnapshotFromRoot(root), preserve.NewCompiler(), target, nil, options[target.Path])
		if err != nil {
			return nil, err
		}
		intents = append(intents, *intent)
		ledger.Targets[i] = target
	}
	return intents, nil
}

func (removal *uninstallRecovery) verifyHookRemoval(agents []string, intents []realize.Intent) error {
	configs := map[string]string{}
	for _, agent := range agents {
		configs[nativeSurfaces[agent].config] = agent
	}
	builtin, _ := adapter.NativeArtifactName(freshness.Source, freshness.ArtifactID)
	for _, intent := range intents {
		agent, ok := configs[intent.Path]
		if !ok {
			continue
		}
		refs, remaining, err := inspectHooks(agent, intent.Content)
		if err != nil {
			return err
		}
		if remaining {
			removal.keptHooks = append(removal.keptHooks, intent.Path)
		}
		for _, ref := range refs {
			name := ref.Name
			if name != builtin && (nativeTrace{name: name}).from(removal.source) {
				return &realize.ConflictError{Operations: []realize.Operation{{Path: intent.Path, Reason: "a retained hook still invokes " + name, Advice: "review the retained hook before retrying uninstall"}}}
			}
		}
	}
	return nil
}
