// Package realizeapp wires resolved packages, native adapters, preservation,
// and the transactional realization engine.
package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/antigravity"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/copilot"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/cursor"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/grok"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

type packageLoader interface {
	MaterializeLocked(context.Context, dependency.LockedDependency) (dependency.MaterializedPackage, func() error, error)
}

// stateWriter settles a no-agent uninstall under the project claim.
type stateWriter func(context.Context, *os.Root, []realize.StateFile, dependency.State) ([]realize.StateFile, error)

// stateMarshaler prepares both dependency state files before the journal is
// staged. It is a field so tests can prove a preparation failure writes no
// native output or state.
type stateMarshaler func(dependency.State) ([]byte, []byte, error)

type projectPackageLoader interface {
	MaterializeLockedAt(context.Context, string, dependency.LockedDependency) (dependency.MaterializedPackage, func() error, error)
}

// Service realizes immutable dependency locks through selected native adapters.
type Service struct {
	loader       packageLoader
	engine       *realize.Engine
	writeState   stateWriter
	marshalState stateMarshaler

	platform          string
	publicationLayout bool
}

// NewService constructs the production realization service.
func NewService(loader packageLoader) *Service {
	return &Service{
		platform: runtime.GOOS, loader: loader, engine: realize.NewEngine(),
		writeState: dependency.WriteRootStateFrom, marshalState: dependency.MarshalState,
	}
}

// NewPublicationLayoutService rehearses apply and check in a disposable
// publisher project. Its loader must return an already validated archive.
// Consumer projects must use NewService, which checks host compatibility.
func NewPublicationLayoutService(loader packageLoader) *Service {
	service := NewService(loader)
	service.publicationLayout = true
	return service
}

// MaterializationError reports a locked dependency that could not be
// downloaded or revalidated. Materialization runs before the root snapshot and
// before any operation is planned, so this error touches no file and neither
// state file. It is typed so uninstall can explain why removing one package
// needed the sources of the packages that remain.
type MaterializationError struct {
	Source string
	Err    error
}

// ConcurrentStateChangeError reports dependency state that changed after the
// caller derived its desired realization but before the apply claim was held.
type ConcurrentStateChangeError struct{}

// Error gives the only safe recovery: rebuild the plan from current state.
func (*ConcurrentStateChangeError) TextMessage() string {
	return "agents.yaml or .agents/registry.lock changed while realization was preparing\nretry the command against current project state"
}
func (*ConcurrentStateChangeError) Error() string {
	return "agents.yaml or .agents/registry.lock changed while realization was preparing; retry the command against current project state"
}

// Error keeps the diagnostic the realization path has always emitted.
func (err *MaterializationError) TextMessage() string {
	if text := diagnostic.AdviceText(err.Err); text != "" {
		return fmt.Sprintf("materialize %s: %s", diagnostic.Escape(err.Source), text)
	}
	return ""
}
func (err *MaterializationError) Error() string {
	return fmt.Sprintf("materialize %s: %v", err.Source, err.Err)
}

// Unwrap exposes the loader failure.
func (err *MaterializationError) Unwrap() error {
	return err.Err
}

var errUnlocked = errors.New("not every declared dependency is locked")

// Result describes a realization plan without exposing rendered file bodies.
type Result struct {
	EvidenceChanges []realize.Operation  `json:"-"`
	SkillLayout     adapter.SkillLayout  `json:"-"`
	PackageContents *cli.PackageContents `json:"-"`
	Agents          []string             `json:"agents"`
	Plan            realize.Plan         `json:"plan"`
	Notices         []adapter.Notice     `json:"notices,omitempty"`
	RolledBack      bool                 `json:"rolledBack,omitempty"`

	setupFiles         []string
	dependencyRecovery string
	// first reports a realization of a project the lock records no output for.
	first bool
}

// InitFreshnessNotices previews the same startup hook coverage that check reports.
func InitFreshnessNotices(ctx context.Context, in cli.Invocation, agents []string, policy freshness.Policy) ([]cli.Notice, error) {
	hook, enabled := freshness.HookPackage(policy)
	if !enabled || !(slices.Contains(agents, "grok") || slices.Contains(agents, "copilot")) {
		return nil, nil
	}
	root, err := realize.OpenProjectRoot(in.ProjectDirectory)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	adapters, ids, err := selectAdapters(agents, adapter.SkillLayout{})
	if err != nil {
		return nil, err
	}
	packages := []adapter.Package{hook}
	_, copilotRoot, err := configureNativeHooks(ctx, root, adapters, ids, packages)
	if err != nil {
		return nil, err
	}
	notices, err := adapter.CheckCapabilities(adapters, packages)
	if err != nil {
		return nil, err
	}
	return realizationNotices(in, freshnessAdvice(ctx, in, notices, agents, copilotRoot), false, true), nil
}

func freshnessAdvice(ctx context.Context, in cli.Invocation, notices []adapter.Notice, agents []string, copilotRoot bool) []adapter.Notice {
	// Copilot imports Claude's settings from the repository root only, and
	// nothing shows that it displays the result of the imported hook.
	if slices.Contains(agents, "claude-code") && slices.Contains(agents, "copilot") {
		reason := "the project is outside a supported Git root."
		if copilotRoot {
			reason = "it is not verified to show results from Claude Code's hook."
		}
		notices = append(notices, adapter.Notice{Code: adapter.CodeHookSkipped, Message: fmt.Sprintf("Copilot skipped %s hook %q (session-start): %s", freshness.Source, freshness.ArtifactID, reason)})
	}
	command := cli.ProjectCommand(cli.RecoveryProject(ctx, in.ProjectDirectory), "acr", "outdated")
	var names []string
	kept := notices[:0]
	for _, n := range notices {
		if n.Code != adapter.CodeHookSkipped || !freshness.RoutineRealizationNotice(n) {
			kept = append(kept, n)
			continue
		}
		if in.Output == cli.OutputJSON {
			n.Message += " To check, run " + command
			kept = append(kept, n)
		} else {
			agent, _, _ := strings.Cut(n.Message, " skipped ")
			names = append(names, agent)
		}
	}
	if len(names) > 0 {
		kept = append(kept, adapter.Notice{Code: adapter.CodeHookSkipped, Message: fmt.Sprintf("%s may not show package updates at session start. To check, run:\n%s", strings.Join(names, " and "), command)})
	}
	return kept
}

// Run renders and executes one realization mode against the project's own
// persisted dependency state.
func (service *Service) Run(ctx context.Context, projectDirectory string, selected []string, mode realize.Mode) (Result, error) {
	return service.run(ctx, projectDirectory, selected, mode, false, false, nil, nil)
}

// ApplyResolved realizes the dependencies a preceding resolution committed.
func (service *Service) ApplyResolved(ctx context.Context, projectDirectory string, resolved dependency.ChangeResult, publishCache bool) (Result, error) {
	return service.run(ctx, projectDirectory, nil, realize.ModeApply, false, publishCache, &resolved, nil)
}

func (service *Service) run(ctx context.Context, projectDirectory string, selected []string, mode realize.Mode, track, publishCache bool, resolved *dependency.ChangeResult, invocation *cli.Invocation) (result Result, err error) {
	root, err := realize.OpenProjectRoot(projectDirectory)
	if err != nil {
		return Result{}, err
	}
	defer root.Close()
	if resolved == nil {
		if err := dependency.CheckMissingProjectLock(root, service.platform); err != nil {
			return Result{}, err
		}
	}
	if track {
		ctx = realize.WithoutGitExclusion(ctx)
	}
	ctx = dependency.WithPackageCache(ctx, root, publishCache)
	admitted, err := service.admitWindows(ctx, root)
	var pending *realize.PendingTransactionError
	needsAdmission := runtime.GOOS == "windows" && mode == realize.ModeApply && errors.As(err, &pending)
	if err != nil && !needsAdmission {
		return Result{}, err
	}
	// Only a command that resolves dependencies upgrades a stale agents.yaml.
	load := dependency.LoadRootStateForEdit
	if mode == realize.ModeCheck || resolved == nil {
		load = dependency.LoadRootStateFiles
	}
	var rolledBack bool
	var project *realize.ProjectClaim
	if mode == realize.ModeApply {
		project, err = realize.ClaimRootProjectContext(ctx, root)
		if err != nil {
			return Result{}, err
		}
		defer func() { err = errors.Join(err, project.Close()) }()
		if runtime.GOOS == "windows" {
			// Reinspect under the claim. The previous writer may have finished,
			// or left a journal after our journal-free admission.
			if err := dependency.CheckWindowsProjectTransactions(root); err != nil {
				if !errors.As(err, &pending) {
					return Result{}, err
				}
				if err := dependency.AuthorizePendingRootRecovery(root); err != nil {
					return Result{}, err
				}
				rolledBack, err = project.Recover(ctx)
				if err != nil {
					return Result{RolledBack: rolledBack}, err
				}
				needsAdmission = true
			}
			if needsAdmission {
				admitted, err = service.admitWindows(ctx, root)
				if err != nil {
					return Result{RolledBack: rolledBack}, err
				}
			} else if err := dependency.CheckRootStateFiles(root, admitted); err != nil {
				return Result{}, err
			}
		} else {
			rolledBack, err = service.recoverForApply(ctx, project, load, nil, nil)
			if err != nil {
				return Result{RolledBack: rolledBack}, err
			}
		}
	} else if mode == realize.ModeCheck || mode == realize.ModeDryRun {
		// Refuse known pending work before fetching packages. Only an unselected
		// preview of a validated rollback can give the ordinary no-agent error.
		// The engine still rechecks and reports non-blocking staging notes.
		if _, err := realize.InspectRootTransactions(root); err != nil {
			var pending *realize.PendingTransactionError
			if mode == realize.ModeDryRun && len(selected) == 0 && errors.As(err, &pending) && pending.Phase == realize.PendingRollback {
				// The rooted loader validates both state and the realization ledger.
				if state, _, loadErr := dependency.LoadRootStateForEdit(root); loadErr == nil && len(state.Project.Agents) == 0 {
					return Result{}, noAgentsSelected(cli.RecoveryProject(ctx, root.Name()), nil)
				}
			}
			return Result{}, err
		}
	}
	state, files, err := load(root)
	if err != nil {
		return Result{RolledBack: rolledBack}, err
	}
	if resolved == nil && files[0].BeforeExists && !files[1].BeforeExists {
		return Result{RolledBack: rolledBack}, dependency.MissingLockError(projectDirectory, service.platform)
	}
	if admitted != nil && !reflect.DeepEqual(admitted, files) {
		return Result{RolledBack: rolledBack}, &ConcurrentStateChangeError{}
	}
	// Recovery or another writer can replace the lock between resolution and
	// this claim. Never realize different versions from the ones we report.
	if resolved != nil && !slices.EqualFunc(resolved.Dependencies, state.Lock.Dependencies, func(a, b dependency.LockedDependency) bool {
		return reflect.DeepEqual(a, b)
	}) {
		return Result{RolledBack: rolledBack}, &ConcurrentStateChangeError{}
	}
	desired := state
	if err := dependency.ApplyOfferedAgents(&desired.Project, files[0], invocation); err != nil {
		return Result{RolledBack: rolledBack}, err
	}
	if track {
		desired.Project.EnableTrackedRealization()
	}
	result, err = service.runRootStateFrom(ctx, root, state, files, desired, selected, mode, project, nil, nil, invocation)
	result.RolledBack = rolledBack
	// A healthy check already verified local packages during materialization.
	var local *dependency.LocalSourceError
	if mode == realize.ModeCheck && invocation != nil && invocation.Output == cli.OutputText && result.dependencyRecovery == "" && (errors.Is(err, errUnlocked) || errors.As(err, &local)) {
		result.dependencyRecovery = dependency.RecoveryAdvice(root.Name(), state)
	}
	return result, err
}

