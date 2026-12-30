package freshnessapp

import (
	"context"
	"errors"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
)

// Application adds the session-start freshness command to the shipped
// realization and dependency commands.
type Application struct {
	runner   *Runner
	fallback cli.Application
	setupErr error
}

// Option adjusts one construction detail of the shipped freshness application.
// Without options it is the application the binary ships.
type Option func(*settings)

type settings struct {
	clock freshness.Clock
}

// WithClock replaces the clock the throttle window is measured against. A nil
// clock is ignored so a caller cannot accidentally stop time, and the shipped
// binary passes no option at all, so production keeps reading time.Now.
func WithClock(clock freshness.Clock) Option {
	return func(configured *settings) {
		if clock != nil {
			configured.clock = clock
		}
	}
}

// NewApplication constructs freshness with realization and dependency fallbacks.
func NewApplication(github dependency.GitHub, options ...Option) *Application {
	configured := settings{clock: time.Now}
	for _, option := range options {
		// A nil option is ignored for the same reason WithClock ignores a nil
		// clock: a caller assembling options conditionally should not have to
		// filter them.
		if option != nil {
			option(&configured)
		}
	}
	store, err := freshness.DefaultStore()
	resolver := dependency.NewResolver(github)
	service := dependency.NewService(resolver)
	runner := NewRunner(store, configured.clock, service).WithInstall(service, realizeapp.NewService(resolver))
	return &Application{runner: runner, fallback: realizeapp.NewApplication(github), setupErr: err}
}

// Execute dispatches freshness and falls back to the remaining CLI commands.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	if invocation.Command != cli.CommandFreshness {
		return application.fallback.Execute(ctx, invocation)
	}
	storedPolicy := ""
	state, loadErr := dependency.LoadState(invocation.ProjectDirectory)
	if loadErr == nil {
		storedPolicy = state.Project.Freshness
	}
	// The runner reads project state again while executing the attempt. A failed
	// policy probe falls back to the flag/default so that Run can classify the
	// project-state failure and record it in the throttle state.
	policy, _ := freshness.Resolve(storedPolicy, string(invocation.Freshness), invocation.FreshnessExplicit)
	if policy == freshness.PolicyInstall {
		if err := realizeapp.CheckMissingLock(invocation.ProjectDirectory); err != nil {
			return cli.Result{}, err
		}
	}
	if application.setupErr != nil {
		result := Result{
			Policy:   policy,
			Outdated: []dependency.OutdatedDependency{},
			Notices:  []Notice{failureNotice(CodeStateUnwritable, invocation.ProjectDirectory, policy)},
		}
		return cli.Result{Value: result, Notices: freshnessNotices(result.Notices), ExitCode: cli.ExitOperational}, nil
	}
	result, err := application.runner.Run(ctx, invocation.ProjectDirectory, policy)
	if err == nil && loadErr != nil && policy == freshness.PolicyNone {
		result.Notices = append(result.Notices, projectStateLoadNotice(invocation.ProjectDirectory))
	}
	cliResult := cli.Result{PackageContents: result.contents, Value: result, Notices: freshnessNotices(result.Notices)}
	if err == nil {
		return cliResult, nil
	}
	var runErr *RunError
	if errors.As(err, &runErr) {
		cliResult.ExitCode = runErr.ExitCode
		return cliResult, nil
	}
	return cli.Result{}, err
}

func freshnessNotices(notices []Notice) []cli.Notice {
	result := make([]cli.Notice, len(notices))
	for index, notice := range notices {
		result[index] = cli.Notice{Code: notice.Code, Message: notice.Message, TextMessage: notice.TextMessage}
	}
	return result
}
