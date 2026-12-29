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

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/commandline"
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

// Notice is one session-start diagnostic. The CLI maps it onto its notice
// channel without writing a normal result message.
type Notice struct {
	TextMessage string `json:"-"`
	Code        string `json:"code"`
	Message     string `json:"message"`
}

// Result is one throttled freshness attempt.
type Result struct {
	contents        *cli.PackageContents
	Policy          freshness.Policy                `json:"policy"`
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
type writeState func(freshness.Store, string, time.Time, freshness.Policy, freshness.Outcome) error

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
		write: func(store freshness.Store, root string, checkedAt time.Time, policy freshness.Policy, outcome freshness.Outcome) error {
			return store.Write(root, checkedAt, policy, outcome)
		},
	}
}

// Run executes one policy after taking the canonical project lock and
// evaluating its matching-policy throttle window.
func (runner *Runner) Run(ctx context.Context, root string, policy freshness.Policy) (result Result, runErr error) {
	result.Policy = policy
	result.Outdated = []dependency.OutdatedDependency{}
	if err := inspectProjectRoot(root); err != nil {
		result.Notices = []Notice{projectRootNotice(root)}
		return result, &RunError{Code: CodeUpdateFailed, ExitCode: 1, Outcome: freshness.OutcomeFailed, Err: err}
	}
	if policy == freshness.PolicyNone {
		return result, nil
	}
	lock, err := runner.acquire(runner.store, root)
	if errors.Is(err, freshness.ErrLockBusy) {
		result.Notices = []Notice{noticef(CodeBusy, "Another ACR operation is active for this project\nretry '%s'.", commandline.Project(root, nil, "freshness", "run", "--policy", string(policy)))}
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
	if usable && freshness.Throttled(prior, policy, now) {
		result.Throttled = true
		return result, nil
	}

	var execution Result
	switch policy {
	case freshness.PolicyOutdated:
		execution, err = runner.outdated.execute(ctx, root)
	case freshness.PolicyInstall:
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
		outcome = classified.Outcome
		result.Notices = append(result.Notices, classified.notice(root, policy))
	}
	if writeErr := runner.write(runner.store, root, now, policy, outcome); writeErr != nil {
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
	var engineConflict *realize.ConflictError
	var preserveConflict *preserve.ConflictError
	var malformed *adapter.MalformedOutputError
	if errors.As(err, &engineConflict) || errors.As(err, &preserveConflict) || errors.As(err, &malformed) {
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

func projectStateLoadNotice(root string) Notice {
	return noticef(CodeUpdateFailed, "Freshness could not load project state\nfix or remove the invalid project file, then run '%s' to diagnose the failure.", commandline.Project(root, nil, "outdated"))
}

// failedLookup identifies the resource and the command that can retry its lookup.
func failedLookup(err error) (source string, command []string) {
	var replay *realizeapp.MaterializationError
	if errors.As(err, &replay) {
		return replay.Source, []string{"check"}
	}
	var resolution *dependency.ResolutionError
	if errors.As(err, &resolution) {
		if resolution.LatestLookup {
			return resolution.Source, []string{"outdated"}
		}
		return resolution.Source, []string{"install", "--dry-run"}
	}
	return "", []string{"install", "--dry-run"}
}

func (failure *RunError) notice(root string, policy freshness.Policy) Notice {
	var local *dependency.LocalSourceError
	if errors.As(failure.Err, &local) {
		return Notice{Code: failure.Code, Message: failure.Err.Error()}
	}
	var pinRequired *dependency.TesslPinRequiredError
	if errors.As(failure.Err, &pinRequired) {
		packageRef := pinRequired.Source + "@" + pinRequired.Requested
		return Notice{Code: failure.Code, Message: fmt.Sprintf("Tessl dependency %s has no content pin. Restore the reviewed lock or explicitly run `%s`.", packageRef, commandline.Project(root, nil, "install", packageRef))}
	}
	if failure.Code == CodeConflict {
		var conflict *realize.ConflictError
		if errors.As(failure.Err, &conflict) && len(conflict.Operations) == 1 && conflict.Operations[0].Path == dependency.ProjectFilename {
			return noticef(failure.Code, "Freshness found a conflict in agents.yaml: %s.", conflict.Operations[0].Reason)
		}
		target := ""
		var malformed *adapter.MalformedOutputError
		if errors.As(failure.Err, &malformed) {
			target = fmt.Sprintf(" at %q", malformed.Target)
		}
		message := fmt.Sprintf("Freshness found a realization conflict%s. Inspect the plan with `%s`.", target, commandline.Project(root, nil, "realize", "--dry-run"))
		return Notice{Code: failure.Code, Message: message}
	}
	var replay *realizeapp.MaterializationError
	if errors.As(failure.Err, &replay) && strings.HasPrefix(replay.Source, "tessl:") {
		message := fmt.Sprintf("Freshness could not replay the locked Tessl snapshot: %s. Retry the exact check with `%s`.", replay, commandline.Project(root, nil, "check"))
		return Notice{Code: failure.Code, Message: message}
	}
	if failure.Code != CodeOffline {
		return failureNotice(failure.Code, root, policy)
	}
	source, command := failedLookup(failure.Err)
	if policy == freshness.PolicyOutdated {
		command = []string{"outdated"}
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
	executable := os.Getenv("ACR_BIN")
	if executable == "" {
		executable = "acr"
	}
	message := fmt.Sprintf("Freshness could not reach %s. Check network access and retry now with `%s`.", registry, commandline.Executable(executable, root, nil, command[0], command[1:]...))
	return Notice{Code: CodeOffline, Message: message}
}

func failureNotice(code, root string, policy freshness.Policy) Notice {
	switch code {
	case CodeAuth:
		return noticef(code, "Freshness could not authenticate to GitHub\nrun 'gh auth login', then '%s'.", commandline.Project(root, nil, "freshness", "run", "--policy", string(policy)))
	case CodeStateUnwritable:
		return noticef(code, "Freshness state is not writable\nfix ACR_STATE_HOME permissions, then run '%s'.", commandline.Project(root, nil, "freshness", "run", "--policy", string(policy)))
	case CodeLockRelease:
		return noticef(code, "Freshness finished but could not release its project lock\nretry '%s' before starting another ACR operation.", commandline.Project(root, nil, "freshness", "run", "--policy", string(policy)))
	default:
		if policy == freshness.PolicyOutdated {
			return noticef(code, "Freshness could not check for updates\nrun '%s' to diagnose the failure.", commandline.Project(root, nil, "outdated"))
		}
		return noticef(code, "Freshness could not apply updates\nrun '%s' to diagnose the failure.", commandline.Project(root, nil, "install"))
	}
}