// admitWindows checks exact state and packages before claiming a clean
// checkout, or under the claim after recovery.
func (service *Service) admitWindows(ctx context.Context, root *os.Root) ([]realize.StateFile, error) {
	if runtime.GOOS != "windows" {
		return nil, nil
	}
	if err := dependency.CheckWindowsProjectTransactions(root); err != nil {
		return nil, err
	}
	state, before, err := dependency.LoadRootStateForEdit(root)
	if err != nil {
		return nil, err
	}
	if err := dependency.CheckWindowsProjectState(state); err != nil {
		return nil, err
	}
	return before, service.checkWindowsPackages(ctx, state)
}

func (service *Service) checkWindowsPackages(ctx context.Context, state dependency.State) error {
	resolver, ok := service.loader.(*dependency.Resolver)
	if !ok {
		return errors.New("Windows project admission requires the GitHub package resolver")
	}
	return resolver.CheckWindowsPackages(ctx, state)
}

func (service *Service) recoverForApply(ctx context.Context, project *realize.ProjectClaim, load func(*os.Root) (dependency.State, []realize.StateFile, error), before []realize.StateFile, proposed []dependency.LockedDependency) (bool, error) {
	root := project.Root()
	// Check live and recovered local rows before journal recovery can write.
	if err := dependency.AuthorizeRootRecovery(root); err != nil {
		return false, err
	}
	if state, files, loadErr := load(root); loadErr != nil {
		// Only rollback can repair unreadable state. Refuse before recovery
		// can clean abandoned staging.
		journal, committed, err := realize.RootRecoveryBeforeImages(root)
		if err != nil {
			return false, err
		}
		if journal == nil {
			var decodeErr *dependency.LockDecodeError
			if errors.As(loadErr, &decodeErr) {
				if conflict := committed.CommittedLockDecodeConflict(decodeErr.Contents, decodeErr.Err); conflict != nil {
					return false, conflict
				}
			}
			return false, loadErr
		}
	} else {
		// During freshness install, an authorized local source may have changed
		// since its last lock. Verify the proposed refresh against the same
		// observed state. Pending recovery still validates the live lock.
		if before != nil {
			if !reflect.DeepEqual(before, files) {
				return false, &ConcurrentStateChangeError{}
			}
			if _, err := realize.InspectRootTransactions(root); err == nil {
				state.Lock.Dependencies = proposed
			} else {
				var pending *realize.PendingTransactionError
				if !errors.As(err, &pending) {
					return false, err
				}
			}
		}
		// Valid locked local content still has to match before any mutation.
		for _, locked := range state.Lock.Dependencies {
			if locked.Kind == dependency.ResolutionLocal {
				loader, ok := service.loader.(projectPackageLoader)
				if !ok {
					return false, &MaterializationError{Source: locked.Source, Err: fmt.Errorf("local sources require a project-aware materializer")}
				}
				_, cleanup, err := loader.MaterializeLockedAt(ctx, root.Name(), locked)
				if err != nil {
					if bindingErr := realize.VerifyProjectRoot(root); bindingErr != nil {
						return false, bindingErr
					}
					return false, &MaterializationError{Source: locked.Source, Err: err}
				}
				if err := cleanup(); err != nil {
					return false, err
				}
			}
		}
	}
	return project.Recover(ctx)
}

// ApplyReconciled replays a proposed lock and publishes it with native outputs
// only if the exact project and lock observed before resolution still match.
func (service *Service) ApplyReconciled(ctx context.Context, root *os.Root, state dependency.State, before []realize.StateFile) (result Result, err error) {
	if state.Project.TrackRealized {
		ctx = realize.WithoutGitExclusion(ctx)
	}
	ctx = dependency.WithPackageCache(ctx, root, false)
	ctx = context.WithValue(ctx, installCompilerKey{}, cli.Invocation{Command: cli.CommandFreshness})
	project, err := realize.ClaimRootProjectContext(ctx, root)
	if err != nil {
		return Result{}, err
	}
	defer func() { err = errors.Join(err, project.Close()) }()
	rolledBack, err := service.recoverForApply(ctx, project, dependency.LoadRootStateForEdit, before, state.Lock.Dependencies)
	if err != nil {
		return Result{RolledBack: rolledBack}, err
	}
	result, err = service.runRootStateFrom(ctx, root, dependency.State{}, before, state, nil, realize.ModeApply, project, nil, nil, &cli.Invocation{Command: cli.CommandFreshness})
	result.RolledBack = rolledBack
	if files, ok := errors.AsType[adapter.BlockedOutputs](err); ok {
		return result, blockedFailure(files, "", cli.ProjectCommand(root.Name(), "acr", "install"))
	}
	return result, err
}

// RunState renders and executes one realization mode against a caller-supplied
// dependency state. In apply mode the supplied state is what the transactional
// finalizer persists, alongside the next ownership ledger.
func (service *Service) RunState(ctx context.Context, projectDirectory string, state dependency.State, selected []string, mode realize.Mode) (result Result, err error) {
	root, err := realize.OpenProjectRoot(projectDirectory)
	if err != nil {
		return Result{}, err
	}
	defer root.Close()
	expected, _, err := dependency.LoadRootStateForEdit(root)
	if err != nil {
		return Result{}, err
	}
	return service.runRootStateFrom(ctx, root, expected, nil, state, selected, mode, nil, nil, nil, nil)
}

// ApplyStateFromWithVendorTrees applies migration state and the new vendor
// packages it declares in the same journal. planVendors observes the project
// under the mutation claim, after recovery.
func (service *Service) ApplyStateFromWithVendorTrees(ctx context.Context, project *realize.ProjectClaim, expected, state dependency.State, selected []string, planVendors func() (realize.VendorTreeChanges, error)) (Result, error) {
	return service.runRootStateFrom(ctx, project.Root(), expected, nil, state, selected, realize.ModeApply, project, planVendors, nil, nil)
}

