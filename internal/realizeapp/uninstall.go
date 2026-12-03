package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// UninstallResult reports one removed dependency and the realization pass that
// removed its owned artifacts.
type UninstallResult struct {
	Source            string                         `json:"source"`
	Changed           bool                           `json:"changed"`
	Removed           *dependency.LockedDependency   `json:"removed,omitempty"`
	Agents            []string                       `json:"agents"`
	Plan              realize.Plan                   `json:"plan"`
	VendorTreeRemoval *realize.VendorTreeRemovalPlan `json:"vendorTreeRemoval,omitempty"`
	Notices           []adapter.Notice               `json:"notices,omitempty"`
}

// RemainingPackagesError reports that re-rendering the packages surviving an
// uninstall needs sources this run could not reach. Only the last dependency
// can be uninstalled fully offline.
type RemainingPackagesError struct {
	Source    string
	Remaining int
	Err       error
}

// Error names the sources the operator has to reach and the command to retry.
func (err *RemainingPackagesError) Error() string {
	return fmt.Sprintf("cannot re-render the %d package(s) that remain after uninstalling %s: %v; re-run 'acr uninstall %s' with access to those sources",
		err.Remaining, err.Source, err.Err, err.Source)
}

// Unwrap exposes the materialization failure.
func (err *RemainingPackagesError) Unwrap() error {
	return err.Err
}

// Uninstall drops one declaration and its lock row, then realizes the pruned
// state. Removal is the planner's ordinary work: a generated-only target the
// pruned intent set no longer wants is deleted, and a shared target keeps its
// other owners and loses only this package's entries. No code here deletes a
// file.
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
	scheme, err := dependency.SourceScheme(source)
	if err != nil {
		return UninstallResult{}, err
	}
	root, err := realize.OpenProjectRoot(projectDirectory)
	if err != nil {
		return UninstallResult{}, err
	}
	defer root.Close()
	state, before, err := dependency.LoadRootStateFiles(root)
	if err != nil {
		return UninstallResult{}, err
	}
	pruned, removed, err := dependency.PruneDependency(state, source)
	if err != nil {
		return UninstallResult{}, err
	}
	localSource := false
	for _, declaration := range state.Project.Dependencies {
		if declaration.Source == source && declaration.Requested == dependency.RequestedLocal {
			localSource = true
		}
	}
	if !dryRun {
		// Guard before removal stages its own pending grant and before a
		// no-agent prune can precede vendor transaction recovery.
		if err := dependency.AuthorizePendingLocalRecovery(projectDirectory); err != nil {
			return UninstallResult{}, err
		}
	}
	if localSource && !dryRun {
		var result UninstallResult
		err := dependency.ChangeLocalRemoval(projectDirectory, source, func() error {
			var runErr error
			result, runErr = service.uninstallState(ctx, root, before, source, dryRun, scheme, state, pruned, removed)
			return runErr
		})
		return result, err
	}
	return service.uninstallState(ctx, root, before, source, dryRun, scheme, state, pruned, removed)
}

func (service *Service) uninstallState(ctx context.Context, root *os.Root, before []realize.StateFile, source string, dryRun bool, scheme dependency.Scheme, state, pruned dependency.State, removed *dependency.LockedDependency) (UninstallResult, error) {
	var vendorRemoval *realize.VendorTreeRemovalPlan
	if scheme == dependency.SchemeVendor {
		identity, err := dependency.ParseVendorSource(source)
		if err != nil {
			return UninstallResult{}, err
		}
		vendorPath := fmt.Sprintf(".agents/vendor/%s/%s", identity.Workspace, identity.Package)
		plan, err := realize.PlanVendorTreeRemoval(root.Name(), vendorPath)
		if err != nil {
			return UninstallResult{}, err
		}
		vendorRemoval = &plan
	}
	agents, err := coveredAgents(state)
	if err != nil {
		return UninstallResult{}, err
	}
	result := UninstallResult{Source: source, Changed: !reflect.DeepEqual(state, pruned), Removed: removed, Agents: agents, VendorTreeRemoval: vendorRemoval}
	if len(agents) == 0 {
		// Nothing selects an adapter and nothing was ever realized, so the prune
		// is the whole operation and it reaches no network at all.
		if dryRun {
			return result, nil
		}
		published, err := service.settle(root, before, pruned)
		if err != nil {
			return UninstallResult{}, err
		}
		return result, service.applyVendorRemoval(ctx, root, state, agents, vendorRemoval, dryRun, Result{publishedState: published})
	}

	mode := realize.ModeApply
	if dryRun {
		mode = realize.ModeDryRun
	}
	realized, err := service.runRootStateFrom(ctx, root, state, before, pruned, agents, mode, true, nil, nil, &uninstallRecovery{source: source, vendor: vendorRemoval})
	if err != nil {
		var materialization *MaterializationError
		if errors.As(err, &materialization) {
			return UninstallResult{}, &RemainingPackagesError{Source: source, Remaining: len(pruned.Lock.Dependencies), Err: materialization.Err}
		}
		return UninstallResult{}, err
	}
	result.Plan, result.Notices = realized.Plan, realized.Notices
	result.Changed = result.Changed || realized.Plan.HasChanges()
	if realized.vendorJournaled {
		return result, nil
	}
	// The engine's finalizer already settled the pruned state.
	return result, service.applyVendorRemoval(ctx, root, state, agents, vendorRemoval, dryRun, realized)
}

