// Package freshnessapp executes throttled session-start freshness policies.
package freshnessapp

import (
	"context"
	"fmt"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// outdatedChecker is deliberately read-only: outdated mode cannot reach a
// dependency mutator through this interface.
type outdatedChecker interface {
	OutdatedReport(context.Context, string) (dependency.OutdatedReport, error)
}

type outdatedExecutor struct {
	checker outdatedChecker
}

func (executor outdatedExecutor) execute(ctx context.Context, root string) (Result, error) {
	report, err := executor.checker.OutdatedReport(ctx, root)
	if err != nil {
		return Result{}, err
	}
	if report.Recovery != "" {
		return Result{Notices: []Notice{{Code: cli.CodeDependencyNeedsAttention, Message: report.Recovery, JSONOnly: true}}}, nil
	}
	// A held steady state is not a session-start finding: the barrier is
	// working as declared, so only actionable rows reach the hook.
	result := Result{Outdated: []dependency.OutdatedDependency{}}
	for _, item := range report.Dependencies {
		command := item.ActionCommand(root)
		if command == "" {
			continue
		}
		result.Outdated = append(result.Outdated, item)
		if item.Notice != "" {
			result.Notices = append(result.Notices, Notice{Code: cli.CodeDependencyHoldResumable, Message: item.Notice, TextMessage: item.NoticeText()})
			continue
		}
		current, latest := item.CurrentTag, item.LatestTag
		if item.LatestCommit != "" && latest == "" {
			current, latest = item.CurrentCommit, item.LatestCommit
		} else if item.LatestCommit != "" {
			current = fmt.Sprintf("%s (%s)", current, item.CurrentCommit)
			latest = fmt.Sprintf("%s (%s)", latest, item.LatestCommit)
		}
		if current == "" {
			current = "not locked"
		}
		result.Notices = append(result.Notices, noticef(CodeOutdated, "%s is outdated: %s -> %s\nrun `%s` to update this plugin.", item.Source, current, latest, command))
	}
	return result, nil
}