func (service *Service) runRootStateFrom(ctx context.Context, root *os.Root, expected dependency.State, expectedFiles []realize.StateFile, state dependency.State, selected []string, mode realize.Mode, project *realize.ProjectClaim, planVendors func() (realize.VendorTreeChanges, error), removal *uninstallRecovery, invocation *cli.Invocation) (result Result, err error) {
	ctx = adapter.WithSkillSettings(ctx)
	projectDirectory := root.Name()
	realizeCommand := cli.ProjectCommand(cli.RecoveryProject(ctx, projectDirectory), "acr", "realize")
	tracked := state.Project.TrackRealized
	localSettings := ctx
	if tracked {
		ctx = adapter.WithDefaultSkillSettings(realize.WithoutGitExclusion(ctx))
	}
	agentIDs := append([]string(nil), selected...)
	if len(agentIDs) == 0 {
		agentIDs = append(agentIDs, state.Project.Agents...)
	}
	ownsShared := coversConfiguredAgents(agentIDs, state.Project.Agents)
	committed, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return Result{}, err
	}
	// An explicit --agent list is a non-persisting subset override, so the
	// agents it omits keep their outputs and their ledger entries. An empty
	// list means the persisted selection, which is the project's whole desired
	// set: deselecting an agent there still removes what it left behind.
	//
	// The shared skill surface follows the same rule at target granularity:
	// an invocation that covers the whole configured selection owns it, and a
	// strict subset leaves it exactly as it is.
	scoped, carried := committed, realize.Ledger{SchemaVersion: committed.SchemaVersion}
	if len(selected) != 0 {
		scoped, carried, err = splitLedger(committed, agentIDs, ownsShared)
		if err != nil {
			return Result{}, err
		}
	}
	// Grok reads what configured agents write and what an omitted agent keeps.
	retainedAgents, retainedShared := dependency.OutputOwners(carried)
	projectAgents := slices.Concat(agentIDs, state.Project.Agents, retainedAgents)
	visible := adapter.Selection{Agents: projectAgents, SharedSkills: state.Project.SharedSkills || retainedShared}
	skillLayout := visible.SkillLayout(ctx)

	// A shared-only ledger can be reconciled by the coordinator alone.
	if len(agentIDs) == 0 {
		owners, shared := dependency.OutputOwners(committed)
		if !shared || len(owners) != 0 {
			return Result{}, noAgentsSelected(cli.RecoveryProject(ctx, root.Name()), owners)
		}
	}
	adapters, agentIDs, err := selectAdapters(agentIDs, skillLayout)
	if err != nil {
		return Result{}, err
	}
	if err := refuseWithoutHostAgents(agentIDs, slices.Concat(state.Project.Agents, retainedAgents), "grok", "Grok reads the files that agent realizes", []string{"claude-code", "codex", "cursor"}); err != nil {
		return Result{}, err
	}
	if err := refuseCopiesOfRetained(agentIDs, carried, "grok", "Grok", []string{"claude-code", "codex"}); err != nil {
		return Result{}, err
	}
	if err := refuseWithoutHostAgents(agentIDs, slices.Concat(state.Project.Agents, retainedAgents), "copilot", "Copilot reads the files that agent realizes", []string{"claude-code", "codex", "grok"}); err != nil {
		return Result{}, err
	}
	if err := refuseCopiesOfRetained(agentIDs, carried, "copilot", "Copilot", []string{"claude-code", "codex", "grok"}); err != nil {
		return Result{}, err
	}
	if err := refuseRetiredSkillTrees(agentIDs, state.Project.SharedSkills && ownsShared, carried, skillLayout); err != nil {
		return Result{}, err
	}
	if len(state.Project.Dependencies) != len(state.Lock.Dependencies) {
		return Result{}, diagnostic.WithAdvice(errUnlocked, "run `"+cli.ProjectCommand(cli.RecoveryProject(ctx, projectDirectory), "acr", "install")+"` before realization")
	}
	policy, persistPolicy := freshness.Resolve(state.Project.Freshness, "", false)

	evidence, err := readCheckoutEvidence(ctx, root, committed, mode, selected)
	if err != nil {
		return Result{}, err
	}
	appliedBefore, applied, receiptProblem := evidence.file, evidence.eligible, evidence.problem
	var ignoreBefore realize.StateFile
	var ignoreExists bool
	if !tracked {
		ignoreBefore, ignoreExists, err = realize.ReadRootStateFile(root, appliedIgnorePath)
		if err != nil {
			return Result{}, err
		}
	}
	retry := cli.RealizeRecoveryCommand(ctx, projectDirectory, selected, mode == realize.ModeDryRun)
	receiptAdvice := []string{
		"after a pulled lock bump, review/back up edits, delete only the reported generated-only files, and run `" + retry + "`",
		"preserve shared files and .agents/registry.lock (see docs/troubleshooting.md)",
	}
	defer func() {
		var conflict *realize.ConflictError
		if receiptProblem != "" && errors.As(err, &conflict) {
			for _, operation := range conflict.Operations {
				if operation.OwnershipBefore == realize.OwnershipGenerated {
					err = diagnostic.WithAdvice(diagnostic.WithAdvice(diagnostic.WithAdvice(err, receiptProblem), receiptAdvice[0]), receiptAdvice[1])
					break
				}
			}
		}
	}()
	appliedCarried := realize.Ledger{SchemaVersion: applied.SchemaVersion}
	if len(selected) != 0 {
		_, appliedCarried, err = splitLedger(applied, agentIDs, ownsShared)
		if err != nil {
			return Result{}, err
		}
	}

	// Deferred before the package cleanups so it runs after them: a cleanup
	// failure fails the command, and a failed command must not prune.
	var directories realize.DirectoryCleanup
	defer func() {
		if err == nil {
			result.Notices = append(result.Notices, directoryNotices(directories.Prune(project))...)
		}
	}()
	packages := make([]adapter.Package, 0, len(state.Lock.Dependencies))
	var contents cli.PackageContents
	var cleanups []func() error
	var firstLocalFailure error
	defer func() {
		for index := len(cleanups) - 1; index >= 0; index-- {
			err = errors.Join(err, cleanups[index]())
		}
	}()
	for _, locked := range state.Lock.Dependencies {
		var materialized dependency.MaterializedPackage
		var cleanup func() error
		var loadErr error
		if loader, ok := service.loader.(projectPackageLoader); ok {
			materialized, cleanup, loadErr = loader.MaterializeLockedAt(ctx, projectDirectory, locked)
		} else {
			materialized, cleanup, loadErr = service.loader.MaterializeLocked(ctx, locked)
		}
		if loadErr != nil {
			if err := realize.VerifyProjectRoot(root); err != nil {
				return Result{}, err
			}
			failure := &MaterializationError{Source: locked.Source, Err: loadErr}
			var local *dependency.LocalSourceError
			if mode == realize.ModeCheck && errors.As(loadErr, &local) {
				// A removal suggestion also depends on the remaining packages.
				if firstLocalFailure == nil {
					firstLocalFailure = failure
				}
				continue
			}
			if mode == realize.ModeCheck {
				combined := errors.Join(firstLocalFailure, failure)
				if missing := dependency.UnavailableLocalDirectories(projectDirectory, state.Project); missing != "" {
					detail := diagnostic.Escape(failure.Error()) + "\n" + missing + "\nRestore the local directories and resolve the package error before retrying."
					if errors.As(firstLocalFailure, &local) {
						detail = diagnostic.Escape(local.Error()) + "\n" + detail
					}
					return Result{dependencyRecovery: detail}, combined
				}
				if firstLocalFailure != nil {
					return Result{dependencyRecovery: diagnostic.AdviceText(combined)}, combined
				}
			}
			return Result{}, failure
		}
		cleanups = append(cleanups, cleanup)
		kinds := materialized.Manifest.Artifacts.LayoutContents()
		contents.Rules = contents.Rules || kinds.Rules
		contents.Skills = contents.Skills || kinds.Skills
		contents.Scripts = contents.Scripts || kinds.Scripts
		packages = append(packages, adapter.Package{Source: locked.Source, Root: os.DirFS(materialized.Root), Manifest: materialized.Manifest})
	}
	if err := realize.VerifyProjectRoot(root); err != nil {
		return Result{}, err
	}
	if firstLocalFailure != nil {
		return Result{}, firstLocalFailure
	}
	// Check locked packages before package-sensitive adapter preflights. An
	// uninstall can fall back to removing only the requested ownership.
	var incompatible error
	if !service.publicationLayout {
		incompatible = adapter.CheckPackageCompatibility(packages, runtime.GOOS)
	}
	if incompatible != nil && (removal == nil || runtime.GOOS == "windows") {
		return Result{}, incompatible
	}
	var sharingNotice cli.Notice
	command := cli.CommandRealize
	if invocation != nil {
		command = invocation.Command
	}
	autoAntigravity := invocation != nil && (command == cli.CommandRealize || command == cli.CommandUpdate || command == cli.CommandCheck) && slices.Contains(agentIDs, "antigravity")
	conflictingSharing := contents.Skills && state.Project.SharedSkills && len(visible.SkillLayout(adapter.WithDefaultSkillSettings(ctx)).DuplicateSkills()) > 0
	if conflictingSharing && command == cli.CommandFreshness {
		persisted, _, err := dependency.LoadRootStateForEdit(root)
		if err != nil {
			return Result{}, err
		}
		retry := "realize"
		if len(persisted.Project.Dependencies) != len(persisted.Lock.Dependencies) {
			retry = "install"
		}
		return Result{}, &realize.ConflictError{Operations: []realize.Operation{{
			Kind: realize.OperationConflict, Path: dependency.ProjectFilename,
			Reason: fmt.Sprintf("sharedSkills would load package skills twice with the current agent settings. Run %s to update the project layout", cli.ProjectCommand(projectDirectory, "acr", retry)),
		}}}
	}
	if len(selected) == 0 && expectedFiles != nil && (autoAntigravity || conflictingSharing) {
		before := state.Project.SharedSkills
		if err := checkProjectCapabilities(ctx, root, &state.Project, packages, command); err != nil {
			return Result{}, err
		}
		if state.Project.SharedSkills != before {
			sharingNotice, err = dependency.SharedSkillsNotice(expectedFiles[0].BeforeContent, state.Project.SharedSkills, mode != realize.ModeApply)
			if err != nil {
				return Result{}, err
			}
		}
		projectAgents = slices.Concat(state.Project.Agents, retainedAgents)
		visible = adapter.Selection{Agents: projectAgents, SharedSkills: state.Project.SharedSkills || retainedShared}
		skillLayout = visible.SkillLayout(ctx)
		adapters, agentIDs, err = selectAdapters(state.Project.Agents, skillLayout)
		if err != nil {
			return Result{}, err
		}
	}
	snapshot := adapter.SnapshotFromRoot(root, selected...)
	engine := service.engine.WithRecoveryCommand(retry)
	var instructions []byte
	if !tracked {
		instructions, err = loadProjectInstructions(ctx, root, agentIDs)
		if err != nil {
			return Result{}, err
		}
	}
	blockers := adapter.BlockedOutputs{}
	compiler := projectCompiler(ctx)
	var intents []realize.Intent
	var notices []adapter.Notice
	grokHookLayout, copilotHookLayout := false, false
	if removal != nil && removal.vendor != nil && mode == realize.ModeApply {
		planVendors = func() (realize.VendorTreeChanges, error) { return removal.vendor.JournalCleanup(root) }
	}
	lockedPackages := packages
	if incompatible != nil {
		sourceMode := len(instructions) != 0
		scoped, carried, appliedCarried = scopeUninstallRecovery(scoped, carried, applied, appliedCarried, removal.source, sourceMode)
		comparison, _, comparisonErr := realize.RootComparisonLedger(root, scoped, applied)
		if comparisonErr != nil {
			return Result{}, comparisonErr
		}
		intents, notices, err = planUninstallRecovery(ctx, snapshot, comparison, removal.source, sourceMode)
		notices = append(notices, adapter.Notice{
			Code:    "uninstall_retained_incompatible",
			Message: fmt.Sprintf("uninstall skipped rendering surviving packages and retained their existing ownership: %v", incompatible),
		})
	} else {
		// A subset that keeps another host's hook entries would leave that
		// binding as it was, so it must select that host too.
		if slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Hooks) != 0 }) {
			kept := retainedHookAdapters(carried)
			for _, id := range agentIDs {
				if err := refuseWithoutHostAgents(agentIDs, kept.Agents, id, "the retained host also runs these hooks", kept.HookImporters(id)); err != nil {
					return Result{}, err
				}
			}
		}
		if err := refuseBorrowedOutputs(agentIDs, state.Project.Agents, projectAgents, state.Project.SharedSkills && ownsShared, packages, carried, skillLayout); err != nil {
			return Result{}, err
		}
		if hookPackage, present := freshness.HookPackage(policy); present {
			packages = append(packages, hookPackage)
		}
		if err := refuseCopilotOverlap(visible, agentIDs, state.Project.Agents, ownsShared, packages, carried, appliedCarried); err != nil {
			return Result{}, err
		}
		if !service.publicationLayout {
			grokHookLayout, copilotHookLayout, err = configureNativeHooks(ctx, root, adapters, agentIDs, packages)
			if err != nil {
				return Result{}, err
			}
		}
		var hookHosts adapter.Selection
		if grokHookLayout {
			hookHosts.Agents = append(hookHosts.Agents, "grok")
		}
		if slices.Contains(agentIDs, "cursor") {
			hookHosts.Agents = append(hookHosts.Agents, "cursor")
		}
		for i, candidate := range adapters {
			var check func() error
			switch native := candidate.(type) {
			case claudecode.Adapter:
				native.StandDown = hookHosts.HookImporters("claude-code")
				native.FreshnessStandDown, check, err = freshnessStandDown(snapshot, carried, agentIDs, visible, policy, "cursor")
				adapters[i] = native
			case cursor.Adapter:
				native.StandDown = hookHosts.HookImporters("cursor")
				native.FreshnessStandDown, check, err = freshnessStandDown(snapshot, carried, agentIDs, visible, policy, "claude-code")
				adapters[i] = native
			}
			if err != nil {
				return Result{}, err
			}
			if check != nil {
				engine = engine.WithInputCheck(check)
			}
		}
		if slices.Contains(agentIDs, "grok") {
			if err := planGrokSkills(packages, skillLayout); err != nil {
				return Result{}, err
			}
		}
		coordinator, coordinatorErr := adapter.NewCoordinator(compiler, adapters...)
		if coordinatorErr != nil {
			return Result{}, coordinatorErr
		}
		coordinator.SeeAgents(projectAgents, state.Project.Agents, carried, skillLayout)
		coordinator.ProjectInstructions = instructions
		comparison, _, comparisonErr := realize.RootComparisonLedger(root, scoped, applied)
		if comparisonErr != nil {
			return Result{}, comparisonErr
		}
		render := coordinator.RealizeWithNotices
		if service.publicationLayout {
			render = coordinator.RenderForPublication
		}
		coordinator.CompareUnowned = compiler.CompareUnowned || len(committed.Targets) == 0
		intents, notices, err = render(ctx, snapshot, packages, comparison, priorConfigOptions(scoped))
		if extra, ok := errors.AsType[*adapter.ProjectionConflicts](err); ok && coordinator.CompareUnowned {
			maps.Copy(blockers, extra.Paths)
			intents, err = extra.Intents, nil
		}
		// Check and the first realization say once how to see updates the
		// selected agents cannot show at session start. Init says it before
		// saving the selection; install says it after its dependency step.
		// JSON names each skipped hook on every run.
		advised := invocation
		if install, ok := ctx.Value(installCompilerKey{}).(cli.Invocation); advised == nil && ok && install.Command == cli.CommandInstall {
			advised = &install
		}
		setup := mode == realize.ModeApply && (len(committed.Targets) == 0 || advised != nil && (advised.ChooseInstallSetup != nil || advised.AddingInstallAgents))
		if advised != nil && policy != freshness.PolicyNone && !cli.IsInit(ctx) && (command == cli.CommandCheck || setup || advised.Output == cli.OutputJSON) {
			notices = freshnessAdvice(ctx, *advised, notices, agentIDs, copilotHookLayout)
		}
	}
	if bindingErr := realize.VerifyProjectRoot(root); bindingErr != nil {
		return Result{}, bindingErr
	}
	for _, declaration := range state.Project.Dependencies {
		if declaration.Requested == dependency.RequestedLocal {
			message, text := dependency.LocalInstallNotice(ctx, projectDirectory, declaration)
			notices = append(notices, adapter.Notice{Code: "local_dependency", Message: message, TextMessage: text})
		}
	}
	if err != nil {
		var unsupported *adapter.UnsupportedError
		if errors.As(err, &unsupported) {
			proposed := state.Project
			// A subset can omit a rule host or leave shared skills stale.
			// Full realization chooses the skill layout before writing anything.
			needsSharing := slices.ContainsFunc(unsupported.Combinations, func(c adapter.UnsupportedCombination) bool {
				return c.AdapterID == "antigravity" && c.Kind == adapter.ArtifactSkill
			})
			skills := slices.ContainsFunc(lockedPackages, func(p adapter.Package) bool { return len(p.Manifest.Artifacts.Skills) > 0 })
			proposed.Agents = setup.Union(proposed.Agents, agentIDs)
			if (!ownsShared || needsSharing) && len(proposed.Agents) == len(state.Project.Agents) {
				full := proposed
				valid, checkErr := validSelection(ctx, root, &full, lockedPackages, unsupported, state.Project.SharedSkills, skills, cli.CommandRealize)
				if checkErr != nil {
					return Result{}, checkErr
				}
				if valid {
					unsupported.Choices = []string{"  - For all selected agents, run " + cli.RecoveryCommand(ctx, cli.CommandRealize, []string{})}
					return Result{}, err
				}
			}
			if slices.Equal(proposed.Agents, []string{"antigravity"}) {
				// Removing the sole agent cannot yield a usable selection.
				companion := proposed
				companion.Agents = append(slices.Clone(proposed.Agents), "codex")
				valid, checkErr := validSelection(ctx, root, &companion, lockedPackages, unsupported, state.Project.SharedSkills, skills, cli.CommandRealize)
				if checkErr != nil {
					return Result{}, checkErr
				}
				if valid {
					unsupported.Choices = []string{"  - Add a companion: " + cli.SetupRecoveryCommand(ctx, companion.Agents)}
				}
				return Result{}, err
			}
			options, optionErr := selectionOptions(ctx, root, proposed, lockedPackages, unsupported, state.Project.SharedSkills, cli.CommandRealize)
			if optionErr != nil {
				return Result{}, optionErr
			}
			unsupported.Choices = SelectionCommands(ctx, options)
		}
		var required *adapter.RetainedRuleError
		if errors.As(err, &required) {
			return Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("%s", required)
		}
		return Result{}, err
	}
	if incompatible == nil && state.Project.SharedSkills && ownsShared {
		shared, err := adapter.SharedSkillIntents(packages)
		if err != nil {
			return Result{}, err
		}
		intents = append(intents, shared...)
		sort.Slice(intents, func(left, right int) bool { return intents[left].Path < intents[right].Path })
	}
	var legacy realize.Ledger
	var migrationConflicts realize.ConflictError
	collectConflicts := func(err error) error {
		var conflict *realize.ConflictError
		if errors.As(err, &conflict) {
			migrationConflicts.Operations = append(migrationConflicts.Operations, conflict.Operations...)
			return nil
		}
		return err
	}
	if incompatible == nil {
		legacy, err = migratedCursorRules(ctx, root, packages, committed, evidence.bound, intents, projectAgents)
		if err := collectConflicts(err); err != nil {
			return Result{}, err
		}
	}
	if incompatible == nil && contents.Skills && len(selected) == 0 {
		for _, agent := range agentIDs {
			if skillLayout.Writes(agent) {
				continue
			}
			skills, err := migratedSkillFiles(ctx, root, packages, committed, evidence.bound, intents, agent, skillLayout.Tree(agent))
			if err := collectConflicts(err); err != nil {
				return Result{}, err
			}
			legacy.Targets = append(legacy.Targets, skills...)
		}
	}
	if len(migrationConflicts.Operations) != 0 && len(committed.Targets) != 0 {
		return Result{}, &migrationConflicts
	}
	for _, conflict := range migrationConflicts.Operations {
		blockers[conflict.Path] = conflict.Reason
	}
	if len(committed.Targets) == 0 && (len(blockers) != 0 || len(intents) != 0 || appliedBefore.BeforeExists && receiptProblem == "") {
		if err := checkRecoveryReceipt(root, appliedBefore, legacy, blockers, intents...); err != nil {
			return Result{}, err
		}
	} else if compiler.CompareUnowned {
		// A new package can also collide in a project that already has a ledger.
		if err := checkUnownedIntents(root, committed, blockers, intents); err != nil {
			return Result{}, err
		}
	}
	if len(legacy.Targets) != 0 {
		scoped, err = realize.MergeLedgers(scoped, legacy)
		if err != nil {
			return Result{}, err
		}
	}
	if len(instructions) > 0 {
		for _, ledger := range []realize.Ledger{committed, applied} {
			for _, target := range ledger.Targets {
				if err := realize.ValidateProjectInstructionTarget(root, target.Path); err != nil {
					return Result{}, err
				}
			}
		}
		for _, intent := range intents {
			if err := realize.ValidateProjectInstructionTarget(root, intent.Path); err != nil {
				return Result{}, err
			}
		}
	}
	if slices.Contains(projectAgents, "copilot") {
		if err := refuseRetainedCopilotRules(snapshot, intents, carried); err != nil {
			return Result{}, err
		}
	}
	if runtime.GOOS == "windows" && !service.publicationLayout {
		for i := range intents {
			if err := dependency.CheckWindowsCodexTarget(intents[i].Path, intents[i].Owner, intents[i].Entries); err != nil {
				return Result{}, err
			}
			// The admitted hook files are opened by PowerShell or Python,
			// not executed as native binaries. Keep their Unix modes on Unix.
			if intents[i].Mode == 0o755 && strings.HasPrefix(intents[i].Path, ".codex/hooks/") {
				intents[i].Mode = 0o644
			}
			intents[i].Mode = realize.NativeDataMode(intents[i].Mode)
		}
	}
	selectedAntigravity := slices.Contains(agentIDs, "antigravity")
	configuredAntigravity := slices.Contains(state.Project.Agents, "antigravity")
	if selectedAntigravity && len(notices) > 0 {
		deliversHooks := func(id string) bool { return id != "antigravity" && id != "grok" && id != "copilot" }
		activeCompanions := slices.DeleteFunc(slices.Clone(agentIDs), func(id string) bool {
			return !deliversHooks(id) && !(id == "grok" && grokHookLayout) && !(id == "copilot" && copilotHookLayout)
		})
		var recovery string
		switch {
		case len(activeCompanions) > 0:
			recovery = fmt.Sprintf(" ACR registers this hook for %s in this realization.", strings.Join(activeCompanions, ", "))
		case slices.ContainsFunc(state.Project.Agents, deliversHooks):
			recovery = " Run " + realizeCommand + " without --agent to register this hook for the compatible agents already in agents.yaml."
		default:
			recovery = " Add claude-code, codex, or cursor to agents.yaml and run " + realizeCommand + " to register this hook for that agent."
		}
		for i := range notices {
			if notices[i].Code == adapter.CodeHookSkipped && strings.HasPrefix(notices[i].Message, "Antigravity skipped") {
				notices[i].Message += recovery
			}
		}
	}
	// A tracked realization deletes the unedited files it recorded and no longer
	// writes, and leaves staging to the user.
	retired := map[string]bool{}
	if tracked && !state.Project.SharedSkills && ownsShared {
		retireCopies(scoped, retired, realize.SharedSurfaceRoot+"/")
	}
	if slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Skills) != 0 }) {
		skills, err := realizedSkillTrees(root, intents, carried)
		if err != nil {
			return Result{}, err
		}
		if err := refuseStaleSkills(ctx, root, selected, scoped, state.Project.SharedSkills, tracked, skillLayout, skills, retired); err != nil {
			return Result{}, err
		}
		if tracked {
			notices = append(notices, skillLayout.LocalNotices(localSettings)...)
		}
		for _, name := range slices.Sorted(maps.Keys(skills)) {
			if strings.Contains(name, "/") {
				continue
			}
			actual := skillLayout.VisibleTrees(skills[name])
			if conflicts := actual.DuplicateSkills(); len(conflicts) > 0 {
				conflict := conflicts[0]
				if len(selected) == 0 {
					return Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("%s No native files were written.", conflict.Detail)
				}
				return Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("%s would retain extra copies of %s in %s. No native files were written. Run %s", conflict.Agents[0], name, strings.Join(conflict.Trees, " and "), cli.RecoveryCommand(ctx, cli.CommandRealize, []string{}))
			}
			for _, notice := range skillLayout.VisibleTrees(skills[name]).Notices(projectDirectory) {
				if !slices.Contains(notices, notice) {
					notices = append(notices, notice)
				}
			}
		}
	}
	if incompatible == nil && selectedAntigravity && skillLayout.Tree("antigravity") == realize.SharedSurfaceRoot && !(state.Project.SharedSkills && ownsShared) &&
		slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Skills) != 0 }) {
		return Result{}, fmt.Errorf("Antigravity loads package skills from %s, which this --agent selection leaves as it is. Run %s without --agent to use every agent in agents.yaml", realize.SharedSurfaceRoot, cli.ProjectCommand(projectDirectory, "acr", "realize"))
	}
	if incompatible == nil && (selectedAntigravity || (len(selected) != 0 && configuredAntigravity) || hasCarriedAntigravity(carried)) {
		// A publication gate realizes a temporary project the author cannot preview.
		preview := cli.AgentProjectCommand(projectDirectory, selected, "realize", "--dry-run")
		if service.publicationLayout {
			preview = "acr publish --dry-run in the package directory"
		}
		if err := verifyAntigravitySurfaces(packages, intents, scoped, carried, snapshot, agentIDs, selectedAntigravity && !configuredAntigravity, projectDirectory, preview); err != nil {
			return Result{}, err
		}
	}
	// An upgrade on a still-enabled surface must retain ownership
	// of an omitted tracked whole file. Standalone scripts, uninstall and surface
	// retirement use the planner's ordinary tracked-file ownership release.
	byPath := make(map[string]bool, len(intents))
	for _, intent := range intents {
		byPath[intent.Path] = true
	}
	desiredSources := make(map[string]bool, len(state.Lock.Dependencies))
	for _, locked := range state.Lock.Dependencies {
		desiredSources[locked.Source] = true
	}
	enabledAgents := make(map[string]bool, len(agentIDs))
	for _, agent := range agentIDs {
		enabledAgents[agent] = true
	}
	var candidates []realize.Target
	var paths []string
	for _, target := range scoped.Targets {
		if byPath[target.Path] || retired[target.Path] || target.Ownership != realize.OwnershipGenerated ||
			len(target.Entries) != 1 || target.Entries[0].ArtifactKind != realize.ArtifactFile {
			continue
		}
		entry := target.Entries[0]
		if strings.HasPrefix(target.Path, ".claude/scripts/") ||
			strings.HasPrefix(target.Path, ".codex/scripts/") ||
			strings.HasPrefix(target.Path, ".cursor/scripts/") {
			continue
		}
		if !desiredSources[entry.Source] ||
			(entry.Source == freshness.Source && entry.ArtifactID == freshness.ArtifactID && entry.SourcePath == freshness.SourcePath) {
			continue
		}
		if target.Owner == realize.OwnerCoordinator {
			if !state.Project.SharedSkills || !ownsShared {
				continue
			}
		} else if !enabledAgents[entry.Adapter] && !(slices.Contains(projectAgents, "grok") && strings.HasPrefix(target.Path, ".cursor/rules/")) {
			continue
		}
		if tracked {
			retired[target.Path] = true
			continue
		}
		if _, err := snapshot.ReadFile(target.Path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return Result{}, fmt.Errorf("inspect omitted managed file %q: %w", target.Path, err)
		}
		candidates = append(candidates, target)
		paths = append(paths, target.Path)
	}
	if len(retired) != 0 {
		ctx = realize.WithRetiredCopies(ctx, retired)
	}
	if len(paths) != 0 {
		tracked, err := realize.RootTrackedPaths(ctx, root, paths)
		if err != nil {
			return Result{}, fmt.Errorf("inspect Git-tracked omitted files: %w", err)
		}
		var conflicts []realize.Operation
		for _, target := range candidates {
			if tracked[target.Path] {
				const advice = "review the file, remove it from Git and the working tree, and retry"
				entry := target.Entries[0]
				reason := "was dropped by an upgraded package"
				if strings.HasPrefix(target.Path, ".cursor/rules/") || (!skillLayout.Writes(entry.Adapter) && strings.HasPrefix(target.Path, adapter.OwnSkillTree(entry.Adapter)+"/")) {
					reason = "would remain in the previous discovery tree"
				}
				conflicts = append(conflicts, realize.Operation{
					Kind: realize.OperationConflict, Path: target.Path,
					Reason: fmt.Sprintf("%q is tracked by Git and %s; its recorded managedHash is %s; %s", target.Path, reason, entry.ManagedHash, advice),
					Advice: advice,
				})
			}
		}
		if len(conflicts) != 0 {
			return Result{}, &realize.ConflictError{Operations: conflicts}
		}
	}
	var finalLedger realize.Ledger
	var finalLock []byte
	finalize := func(next realize.Ledger) ([]realize.StateFile, error) {
		live, files, err := dependency.LoadRootStateForEdit(root)
		if err != nil {
			return nil, err
		}
		if mode == realize.ModeApply {
			// Recheck file-incarnation evidence under the mutation claim. A
			// change during compilation requires a fresh committed comparison.
			if len(applied.Targets) != 0 || len(legacy.Targets) != 0 {
				liveApplied, err := realize.BoundAppliedReceipt(root, appliedBefore.Content)
				if err != nil {
					return nil, err
				}
				for _, retired := range legacy.Targets {
					if !slices.ContainsFunc(liveApplied.Targets, func(t realize.Target) bool { return reflect.DeepEqual(t, retired) }) {
						return nil, fmt.Errorf("legacy file %s changed during realization; review it and retry", retired.Path)
					}
				}
				_, eligible, err := realize.RootComparisonLedger(root, committed, liveApplied)
				if err != nil {
					return nil, err
				}
				if !reflect.DeepEqual(applied, eligible) {
					return nil, diagnostic.WithAdvice(fmt.Errorf("last-applied file metadata changed while realization was preparing"), "retry against current checkout state")
				}
			}
			if expectedFiles != nil && !reflect.DeepEqual(expectedFiles, files) ||
				expectedFiles == nil && !reflect.DeepEqual(expected, live) {
				return nil, &ConcurrentStateChangeError{}
			}
			if err := refuseTrackedApplied(ctx, root, selected); err != nil {
				return nil, err
			}
		}
		merged, err := realize.MergeLedgers(next, carried)
		if err != nil {
			return nil, err
		}
		// An existing lock can repair stale evidence on an empty project.
		emptyCheckout := files[1].BeforeExists && len(merged.Targets) == 0 && receiptProblem != ""
		if len(live.Lock.Realization) == 0 && !emptyCheckout {
			if err := checkReceiptCoverage(ctx, root, appliedBefore, live, merged, legacy.Targets...); err != nil {
				return nil, err
			}
			if len(live.UnlockedLocalPaths()) != 0 {
				if err := checkRecoveryReceipt(root, appliedBefore, merged, adapter.BlockedOutputs{}); err != nil {
					return nil, err
				}
			}
		}
		nextState := state
		completeTracked := tracked && len(selected) == 0
		if tracked && removal != nil && expected.Lock.Realization != nil {
			// Removing a package from a complete realization leaves a complete one.
			before, err := realize.DecodeLedger(expected.Lock.Realization)
			if err != nil {
				return nil, err
			}
			recorded, err := realizationHash(expected, before)
			if err != nil {
				return nil, err
			}
			completeTracked = recorded == expected.Lock.RealizationHash
		}
		if completeTracked || !reflect.DeepEqual(committed, merged) {
			encoded, err := realize.EncodeLedger(merged)
			if err != nil {
				return nil, err
			}
			nextState.Lock.Realization = encoded
		}
		if persistPolicy {
			nextState.Project.Freshness = string(policy)
		}
		if completeTracked {
			nextState.Lock.RealizationHash, err = realizationHash(nextState, merged)
			if err != nil {
				return nil, err
			}
		} else if !tracked {
			nextState.Lock.RealizationHash = ""
		}
		projectData, lockData, err := service.marshalState(nextState)
		if err != nil {
			return nil, err
		}
		projectData, err = dependency.PreserveSelectionEdit(files[0].BeforeContent, projectData)
		if err != nil {
			return nil, err
		}
		files[0].Content, files[0].Mode = projectData, 0o644
		files[1].Content, files[1].Mode = lockData, 0o644
		if removal != nil && removal.vendor != nil && files[1].BeforeExists && reflect.DeepEqual(nextState.Lock, live.Lock) {
			// Pruning a declaration without a lock row or realized ownership
			// need not normalize the surviving lock's bytes or permissions.
			files[1].Content, files[1].Mode = files[1].BeforeContent, files[1].BeforeMode
		}
		finalLedger, finalLock = merged, files[1].Content
		if mode != realize.ModeApply || tracked {
			return files, nil
		}
		nextApplied, err := realize.MergeLedgers(generatedLedger(next), appliedCarried)
		if err != nil {
			return nil, err
		}
		return append(files,
			appliedIgnore(ignoreBefore, ignoreExists),
			realize.AppliedReceiptState(appliedBefore, nextApplied, merged),
		), nil
	}
	var plan realize.Plan
	var runErr error
	if project != nil {
		plan, runErr = engine.ApplyClaimed(ctx, project, scoped, applied, intents, finalize, planVendors, carried)
	} else {
		plan, runErr = engine.RunRootStateFiles(ctx, root, scoped, applied, intents, mode, finalize, carried)
	}
	if runErr == nil && project != nil && mode == realize.ModeApply && !tracked {
		cleanup := realize.UnneededDirectories(root, appliedBefore.BeforeContent, finalLock, committed, finalLedger, plan)
		if removal != nil {
			// Uninstall prunes after it updates the local source grant.
			removal.cleanup = cleanup
		} else {
			directories = cleanup
		}
	}
	// Auxiliary evidence is journaled with product state, but does not represent
	// realization drift, a native change, or a reason to restart an agent.
	var setupFiles, removedCopies []string
	var evidenceChanges []realize.Operation
	operations := plan.Operations[:0]
	for _, operation := range plan.Operations {
		if mode == realize.ModeApply && runErr == nil && retired[operation.Path] && operation.DeletesFile() {
			removedCopies = append(removedCopies, operation.Path)
		}
		if runErr == nil && !state.Project.SharedSkills && strings.HasPrefix(operation.Path, realize.SharedSurfaceRoot+"/") &&
			operation.Kind == realize.OperationRemove && !operation.DeletesFile() && operation.OwnershipBefore == realize.OwnershipGenerated {
			command := "git -C " + diagnostic.ShellQuote(projectDirectory) + " --literal-pathspecs rm --cached"
			file := " -- " + diagnostic.ShellQuote(operation.Path)
			notices = append(notices, adapter.Notice{Code: "tracked_shared_skill_retained", Path: operation.Path,
				Message: "Git tracks this file. To stop tracking it and keep the working copy, run:\n" + command + file +
					"\nIf Git refuses, save both the staged and working versions. Then run this command, which drops the staged version:\n" + command + " -f" + file + "\nMove the reviewed copy outside the skill folders, then run:\n" + cli.ProjectCommand(projectDirectory, "acr", "realize")})
		}
		if operation.Path != appliedPath && operation.Path != appliedIgnorePath {
			operations = append(operations, operation)
		} else if operation.Kind != realize.OperationPreserve {
			evidenceChanges = append(evidenceChanges, operation)
			if mode == realize.ModeApply && runErr == nil {
				setupFiles = append(setupFiles, operation.Path)
			}
		}
	}
	plan.Operations = operations
	if len(removedCopies) != 0 {
		notices = append(notices, adapter.Notice{Code: "retired_skill_copy_removed", Message: removedCopiesLine(removedCopies)})
	}
	if mode == realize.ModeApply && runErr == nil && receiptProblem != "" && appliedBefore.BeforeExists {
		notices = append(notices, adapter.Notice{Code: "applied_evidence_unavailable", Message: strings.Join(append([]string{receiptProblem}, receiptAdvice...), "; "), TextMessage: strings.Join(append([]string{receiptProblem}, receiptAdvice...), "\n")})
	}
	if mode == realize.ModeApply && runErr == nil && tracked && len(selected) == 0 && plan.HasChanges() {
		notices = append(notices, adapter.Notice{Code: "stage_tracked_realization", Message: "Review the paths in .agents/registry.lock (or `" + cli.ProjectCommand(cli.RecoveryProject(ctx, projectDirectory), "acr", "verify", "--json") + "`) and stage the intended files and state. For reviewed files Git already ignores, use `" + cli.GitCommand(projectDirectory, "--literal-pathspecs", "add", "-f", "--", "PATH") + "` for each exact path or change your own ignore rules. ACR did not stage anything or edit Git exclusions."})
	}
	for _, note := range plan.TransactionNotes {
		if note.Message != "" {
			notices = append(notices, adapter.Notice{Code: note.Code, Path: note.Path, Message: note.Message})
		}
	}
	if sharingNotice.Code != "" && runErr == nil {
		notices = append(notices, adapter.Notice{Code: sharingNotice.Code, Message: sharingNotice.Message})
	}
	return Result{Agents: agentIDs, SkillLayout: skillLayout, EvidenceChanges: evidenceChanges, Plan: plan, Notices: notices, PackageContents: &contents, setupFiles: setupFiles, first: len(committed.Targets) == 0}, runErr
}