// uninstallRecovery permits removal without rendering when a locked survivor
// cannot run on the current OS. It does not waive materialization failures.
type uninstallRecovery struct {
	source string
	vendor *realize.VendorTreeRemovalPlan
}

func removedEntry(entry realize.Entry, source string) bool {
	return entry.Source == source &&
		!(entry.Source == freshness.Source && entry.ArtifactID == freshness.ArtifactID && entry.SourcePath == freshness.SourcePath)
}

func scopeUninstallRecovery(scoped, carried, applied, appliedCarried realize.Ledger, source string) (realize.Ledger, realize.Ledger, realize.Ledger) {
	affected := realize.Ledger{SchemaVersion: scoped.SchemaVersion}
	keep := make(map[string]bool, len(scoped.Targets))
	for _, target := range scoped.Targets {
		if slices.ContainsFunc(target.Entries, func(entry realize.Entry) bool { return removedEntry(entry, source) }) {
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

func planUninstallRecovery(ctx context.Context, snapshot adapter.Snapshot, affected realize.Ledger, source string) ([]realize.Intent, []adapter.Notice, error) {
	compiler := preserve.NewCompiler()
	var roots []string
	for _, target := range affected.Targets {
		if slices.ContainsFunc(target.Entries, func(entry realize.Entry) bool { return entry.ArtifactKind == realize.ArtifactManagedBlock }) {
			roots = append(roots, target.Path)
		}
	}
	if len(roots) != 0 {
		graph, err := compiler.DiscoverIncludeGraph(snapshot, roots)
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
			if !removedEntry(entry, source) {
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

func (service *Service) applyVendorRemoval(ctx context.Context, root *os.Root, state dependency.State, agents []string, plan *realize.VendorTreeRemovalPlan, dryRun bool, forward Result) error {
	if plan == nil || dryRun {
		return nil
	}
	removeErr := service.removeVendorTree(root.Name(), *plan)
	if removeErr == nil {
		return nil
	}
	var restoreErr error
	if len(agents) == 0 {
		_, restoreErr = service.settle(root, forward.publishedState, state)
	} else {
		_, restoreErr = service.restoreRootStateFrom(ctx, root, forward, state, agents)
	}
	if restoreErr != nil {
		restoreErr = fmt.Errorf("restore dependency state and realized outputs after vendor removal failed: %w", restoreErr)
	}
	return errors.Join(removeErr, restoreErr)
}

// settle persists dependency state when there are no agents to realize.
func (service *Service) settle(root *os.Root, before []realize.StateFile, state dependency.State) ([]realize.StateFile, error) {
	if policy, persist := freshness.Resolve(state.Project.Freshness, "", false); persist {
		state.Project.Freshness = string(policy)
	}
	return service.writeState(root, before, state)
}

// coveredAgents is the sorted union of the agents agents.yaml selects and every
// agent recorded in the ownership ledger. A coordinator-owned target belongs to
// no agent adapter, so its entries are skipped: feeding "coordinator" to
// selectAdapters would fail every uninstall on a shared-surface project.
func coveredAgents(state dependency.State) ([]string, error) {
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return nil, err
	}
	covered := make(map[string]struct{}, len(state.Project.Agents))
	for _, agentID := range state.Project.Agents {
		covered[agentID] = struct{}{}
	}
	for _, target := range ledger.Targets {
		if target.Owner == realize.OwnerCoordinator {
			continue
		}
		for _, entry := range target.Entries {
			covered[entry.Adapter] = struct{}{}
		}
	}
	agents := make([]string, 0, len(covered))
	for agentID := range covered {
		agents = append(agents, agentID)
	}
	sort.Strings(agents)
	return agents, nil
}
