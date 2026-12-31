package freshnessapp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
)

const (
	CodeOutdated        = "freshness_outdated"
	CodeOffline         = "freshness_offline"
	CodeAuth            = "freshness_auth"
	CodeBusy            = "freshness_busy"
	CodeLockRelease     = "freshness_lock_release_failed"
	CodeUpdateFailed    = "freshness_update_failed"
	CodeConflict        = "freshness_conflict"
	CodeStateUnwritable = "freshness_state_unwritable"
)

// Notice is one session-start diagnostic.
type Notice = cli.Notice

// Result is one throttled freshness attempt.
type Result struct {
	contents        *cli.PackageContents
	Policy          freshness.Policy                `json:"policy"`
	LastOutcome     freshness.Outcome               `json:"lastOutcome,omitempty"`
	Throttled       bool                            `json:"throttled,omitempty"`
	Outdated        []dependency.OutdatedDependency `json:"outdated"`
	Versions        []dependency.VersionChange      `json:"versions,omitempty"`
	RestartRequired bool                            `json:"restartRequired,omitempty"`
	Agents          []string                        `json:"agents,omitempty"`
	RestartAgents   []string                        `json:"restartAgents,omitempty"`
	Notices         []Notice                        `json:"notices,omitempty"`
}

// RunError carries the stable notice code, process exit code, and state
// outcome for one failed attempt.
type RunError struct {
	Code     string
	ExitCode int
	Outcome  freshness.Outcome
	Err      error
}

func (err *RunError) Error() string { return err.Err.Error() }

func (err *RunError) Unwrap() error { return err.Err }

type lockHandle interface {
	io.Closer
}

type acquireLock func(freshness.Store, string) (lockHandle, error)
type readState func(freshness.Store, string) (freshness.State, bool, error)
type writeState func(freshness.Store, string, time.Time, freshness.Policy, freshness.Outcome, bool) error

// Runner serializes, throttles, executes, and records freshness attempts.
type Runner struct {
	store    freshness.Store
	clock    freshness.Clock
	outdated outdatedExecutor
	install  *installExecutor
	acquire  acquireLock
	read     readState
	write    writeState
}

// WithInstall configures non-interactive reconciliation followed by the
// transactional realization service.
func (runner *Runner) WithInstall(reconciler dependencyReconciler, realizer realizationService) *Runner {
	runner.install = &installExecutor{reconciler: reconciler, realizer: realizer}
	return runner
}

// NewRunner constructs the read-only outdated runner. Install execution is
// added through the same runner in the next layer.
func NewRunner(store freshness.Store, clock freshness.Clock, checker outdatedChecker) *Runner {
	return &Runner{
		store: store, clock: clock, outdated: outdatedExecutor{checker: checker},
		acquire: func(store freshness.Store, root string) (lockHandle, error) { return store.TryLock(root) },
		read:    func(store freshness.Store, root string) (freshness.State, bool, error) { return store.Read(root) },
		write:   freshness.Store.WriteAttempt,
	}
}

var errSetupMissing = errors.New("setup has not run: agents.yaml is missing")

func configuration(root string, requested freshness.Policy) (freshness.Policy, dependency.State, error) {
	state, files, err := dependency.LoadStateFiles(root)
	policy, _ := freshness.Resolve(state.Project.Freshness, string(requested), requested != "")
	if err == nil && !files[0].BeforeExists && files[1].BeforeExists {
		err = dependency.ErrMissingProjectWithLock
	} else if err == nil && policy == freshness.PolicyInstall && !files[0].BeforeExists {
		err = errSetupMissing
	}
	return policy, state, err
}