func configureNativeHooks(ctx context.Context, root *os.Root, adapters []adapter.Adapter, agentIDs []string, packages []adapter.Package) (grokHookLayout, copilotHookLayout bool, err error) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		return false, false, nil
	}
	for i, candidate := range adapters {
		switch native := candidate.(type) {
		case grok.Adapter:
			if !hasGrokPackageEvent(packages) {
				continue
			}
			prefix, found, err := realize.GitProjectPrefix(ctx, root)
			if err != nil {
				return false, false, fmt.Errorf("discover Git root for Grok hooks: %w", err)
			}
			if found {
				native.GitPrefix = &prefix
				adapters[i] = native
				grokHookLayout = true
			}
		case copilot.Adapter:
			if !slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Hooks) != 0 }) {
				continue
			}
			prefix, found, err := realize.GitProjectPrefix(ctx, root)
			if err != nil {
				return false, false, fmt.Errorf("discover Git root for Copilot hooks: %w", err)
			}
			copilotHookLayout = found && prefix == ""
			native.GitRoot = copilotHookLayout && !slices.Contains(agentIDs, "claude-code")
			adapters[i] = native
		}
	}
	return grokHookLayout, copilotHookLayout, nil
}

func directoryNotices(notes []realize.TransactionNote) []adapter.Notice {
	var notices []adapter.Notice
	for _, note := range notes {
		notices = append(notices, adapter.Notice{Code: note.Code, Path: note.Path, Message: note.Message})
	}
	return notices
}

