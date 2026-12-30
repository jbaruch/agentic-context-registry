package freshnessapp

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
)

const (
	CodeRestartRequired = "restart_required"
	// CodeUpdated reports locks that moved without changing native files.
	CodeUpdated = "freshness_updated"
)

type dependencyReconciler interface {
	ReconcileForFreshness(context.Context, string, func(*os.Root, dependency.State, []realize.StateFile) error) (dependency.ChangeResult, error)
}

type realizationService interface {
	ApplyReconciled(context.Context, *os.Root, dependency.State, []realize.StateFile) (realizeapp.Result, error)
	RefreshResolved(context.Context, string, dependency.ChangeResult) (realizeapp.Result, error)
}

type installExecutor struct {
	reconciler dependencyReconciler
	realizer   realizationService
}

func (executor installExecutor) execute(ctx context.Context, root string) (Result, error) {
	state, err := dependency.LoadState(root)
	if err != nil {
		return Result{}, err
	}
	previous, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return Result{}, err
	}
	var realized realizeapp.Result
	applied := false
	reconciled, err := executor.reconciler.ReconcileForFreshness(ctx, root, func(project *os.Root, state dependency.State, before []realize.StateFile) error {
		applied = true
		var err error
		realized, err = executor.realizer.ApplyReconciled(ctx, project, state, before)
		return err
	})
	if err != nil {
		return Result{}, fmt.Errorf("reconcile latest dependencies: %w", err)
	}
	if !applied {
		realized, err = executor.realizer.RefreshResolved(ctx, root, reconciled)
		if err != nil {
			return Result{}, fmt.Errorf("realize reconciled dependencies: %w", err)
		}
	}
	result := Result{contents: realized.PackageContents, Agents: append([]string(nil), realized.Agents...), Outdated: []dependency.OutdatedDependency{}}
	for i, notice := range reconciled.Notices {
		result.Notices = append(result.Notices, Notice{Code: cli.CodeDependencyHoldResumable, Message: notice, TextMessage: reconciled.NoticeText(i)})
	}
	for _, notice := range realized.Notices {
		// Successful materialization verified local sources and repaired auxiliary
		// evidence. Only changes and outstanding problems need a session notice.
		if notice.Code == adapter.CodeHookSkipped && !reconciled.Changed && !realized.Plan.HasChanges() {
			continue
		}
		if freshness.RoutineRealizationNotice(notice) {
			continue
		}
		result.Notices = append(result.Notices, Notice{Code: notice.Code, Message: notice.Message})
	}
	for _, version := range reconciled.Versions {
		if version.Changed {
			result.Versions = append(result.Versions, version)
		}
	}
	lines := strings.Repeat("\n%s", len(result.Versions))
	args := make([]any, len(result.Versions))
	for i, version := range result.Versions {
		args[i] = version
		if version.New != nil && version.New.Kind == dependency.ResolutionLocal && version.From == version.To {
			args[i] = fmt.Sprintf("Updated %s from %s and refreshed %s.", version.Source, version.New.Path, dependency.LockFilename)
		}
	}
	affected := affectedAgents(realized, previous)
	if len(affected) != 0 {
		result.RestartRequired = true
		result.RestartAgents = affected
		if len(args) == 0 {
			lines = "."
		}
		args = append([]any{strings.Join(affected, ", ")}, args...)
		result.Notices = append(result.Notices, noticef(CodeRestartRequired, "Restart affected agents to load freshness changes: %s"+lines, args...))
	} else if len(args) != 0 {
		result.Notices = append(result.Notices, noticef(CodeUpdated, strings.TrimPrefix(lines, "\n"), args...))
	}
	return result, nil
}

func affectedAgents(result realizeapp.Result, previous realize.Ledger) []string {
	plan := result.Plan
	set := make(map[string]struct{})
	// Cursor CLI uses the highest-priority tree for each skill ID.
	// Compare both layouts so a removed winning copy also triggers a restart.
	loaded := map[string]map[string]bool{}
	importsRoot := false
	for _, ledger := range []realize.Ledger{previous, plan.NextLedger} {
		roots := map[string][]string{}
		for _, target := range ledger.Targets {
			parts := strings.Split(target.Path, "/")
			if len(parts) == 4 && parts[1] == "skills" && parts[3] == "SKILL.md" {
				roots[parts[2]] = append(roots[parts[2]], strings.Join(parts[:2], "/"))
			}
			if target.Path == "CLAUDE.md" {
				for _, entry := range target.Entries {
					if entry.Adapter == "claude-code" && entry.Source == adapter.ProjectBlockSource && (entry.ArtifactID == "shared-rule-import" || entry.ArtifactID == "project-instructions-import") {
						importsRoot = true
					}
				}
			}
		}
		for name, trees := range roots {
			aliases := result.SkillAliases[name]
			for alias, writer := range aliases {
				if slices.Contains(trees, writer) {
					trees = append(trees, alias)
				}
			}
			for _, agent := range result.Agents {
				for _, tree := range result.SkillLayout.SubsetTrees(agent, trees) {
					if writer, linked := aliases[tree]; linked {
						tree = writer
					}
					if loaded[tree+"/"+name] == nil {
						loaded[tree+"/"+name] = map[string]bool{}
					}
					loaded[tree+"/"+name][agent] = true
				}
			}
		}
	}
	for _, operation := range plan.Operations {
		if operation.Kind == realize.OperationPreserve {
			continue
		}
		parts := strings.SplitN(operation.Path, "/", 4)
		if len(parts) == 4 && parts[1] == "skills" {
			for reader := range loaded[strings.Join(parts[:3], "/")] {
				set[reader] = struct{}{}
			}
		}
		for _, agent := range result.Agents {
			if operation.Path == adapter.AntigravityRuleFile && (adapter.ReadsSharedRootRules(agent) || agent == "claude-code" && importsRoot) {
				set[agent] = struct{}{}
			}
		}
		if agent := nativePathAgent(operation.Path); agent != "" {
			set[agent] = struct{}{}
			continue
		}
		addLedgerAgents(set, plan.NextLedger, operation.Path)
		addLedgerAgents(set, previous, operation.Path)
	}
	agents := make([]string, 0, len(set))
	for agent := range set {
		agents = append(agents, agent)
	}
	sort.Strings(agents)
	return agents
}

func nativePathAgent(path string) string {
	for prefix, agent := range map[string]string{
		".claude/": "claude-code",
		".codex/":  "codex",
		".cursor/": "cursor",
	} {
		if strings.HasPrefix(path, prefix) {
			return agent
		}
	}
	return ""
}

func addLedgerAgents(set map[string]struct{}, ledger realize.Ledger, path string) {
	for _, target := range ledger.Targets {
		if target.Path != path {
			continue
		}
		for _, entry := range target.Entries {
			if entry.Adapter != realize.OwnerCoordinator {
				set[entry.Adapter] = struct{}{}
			}
		}
	}
}
