// Package freshnessapp executes throttled session-start freshness policies.
package freshnessapp

import (
	"context"
	"fmt"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

// outdatedChecker is deliberately read-only: outdated mode cannot reach a
// dependency mutator through this interface.
type outdatedChecker interface {
	Outdated(context.Context, string) ([]dependency.OutdatedDependency, error)
}

type outdatedExecutor struct {
	checker outdatedChecker
}

func (executor outdatedExecutor) execute(ctx context.Context, root string) (Result, error) {
	outdated, err := executor.checker.Outdated(ctx, root)
	if err != nil {
		return Result{}, err
	}
	// A held steady state is not a session-start finding: the barrier is
	// working as declared, so only actionable rows reach the hook.
	result := Result{Outdated: []dependency.OutdatedDependency{}}
	for _, item := range outdated {
		if item.Actionable() {
			result.Outdated = append(result.Outdated, item)
		}
	}
	for _, item := range result.Outdated {
		if item.Notice != "" {
			result.Notices = append(result.Notices, Notice{Code: cli.CodeDependencyHoldResumable, Message: item.Notice})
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
		command := adapter.ShellJoin("acr install", []string{"--project", root})
		if scheme, _ := dependency.SourceScheme(item.Source); scheme == dependency.SchemeTessl {
			command = adapter.ShellJoin("acr update", []string{item.Source, "--project", root})
		}
		result.Notices = append(result.Notices, Notice{
			Code: CodeOutdated,
			Message: fmt.Sprintf("%s is outdated: %s -> %s; run `%s` to apply latest dependencies.",
				item.Source, current, latest, command),
		})
	}
	return result, nil
}