// coversConfiguredAgents reports whether this invocation's selection includes
// every agent agents.yaml configures. An --agent list that omits one is a
// temporary subset: the agents it omits keep their outputs, and so does the
// shared skill surface they contribute to.
func coversConfiguredAgents(selected, configured []string) bool {
	chosen := make(map[string]struct{}, len(selected))
	for _, agentID := range selected {
		chosen[agentID] = struct{}{}
	}
	for _, agentID := range configured {
		if _, ok := chosen[agentID]; !ok {
			return false
		}
	}
	return true
}

// refuseWithoutHostAgents requires a consumer's configured or retained producers
// to be selected alongside it in a subset.
func refuseWithoutHostAgents(selected, present []string, id, reason string, producers []string) error {
	if !slices.Contains(selected, id) {
		return nil
	}
	var missing []string
	for _, producer := range producers {
		if slices.Contains(present, producer) && !slices.Contains(selected, producer) {
			missing = append(missing, producer)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("--agent %s also needs %s because %s\nrun without --agent or add --agent %s", id, strings.Join(missing, " and "), reason, strings.Join(missing, " --agent "))
}

const reorderedHandlerAdvice = "For a reordered handler, restore ACR's field order before retrying with both agents (type before command in Claude Code, command before timeout in Cursor). If you want to drop the retained binding and it is the file's only session-start handler, delete it and retry the original subset."

// When both bindings are rendered together, Cursor uses its native advisory
// and Grok imports Claude's. In a subset,
// defer only where the retained command dispatches and recheck it during apply.
func freshnessStandDown(project adapter.Snapshot, carried realize.Ledger, selected []string, visible adapter.Selection, policy freshness.Policy, companion string) ([]string, func() error, error) {
	if slices.Contains(selected, companion) {
		if companion == "cursor" {
			return []string{"cursor"}, nil, nil
		}
		return visible.HookImporters("cursor"), nil, nil
	}
	command, err := retainedFreshnessCommand(project, carried, companion, policy)
	if err != nil {
		return nil, nil, err
	}
	// Cursor can disable Claude imports. Its native binding must always run
	// there, even when the retained binding came from an older realization.
	cursorNative := companion == "cursor"
	if command != "" && adapter.HookRunsUnder(command, "cursor") != cursorNative {
		return nil, nil, cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("the retained %s freshness hook needs a new Cursor guard; add --agent %s or run without --agent. %s", companion, companion, reorderedHandlerAdvice)
	}
	var hosts []string
	for _, host := range visible.HookImporters("claude-code") {
		if adapter.HookRunsUnder(command, host) {
			hosts = append(hosts, host)
		}
	}
	check := func() error {
		live, err := retainedFreshnessCommand(project, carried, companion, policy)
		if err != nil {
			return err
		}
		if live != command {
			return diagnostic.WithAdvice(fmt.Errorf("retained %s freshness binding changed during realization", companion), "retry against current checkout state")
		}
		return nil
	}
	return hosts, check, nil
}

func retainedFreshnessCommand(project adapter.Snapshot, carried realize.Ledger, agent string, policy freshness.Policy) (string, error) {
	var command, executable string
	translator := agent != "cursor"
	for _, target := range carried.Targets {
		for _, entry := range target.Entries {
			if entry.Adapter != agent {
				continue
			}
			isTranslator := agent == "cursor" && target.Path == ".cursor/hooks/"+adapter.HookTranslatorBasename
			if !isTranslator && !adapter.IsBuiltinFreshnessHook(entry.Source, entry.ArtifactID, entry.SourcePath) {
				continue
			}
			file, err := project.ReadFile(target.Path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return "", adapter.BlockedFile(target.Path, err)
			}
			if (isTranslator || entry.ArtifactKind == realize.ArtifactFile) && file.Hash != entry.ManagedHash {
				return "", diagnostic.WithAdvice(fmt.Errorf("retained freshness input %s has changed", target.Path), "restore the managed file and retry")
			}
			switch {
			case isTranslator:
				translator = true
			case entry.ArtifactKind == realize.ArtifactFile:
				if file.Mode.Perm()&0o100 != 0 {
					executable = target.Path
				}
			case entry.ArtifactKind == realize.ArtifactStructuredEntry:
				command, err = preserve.ManagedSessionStartCommand(target.Path, file.Content, entry.ManagedHash)
				if err != nil {
					return "", adapter.BlockedFile(target.Path, err)
				}
			}
		}
	}
	if command == "" || executable == "" || !translator {
		return "", nil
	}
	if pkg, enabled := freshness.HookPackage(policy); enabled {
		hook := pkg.Manifest.Artifacts.Hooks[0]
		owner := adapter.OwnerRef{Source: pkg.Source, ArtifactID: hook.ID, SourcePath: hook.Path, Kind: adapter.ArtifactHook, Event: hook.Event}
		render := cursor.New().HookCommand
		if agent == "claude-code" {
			render = claudecode.New().HookCommand
		}
		if adapter.StripHookStandDown(command) == render(owner, executable, hook.Args) {
			return command, nil
		}
	}
	return "", cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("the retained %s freshness binding needs to be reconciled with policy %s; add --agent %s or run without --agent. %s", agent, policy, agent, reorderedHandlerAdvice)
}

func retainedHookAdapters(carried realize.Ledger) adapter.Selection {
	var kept []string
	for _, target := range carried.Targets {
		for _, entry := range target.Entries {
			if entry.ArtifactKind == realize.ArtifactStructuredEntry && !slices.Contains(kept, entry.Adapter) {
				kept = append(kept, entry.Adapter)
			}
		}
	}
	return adapter.Selection{Agents: kept}
}

// Include a retained tree only if one of its recorded skills still exists
// locally. A pulled lock can precede realization on this machine.
func realizedSkillTrees(root *os.Root, intents []realize.Intent, carried realize.Ledger) (map[string][]string, error) {
	trees := map[string][]string{}
	add := func(filename string) {
		parts := strings.SplitN(filename, "/", 3)
		if len(parts) != 3 || parts[1] != "skills" {
			return
		}
		name, tree := path.Dir(parts[2]), strings.Join(parts[:2], "/")
		if !slices.Contains(trees[name], tree) {
			trees[name] = append(trees[name], tree)
		}
	}
	for _, i := range intents {
		if i.Action == realize.ActionEnsure && path.Base(i.Path) == "SKILL.md" {
			add(i.Path)
		}
	}
	for _, target := range carried.Targets {
		if path.Base(target.Path) != "SKILL.md" {
			continue
		}
		info, err := root.Lstat(target.Path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			add(target.Path)
		}
	}
	return trees, nil
}

// Realization leaves a retired tracked skill file in place. Refuse one that
// Grok or Cursor would still load beside the skill's current copy. A tracked
// realization instead adds each such skill's files to retired, for the planner
// to delete unless they were edited.
func refuseStaleSkills(ctx context.Context, root *os.Root, selected []string, scoped realize.Ledger, sharedSkills, trackRealized bool, layout adapter.SkillLayout, skills map[string][]string, retired map[string]bool) error {
	var retiring []string
	for _, target := range scoped.Targets {
		parts := strings.SplitN(target.Path, "/", 3)
		if len(parts) != 3 || path.Base(target.Path) != "SKILL.md" || target.Ownership != realize.OwnershipGenerated ||
			!sharedSkills && parts[0]+"/"+parts[1] == realize.SharedSurfaceRoot {
			continue
		}
		tree, written := parts[0]+"/"+parts[1], skills[path.Dir(parts[2])]
		if written == nil || slices.Contains(written, tree) ||
			!slices.Contains(layout.UnownedRoots("grok", nil), tree) && !slices.Contains(layout.UnownedRoots("cursor", written), tree) {
			continue
		}
		if trackRealized {
			retireCopies(scoped, retired, path.Dir(target.Path)+"/")
			continue
		}
		if _, err := root.Lstat(target.Path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		retiring = append(retiring, target.Path)
	}
	if len(retiring) == 0 {
		return nil
	}
	tracked, err := realize.RootTrackedPaths(ctx, root, retiring)
	if err != nil {
		return err
	}
	retiring = slices.DeleteFunc(retiring, func(filename string) bool { return !tracked[filename] })
	if len(retiring) == 0 {
		return nil
	}
	// Every file of the skill must leave the index before realize can delete the copy.
	project := cli.RecoveryProject(ctx, root.Name())
	command := "git -C " + diagnostic.ShellQuote(project) + " --literal-pathspecs rm -r -q --cached --"
	for i, descriptor := range retiring {
		retiring[i] = path.Dir(descriptor)
	}
	slices.Sort(retiring)
	for _, folder := range retiring {
		command += " " + diagnostic.ShellQuote(folder)
	}
	return cli.Error{ExitCode: cli.ExitOperational, Code: "realization_failed", Actionable: true}.WithMessage("Git tracks old skill copies that an agent would load twice: %s. Nothing was changed. To stop tracking them and let ACR remove them, run:\n%s && %s", strings.Join(retiring, ", "), command, cli.RecoveryCommand(ctx, cli.CommandRealize, selected))
}

// removedCopiesLine counts the removed files in each skill folder.
func removedCopiesLine(paths []string) string {
	counts := map[string]int{}
	for _, name := range paths {
		parts := strings.SplitN(name, "/", 3)
		counts[path.Join(parts[:2]...)]++
	}
	var folders []string
	for _, folder := range slices.Sorted(maps.Keys(counts)) {
		noun := "files"
		if counts[folder] == 1 {
			noun = "file"
		}
		folders = append(folders, fmt.Sprintf("%s (%d %s)", folder, counts[folder], noun))
	}
	return "Removed generated files this project no longer needs from " + strings.Join(folders, ", ") + ". Commit the deletions."
}

// retireCopies adds the generated files recorded under prefix to retired.
func retireCopies(scoped realize.Ledger, retired map[string]bool, prefix string) {
	for _, target := range scoped.Targets {
		if target.Ownership == realize.OwnershipGenerated && strings.HasPrefix(target.Path, prefix) {
			retired[target.Path] = true
		}
	}
}

// A symlink to the same directory entry follows its replacement on update.
// A hard link at a different path can retain the old revision.
func sameSkillPath(root *os.Root, left, right string) (bool, error) {
	resolve := func(file string) (string, error) {
		return filepath.EvalSymlinks(filepath.Join(root.Name(), filepath.FromSlash(file)))
	}
	a, err := resolve(left)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	b, err := resolve(right)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return a == b, err
}

// refuseCopiesOfRetained detects a subset that adds copies beside a retained
// consumer's native rules.
func refuseCopiesOfRetained(selected []string, carried realize.Ledger, id, name string, ruleProducers []string) error {
	rules := slices.ContainsFunc(carried.Targets, func(target realize.Target) bool {
		return slices.ContainsFunc(target.Entries, func(entry realize.Entry) bool {
			return entry.Adapter == id && entry.ArtifactKind == realize.ArtifactManagedBlock
		})
	})
	if !rules {
		return nil
	}
	var copies []string
	for _, producer := range selected {
		if slices.Contains(ruleProducers, producer) {
			copies = append(copies, producer)
		}
	}
	if len(copies) == 0 {
		return nil
	}
	return cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("this --agent selection keeps the %s rules already realized, and %s would add a second copy that %s also loads\nadd --agent %s or run without --agent", name, strings.Join(copies, " and "), name, id)
}

// refuseRetiredSkillTrees refuses a subset that keeps an omitted agent's own
// skill tree after the skill layout moved that agent to a tree this run
// writes, so the agent would load each skill from both.
func refuseRetiredSkillTrees(selected []string, ownsSharedSkills bool, carried realize.Ledger, layout adapter.SkillLayout) error {
	for _, target := range carried.Targets {
		for _, entry := range target.Entries {
			own := adapter.OwnSkillTree(entry.Adapter)
			if own == "" || layout.Writes(entry.Adapter) || slices.Contains(selected, entry.Adapter) || !strings.HasPrefix(target.Path, own+"/") {
				continue
			}
			tree := layout.Tree(entry.Adapter)
			writer := slices.ContainsFunc(selected, func(agent string) bool { return adapter.OwnSkillTree(agent) == tree })
			if writer || tree == realize.SharedSurfaceRoot && ownsSharedSkills {
				return cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("this --agent selection keeps the %s skills already realized in %s and would add the %s copy it also loads\nadd --agent %s or run without --agent", entry.Adapter, own, tree, entry.Adapter)
			}
		}
	}
	return nil
}

func hasGrokPackageEvent(packages []adapter.Package) bool {
	for _, pkg := range packages {
		for _, hook := range pkg.Manifest.Artifacts.Hooks {
			if grok.SupportsHookEvent(hook.Event) && !adapter.IsBuiltinFreshnessHook(pkg.Source, hook.ID, hook.Path) {
				return true
			}
		}
	}
	return false
}

func loadProjectInstructions(ctx context.Context, root *os.Root, agents []string) ([]byte, error) {
	source, err := adapter.ProjectInstructionSource(ctx, root)
	if err != nil || len(source) == 0 {
		return nil, err
	}
	paths := []string{"AGENTS.md"}
	if slices.Contains(agents, "claude-code") {
		paths = append(paths, "CLAUDE.md")
	}
	indexed, err := realize.RootTrackedPaths(ctx, root, paths)
	if err != nil {
		return nil, err
	}
	paths = slices.DeleteFunc(paths, func(p string) bool { return !indexed[p] })
	if len(paths) > 0 {
		return nil, diagnostic.WithAdvice(fmt.Errorf("source-mode hosts are tracked"), fmt.Sprintf("preserve project prose in AGENTS.source.md, run %s, then remove the reviewed working copies and retry", cli.GitCommand(root.Name(), append([]string{"rm", "--cached", "--"}, paths...)...)))
	}
	return source, nil
}

// Refuse relocated rule blocks when the chosen host's former producer is
// outside the subset, so its still-visible block would survive.
func refuseRetainedCopilotRules(project adapter.Snapshot, intents []realize.Intent, carried realize.Ledger) error {
	hosts := sync.OnceValues(func() ([]string, error) {
		return adapter.CopilotInstructionHosts(project)
	})
	for _, target := range carried.Targets {
		for _, kept := range target.Entries {
			if kept.ArtifactKind != realize.ArtifactManagedBlock {
				continue
			}
			for _, intent := range intents {
				if intent.Action != realize.ActionEnsure {
					continue
				}
				for _, entry := range intent.Entries {
					if entry.ArtifactKind != realize.ArtifactManagedBlock || entry.Source != kept.Source || entry.ArtifactID != kept.ArtifactID {
						continue
					}
					aliased, err := hosts()
					if err != nil {
						return err
					}
					visible := func(path string) bool {
						return adapter.CopilotInstructionHost(path) || slices.Contains(aliased, path)
					}
					if visible(target.Path) && visible(intent.Path) {
						return cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("this --agent selection keeps package rules in %s and would add a second copy that Copilot also loads in %s\nadd --agent %s or run without --agent", target.Path, intent.Path, kept.Adapter)
					}
				}
			}
		}
	}
	return nil
}

// refuseCopilotOverlap protects against mismatched hook ownership and a stale shared skill tree.
func refuseCopilotOverlap(visible adapter.Selection, selected, configured []string, ownsShared bool, packages []adapter.Package, retained ...realize.Ledger) error {
	if !slices.Contains(visible.Agents, "copilot") {
		return nil
	}
	hasHooks := slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Hooks) != 0 })
	hasSkills := slices.ContainsFunc(packages, func(pkg adapter.Package) bool { return len(pkg.Manifest.Artifacts.Skills) != 0 })
	claudeWritesHooks := slices.Contains(selected, "claude-code") && hasHooks
	var retainedSharedSkills bool
	for _, ledger := range retained {
		for _, target := range ledger.Targets {
			retainedSharedSkills = retainedSharedSkills || target.Owner == realize.OwnerCoordinator
			if target.Path == copilot.HooksConfig && claudeWritesHooks {
				for _, entry := range target.Entries {
					if entry.Adapter == "copilot" && entry.ArtifactKind == realize.ArtifactStructuredEntry {
						return &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Message: "this --agent selection keeps Copilot package hooks and would add Claude Code hooks that Copilot also loads. Add --agent copilot or run without --agent"}
					}
				}
			}
		}
	}
	// The coordinator refreshes shared skills only when all configured agents
	// are selected, including when the last shared skill needs to be removed.
	if !ownsShared && (retainedSharedSkills || hasSkills && visible.SharedSkills) {
		return refuseWithoutHostAgents(selected, configured, "copilot", "Copilot reads the files that agent realizes", configured)
	}
	return nil
}

