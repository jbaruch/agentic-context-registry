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
	Run(context.Context, string, []string, realize.Mode) (realizeapp.Result, error)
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
		realized, err = executor.realizer.Run(ctx, root, nil, realize.ModeApply)
		if err != nil {
			return Result{}, fmt.Errorf("realize reconciled dependencies: %w", err)
		}
	}
	result := Result{contents: realized.PackageContents, Agents: append([]string(nil), realized.Agents...), Outdated: []dependency.OutdatedDependency{}}
	for i, notice := range reconciled.Notices {
		result.Notices = append(result.Notices, Notice{Code: cli.CodeDependencyHoldResumable, Message: notice, TextMessage: reconciled.NoticeText(i)})
	}
	for _, notice := range realized.Notices {
		// Successful apply already repaired auxiliary evidence. It is not
		// freshness drift and needs no session-start report.
		if notice.Code == "applied_evidence_unavailable" {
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
	for _, operation := range plan.Operations {
		if operation.Kind == realize.OperationPreserve {
			continue
		}
		top, rest, _ := strings.Cut(operation.Path, "/")
		for _, agent := range result.Agents {
			if operation.Path == adapter.AntigravityRuleFile && adapter.ReadsSharedRootRules(agent) {
				set[agent] = struct{}{}
			}
			if tree := top + "/skills"; strings.HasPrefix(rest, "skills/") && slices.Contains(result.SkillLayout.SubsetTrees(agent, []string{tree}), tree) {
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