// Run executes the requested policy, or the project policy when it is omitted.
func (runner *Runner) Run(ctx context.Context, root string, requested freshness.Policy) (result Result, runErr error) {
	policy, state, configErr := configuration(root, requested)
	result.Policy = policy
	result.Outdated = []dependency.OutdatedDependency{}
	if err := inspectProjectRoot(root); err != nil {
		result.Notices = []Notice{projectRootNotice(root)}
		return result, &RunError{Code: CodeUpdateFailed, ExitCode: 1, Outcome: freshness.OutcomeFailed, Err: err}
	}
	if policy == freshness.PolicyNone {
		if configErr != nil {
			result.Notices = []Notice{projectStateLoadNotice(root, configErr)}
		}
		return result, nil
	}
	// Refuse an unverifiable lock rebuild before recording any local state.
	if _, err := os.Lstat(filepath.Join(root, dependency.LockFilename)); errors.Is(err, os.ErrNotExist) && policy == freshness.PolicyInstall {
		if err := realizeapp.CheckMissingLock(root); err != nil {
			failure := classifyFailure(err)
			result.Notices = []Notice{failure.notice(root, policy)}
			return result, failure
		}
	}
	lock, err := runner.acquire(runner.store, root)
	if errors.Is(err, freshness.ErrLockBusy) {
		result.Notices = []Notice{noticef(CodeBusy, "Another ACR operation is active. No check ran. Retry with `%s`.", cli.ProjectCommand(root, "acr", "freshness", "run", "--policy", string(policy)))}
		return result, nil
	}
	if err != nil {
		return stateFailure(result, fmt.Errorf("acquire project lock: %w", err), root, policy)
	}
	defer func() {
		if closeErr := lock.Close(); closeErr != nil && runErr == nil {
			result.Notices = append(result.Notices, failureNotice(CodeLockRelease, root, policy))
			runErr = &RunError{Code: CodeLockRelease, ExitCode: 1, Outcome: freshness.OutcomeFailed, Err: fmt.Errorf("release project lock: %w", closeErr)}
		}
	}()

	prior, usable, err := runner.read(runner.store, root)
	if err != nil {
		return stateFailure(result, err, root, policy)
	}
	now := runner.clock().UTC()
	// Version 1 did not distinguish configuration failures from execution failures.
	retryFailed := configErr == nil && (prior.ConfigurationFailed || (prior.SchemaVersion == 1 && prior.LastOutcome == freshness.OutcomeFailed))
	if usable && !retryFailed && freshness.Throttled(prior, policy, now) {
		result.Throttled = true
		result.LastOutcome = prior.LastOutcome
		if configErr != nil {
			notice := projectStateLoadNotice(root, configErr)
			if prior.LastOutcome == freshness.OutcomeOK {
				notice.Message = "No new check ran. " + notice.Message
			} else {
				notice.Message = "The previous check failed. No new check ran. " + notice.Message
			}
			result.Notices = []Notice{notice}
			return result, &RunError{Code: notice.Code, ExitCode: 1, Outcome: freshness.OutcomeFailed, Err: configErr}
		}
		if prior.LastOutcome != freshness.OutcomeOK {
			failure := previousFailure(prior.LastOutcome)
			if prior.LastOutcome == freshness.OutcomeFailed {
				if steps := dependency.RecoveryAdvice(root, state); steps != "" {
					text := failure.Err.Error() + " No new check ran.\n" + steps
					result.Notices = []Notice{{Code: failure.Code, Message: strings.ReplaceAll(text, "\n", "; "), TextMessage: text}}
					return result, failure
				}
			}
			retry := checkNow(root, policy)
			if prior.LastOutcome == freshness.OutcomeConflict {
				retry = cli.ProjectCommand(root, "acr", "install")
			}
			result.Notices = []Notice{noticef(failure.Code, "%s No new check ran. No project files changed. Check now with `%s`.", failure.Err, retry)}
			return result, failure
		}
		return result, nil
	}

	var execution Result
	switch {
	case configErr != nil:
		err = configErr
	case policy == freshness.PolicyOutdated:
		execution, err = runner.outdated.execute(ctx, root)
	case policy == freshness.PolicyInstall:
		if runner.install == nil {
			err = errors.New("install freshness execution is not configured")
		} else {
			execution, err = runner.install.execute(ctx, root)
		}
	default:
		err = fmt.Errorf("unsupported freshness policy %q", policy)
	}
	execution.Policy = policy
	if execution.Outdated == nil {
		execution.Outdated = []dependency.OutdatedDependency{}
	}
	result = execution
	outcome := freshness.OutcomeOK
	var classified *RunError
	if err != nil {
		classified = classifyFailure(err)
		if ctx.Err() != nil && classified.Code == CodeOffline {
			// The caller stopped the check, so a failed request says nothing about the network.
			classified = &RunError{Code: CodeUpdateFailed, ExitCode: 1, Outcome: freshness.OutcomeFailed, Err: ctx.Err()}
		}
		outcome = classified.Outcome
		if configErr != nil {
			result.Notices = append(result.Notices, projectStateLoadNotice(root, configErr))
		} else {
			result.Notices = append(result.Notices, classified.notice(root, policy))
		}
	}
	if writeErr := runner.write(runner.store, root, now, policy, outcome, configErr != nil); writeErr != nil {
		stateResult, stateErr := stateFailure(result, writeErr, root, policy)
		return stateResult, stateErr
	}
	if classified != nil {
		return result, classified
	}
	return result, nil
}