var ErrNoAgentsSelected = errors.New("no agent adapters selected")

func noAgentsSelected(project string, owners []string) error {
	if len(owners) == 0 {
		owners = []string{"NAME"}
	}
	return diagnostic.WithAdvice(ErrNoAgentsSelected, "set agents in "+dependency.ProjectFilename+" or run "+cli.RealizeCommand(project, owners))
}

// refuseBorrowedOutputs refuses a subset whose agent loads package skills or
// rules another agent writes while leaving that agent out: nothing would
// refresh them for the locked packages, or write them on a fresh checkout.
func refuseBorrowedOutputs(selected, configured, visible []string, writesShared bool, packages []adapter.Package, carried realize.Ledger, layout adapter.SkillLayout) error {
	writers := map[string]bool{realize.SharedSurfaceRoot: writesShared}
	for _, id := range selected {
		if layout.Writes(id) {
			writers[layout.Tree(id)] = true
		}
	}
	var writing []string
	for tree, enabled := range writers {
		if enabled {
			writing = append(writing, tree)
		}
	}
	// The CLI resolves each skill ID independently. A shared copy of one
	// skill cannot shadow a retained Codex copy of a different skill.
	wanted := map[string]bool{}
	retained := map[string]map[string]bool{}
	for _, pkg := range packages {
		for _, skill := range pkg.Manifest.Artifacts.Skills {
			name, err := adapter.NativeArtifactName(pkg.Source, skill.ID)
			if err != nil {
				return err
			}
			wanted[name] = true
		}
	}
	for _, target := range carried.Targets {
		if path.Base(target.Path) == "SKILL.md" {
			dir := path.Dir(target.Path)
			name := path.Base(dir)
			if retained[name] == nil {
				retained[name] = map[string]bool{}
			}
			retained[name][path.Dir(dir)] = true
			if _, ok := wanted[name]; !ok {
				wanted[name] = false
			}
		}
	}
	visible = slices.Compact(slices.Sorted(slices.Values(visible)))
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		present := slices.Concat(writing, slices.Sorted(maps.Keys(retained[name])))
		if err := refuseBorrowedSkill(selected, configured, visible, wanted[name], present, writers, retained[name], layout); err != nil {
			return err
		}
	}
	if !slices.Contains(selected, "cursor") {
		return nil
	}
	for _, target := range carried.Targets {
		if target.Path != adapter.AntigravityRuleFile {
			continue
		}
		for _, entry := range target.Entries {
			if entry.ArtifactKind == realize.ArtifactManagedBlock && adapter.IsPackageRulesID(entry.ArtifactID) && !slices.Contains(selected, entry.Adapter) {
				return cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("--agent cursor also needs %s because cursor loads package rules from %s, which %s writes\nrun without --agent or add --agent %s", entry.Adapter, target.Path, entry.Adapter, entry.Adapter)
			}
		}
	}
	return nil
}

func refuseBorrowedSkill(selected, configured, visible []string, skills bool, present []string, writers, retained map[string]bool, layout adapter.SkillLayout) error {
	for _, id := range visible {
		chosen := slices.Contains(selected, id)
		trees := layout.SubsetTrees(id, present)
		if !chosen && !slices.ContainsFunc(trees, func(tree string) bool { return writers[tree] }) {
			continue
		}
		preferred := layout.Tree(id)
		if chosen && skills && !slices.Contains(trees, preferred) {
			trees = append(slices.Clone(trees), preferred)
		}
		for _, tree := range trees {
			if !retained[tree] && (!skills || !chosen || tree != preferred) {
				continue
			}
			if tree == realize.SharedSurfaceRoot {
				if writers[realize.SharedSurfaceRoot] {
					continue
				}
				missing := slices.DeleteFunc(slices.Clone(configured), func(agent string) bool { return slices.Contains(selected, agent) })
				if len(missing) == 0 {
					continue
				}
				if !chosen {
					return cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("%s loads package skills from %s and would also see refreshed skills. Run without --agent or add --agent %s", id, tree, strings.Join(missing, " --agent "))
				}
				return cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("--agent %s also needs %s because %s loads package skills from %s, which only a run selecting every configured agent writes\nrun without --agent or add --agent %s", id, strings.Join(missing, " and "), id, tree, strings.Join(missing, " --agent "))
			}
			for _, owner := range adapter.SkillTreeOwners(tree) {
				if !slices.Contains(selected, owner) {
					if !chosen {
						return cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("%s would load refreshed skills and retained skills from %s; add --agent %s or run without --agent", id, tree, owner)
					}
					client := id
					if id == "cursor" && !slices.Contains(layout.Loaded(id), tree) {
						client = "Cursor CLI"
					}
					return cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("--agent %s also needs %s because %s loads package skills from %s, which %s writes\nrun without --agent or add --agent %s", id, owner, client, tree, owner, owner)
				}
			}
		}
	}
	return nil
}