func classifyFailure(err error) *RunError {
	var local *dependency.LocalSourceError
	if errors.As(err, &local) {
		return &RunError{Code: CodeUpdateFailed, ExitCode: 1, Outcome: freshness.OutcomeFailed, Err: err}
	}
	var refusal *cli.Error
	var engineConflict *realize.ConflictError
	var preserveConflict *preserve.ConflictError
	var malformed *adapter.MalformedOutputError
	if errors.As(err, &engineConflict) || errors.As(err, &preserveConflict) || errors.As(err, &malformed) ||
		(errors.As(err, &refusal) && refusal.ExitCode == cli.ExitConflict) {
		return &RunError{Code: CodeConflict, ExitCode: 4, Outcome: freshness.OutcomeConflict, Err: err}
	}
	var remote *dependency.RemoteError
	if errors.As(err, &remote) {
		switch remote.StatusCode {
		case 0:
			return &RunError{Code: CodeOffline, ExitCode: 1, Outcome: freshness.OutcomeOffline, Err: err}
		case http.StatusUnauthorized, http.StatusForbidden:
			source, _ := failedLookup(err)
			if strings.HasPrefix(source, "skills-sh:") {
				return &RunError{Code: CodeUpdateFailed, ExitCode: 1, Outcome: freshness.OutcomeFailed, Err: err}
			}
			return &RunError{Code: CodeAuth, ExitCode: 1, Outcome: freshness.OutcomeAuth, Err: err}
		}
	}
	var network net.Error
	if errors.As(err, &network) {
		return &RunError{Code: CodeOffline, ExitCode: 1, Outcome: freshness.OutcomeOffline, Err: err}
	}
	return &RunError{Code: CodeUpdateFailed, ExitCode: 1, Outcome: freshness.OutcomeFailed, Err: err}
}

func stateFailure(result Result, err error, root string, policy freshness.Policy) (Result, error) {
	result.Notices = append(result.Notices, failureNotice(CodeStateUnwritable, root, policy))
	return result, &RunError{Code: CodeStateUnwritable, ExitCode: 1, Outcome: freshness.OutcomeFailed, Err: err}
}

func inspectProjectRoot(root string) error {
	absolute, err := filepath.Abs(root)
	if err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("resolve project path %q: %w", root, err), "check --project names an accessible directory")
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("canonicalize project path %q: %w", root, err), "check --project names an accessible directory")
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("stat project path %q: %w", root, err), "check --project names an accessible directory")
	}
	if !info.IsDir() {
		return diagnostic.WithAdvice(fmt.Errorf("project path %q is not a directory", root), "check --project names an accessible directory")
	}
	return nil
}

func noticef(code, format string, args ...any) Notice {
	return Notice{Code: code, Message: diagnostic.Messagef(false, format, args...), TextMessage: diagnostic.Textf(format, args...)}
}

func projectRootNotice(root string) Notice {
	return noticef(CodeUpdateFailed, "Freshness could not open project directory %q\ncheck --project names an accessible directory.", root)
}

func projectStateLoadNotice(root string, err error) Notice {
	if errors.Is(err, dependency.ErrMissingProjectWithLock) {
		return noticef(CodeUpdateFailed, "agents.yaml is missing. Keep .agents/registry.lock. Restore the tracked project file with `%s`, or recover your untracked copy from backup.", cli.GitCommand(root, "restore", "--", "agents.yaml"))
	}
	if errors.Is(err, errSetupMissing) {
		return Notice{Code: CodeUpdateFailed, Message: fmt.Sprintf("Project setup has not run. No project files changed. To set up this project, run `%s`.", cli.ProjectCommand(root, "acr", "init"))}
	}
	detail := err.Error()
	var parse *yaml.LoadError
	if errors.As(err, &parse) {
		path := dependency.ProjectFilename
		var lock *dependency.LockDecodeError
		if errors.As(err, &lock) {
			path = dependency.LockFilename
		}
		detail = fmt.Sprintf("Could not read %s near line %d: %s", path, parse.Mark.Line, parse.Message)
	}
	return Notice{Code: CodeUpdateFailed, Message: fmt.Sprintf("%s. No project files changed. After fixing the file, check with `%s`.", diagnostic.Escape(detail), cli.ProjectCommand(root, "acr", "outdated"))}
}

func previousFailure(outcome freshness.Outcome) *RunError {
	failure := &RunError{Code: CodeUpdateFailed, ExitCode: 1, Outcome: outcome, Err: errors.New("The last update check failed.")}
	switch outcome {
	case freshness.OutcomeOffline:
		failure.Code, failure.Err = CodeOffline, errors.New("The last check could not reach the registry.")
	case freshness.OutcomeAuth:
		failure.Code, failure.Err = CodeAuth, errors.New("The last check could not authenticate to GitHub.")
	case freshness.OutcomeConflict:
		failure.Code, failure.ExitCode, failure.Err = CodeConflict, 4, errors.New("The last update found a conflict in the agent files.")
	}
	return failure
}

// failedLookup identifies the resource and the command that can retry its lookup.
func failedLookup(err error) (source, command string) {
	var replay *realizeapp.MaterializationError
	if errors.As(err, &replay) {
		return replay.Source, "check"
	}
	var resolution *dependency.ResolutionError
	if errors.As(err, &resolution) {
		if resolution.LatestLookup {
			return resolution.Source, "outdated --json"
		}
		return resolution.Source, "install --dry-run"
	}
	return "", "install --dry-run"
}

func (failure *RunError) notice(root string, policy freshness.Policy) Notice {
	if failure.Code == CodeConflict {
		var conflict *realize.ConflictError
		if errors.As(failure.Err, &conflict) && len(conflict.Operations) == 1 && conflict.Operations[0].Path == dependency.ProjectFilename {
			return noticef(failure.Code, "Freshness found a conflict in agents.yaml: %s.", conflict.Operations[0].Reason)
		}
		inspect := fmt.Sprintf("Inspect the plan with `%s`.", cli.ProjectCommand(root, "acr", "realize", "--dry-run"))
		if refusal, ok := errors.AsType[*cli.Error](failure.Err); ok && refusal.ExitCode == cli.ExitConflict {
			return Notice{Code: failure.Code, Message: refusal.Message, TextMessage: refusal.TextMessage}
		}
		target := ""
		var malformed *adapter.MalformedOutputError
		if errors.As(failure.Err, &malformed) {
			target = fmt.Sprintf(" at %q", malformed.Target)
		}
		message := fmt.Sprintf("Freshness found a realization conflict%s. %s", target, inspect)
		return Notice{Code: failure.Code, Message: message}
	}
	var replay *realizeapp.MaterializationError
	if errors.As(failure.Err, &replay) && strings.HasPrefix(replay.Source, "tessl:") {
		message := fmt.Sprintf("Freshness could not replay the locked Tessl snapshot: %s. Retry the exact check with `%s`.", replay, cli.ProjectCommand(root, "acr", "check"))
		return Notice{Code: failure.Code, Message: message}
	}
	if text := diagnostic.AdviceText(failure.Err); failure.Code == CodeUpdateFailed && text != "" {
		return Notice{Code: failure.Code, Message: diagnostic.Escape(failure.Err.Error()), TextMessage: text}
	}
	if failure.Code != CodeOffline {
		return failureNotice(failure.Code, root, policy)
	}
	source, command := failedLookup(failure.Err)
	if policy == freshness.PolicyOutdated {
		command = "outdated --json"
	}
	registry := "the dependency registry"
	var github *dependency.RemoteError
	scheme, _ := dependency.SourceScheme(source)
	switch {
	case scheme == dependency.SchemeNPM:
		registry = "the public npm registry"
	case scheme == dependency.SchemeGitHub || scheme == dependency.SchemeSkillsSH || errors.As(failure.Err, &github):
		registry = "GitHub"
	}
	executable := acrExecutable()
	message := fmt.Sprintf("Freshness could not reach %s. Check network access and retry now with `%s`.", registry, cli.ProjectCommand(root, append([]string{executable}, strings.Fields(command)...)...))
	return Notice{Code: CodeOffline, Message: message}
}

// checkNow bypasses the freshness timer without applying an update.
func checkNow(root string, policy freshness.Policy) string {
	if policy == freshness.PolicyInstall {
		return cli.ProjectCommand(root, acrExecutable(), "install", "--dry-run")
	}
	return cli.ProjectCommand(root, acrExecutable(), "outdated", "--json")
}

func acrExecutable() string {
	executable := os.Getenv("ACR_BIN")
	if executable == "" {
		executable = "acr"
	}
	return executable
}

func failureNotice(code, root string, policy freshness.Policy) Notice {
	retry := cli.ProjectCommand(root, "acr", "freshness", "run", "--policy", string(policy))
	switch code {
	case CodeAuth:
		return noticef(code, "Freshness could not authenticate to GitHub\nrun 'gh auth login', then `%s`.", checkNow(root, policy))
	case CodeStateUnwritable:
		return noticef(code, "Freshness state is not writable\nfix ACR_STATE_HOME permissions, then run `%s`.", retry)
	case CodeLockRelease:
		return noticef(code, "Freshness finished but could not release its project lock\nretry `%s` before starting another ACR operation.", retry)
	default:
		return noticef(code, "The update check failed. Inspect this project with `%s`.", checkNow(root, policy))
	}
}