// selectAdapters builds the adapters for agentIDs. Each loads package skills
// from the tree layout gives it, which may be another agent's.
func selectAdapters(agentIDs []string, layout adapter.SkillLayout) ([]adapter.Adapter, []string, error) {
	ids := append([]string(nil), agentIDs...)
	sort.Strings(ids)
	var adapters []adapter.Adapter
	for index, id := range ids {
		if index != 0 && ids[index-1] == id {
			return nil, nil, fmt.Errorf("agent adapter %q is selected more than once", id)
		}
		switch id {
		case "antigravity":
			scripts := (adapter.Selection{Agents: ids}).AntigravityScripts()
			adapters = append(adapters, antigravity.Adapter{Skills: layout.Tree(id), Scripts: scripts})
		case "claude-code":
			adapters = append(adapters, claudecode.New())
		case "codex":
			adapters = append(adapters, codex.Adapter{Skills: layout.Tree(id)})
		case "cursor":
			adapters = append(adapters, cursor.Adapter{Skills: layout.Tree(id)})
		case "grok":
			adapters = append(adapters, grok.Adapter{Skills: layout.Tree(id)})
		case "copilot":
			adapters = append(adapters, copilot.Adapter{Skills: layout.Tree(id)})
		default:
			return nil, nil, diagnostic.WithAdvice(fmt.Errorf("unsupported agent adapter %q", id), "use claude-code, codex, cursor, antigravity, grok, or copilot")
		}
	}
	return adapters, ids, nil
}

func priorConfigOptions(previous realize.Ledger) map[string]adapter.TargetOptions {
	options := make(map[string]adapter.TargetOptions)
	for _, target := range previous.Targets {
		if format := recordedConfigFormat(target); format != "" {
			options[target.Path] = adapter.TargetOptions{ConfigFormat: format}
		}
	}
	return options
}

func recordedConfigFormat(target realize.Target) adapter.ConfigFormat {
	for _, entry := range target.Entries {
		if entry.ArtifactKind != realize.ArtifactStructuredEntry {
			continue
		}
		switch target.Path {
		case ".codex/config.toml":
			return adapter.ConfigTOML
		case ".claude/settings.json", ".cursor/hooks.json", ".agent/hooks.json", grok.HooksConfig, copilot.HooksConfig:
			return adapter.ConfigJSON
		}
	}
	return ""
}

func changeCount(plan realize.Plan) int {
	count := 0
	if plan.LedgerChanged {
		count++
	}
	for _, operation := range plan.Operations {
		if operation.Kind != realize.OperationPreserve {
			count++
		}
	}
	return count
}

func realizationMessage(mode realize.Mode, result Result) string {
	selection := strings.Join(result.Agents, ", ")
	if selection == "" {
		selection = "shared skills"
	}
	changes := changeCount(result.Plan)
	switch mode {
	case realize.ModeDryRun:
		return fmt.Sprintf("Realization would apply %d change(s) for %s.", changes, selection)
	case realize.ModeCheck:
		return fmt.Sprintf("Realization is current for %s.", selection)
	default:
		files := 0
		for _, operation := range result.Plan.Operations {
			if agentFileChange(operation) {
				files++
			}
		}
		switch {
		case changes == 0:
			return fmt.Sprintf("Realization is already current for %s.", selection)
		case files == 0:
			return fmt.Sprintf("Agent files are already current for %s.", selection)
		case files == 1:
			return fmt.Sprintf("Updated 1 file for %s.", selection)
		}
		return fmt.Sprintf("Updated %d files for %s.", files, selection)
	}
}
