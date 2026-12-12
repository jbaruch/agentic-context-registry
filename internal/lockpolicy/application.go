package lockpolicy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// CodeConflict reports Git state ACR does not own that contradicts the lock
// rule: a user ignore rule, or a lock already in the index.
const CodeConflict = "lock_policy_conflict"

// Application applies the lock rule after the commands that can set the
// freshness policy. Those commands write agents.yaml through several
// different transactions, so the rule is applied once here, from the state
// they left, instead of inside each of them.
type Application struct {
	inner cli.Application
}

// NewApplication wraps the application boundary with the lock rule.
func NewApplication(inner cli.Application) *Application {
	return &Application{inner: inner}
}

// Execute delegates, then applies the rule when the command was acr init or
// left a different lock decision than it found. acr init applies it even when
// nothing changed, which makes it the way to adopt the rule in an existing
// project and to retry after a failure here.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	switch invocation.Command {
	case cli.CommandInit, cli.CommandInstall, cli.CommandRealize, cli.CommandUninstall, cli.CommandMigrate:
	default:
		return application.inner.Execute(ctx, invocation)
	}
	// Producer conversion works on a package, not on a project's state.
	if invocation.DryRun || invocation.Command == cli.CommandMigrate && invocation.Subcommand != "tessl" {
		return application.inner.Execute(ctx, invocation)
	}
	// State the command cannot load is the command's to refuse.
	before, _ := dependency.LoadState(invocation.ProjectDirectory)
	result, err := application.inner.Execute(ctx, invocation)
	if err != nil {
		return result, err
	}
	after, err := dependency.LoadState(invocation.ProjectDirectory)
	if err != nil {
		return result, applyError(err)
	}
	policy := after.Project.Freshness
	if policy == "" || invocation.Command != cli.CommandInit &&
		before.Project.Freshness == policy && before.Project.TrackRealized == after.Project.TrackRealized {
		return result, nil
	}
	notices, err := Apply(ctx, invocation.ProjectDirectory, after.Project)
	result.Notices = append(result.Notices, notices...)
	if err != nil {
		return result, applyError(err)
	}
	return result, nil
}

func applyError(err error) error {
	return fmt.Errorf("the command completed, but ACR could not apply the lockfile ignore rule: %w; resolve that and run 'acr init' to apply it", err)
}

// Apply writes the lock decision for project into .agents/.gitignore and
// reports Git state that contradicts it. Tracked realization commits the lock
// under every policy, because the lock carries the hash acr verify checks.
func Apply(ctx context.Context, projectDirectory string, project dependency.Project) ([]cli.Notice, error) {
	ignore := project.Freshness == string(freshness.PolicyInstall) && !project.TrackRealized
	if err := write(projectDirectory, ignore); err != nil {
		return nil, err
	}
	return conflicts(ctx, projectDirectory, project.Freshness, ignore)
}

// write takes the setup claim that also covers this file, so it never
// overwrites an ignore file an interrupted realization still has to restore,
// and never recovers that realization as a side effect.
func write(projectDirectory string, ignore bool) (err error) {
	project, release, err := realize.ClaimSetupMutation(projectDirectory, true)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, release()) }()
	before, exists, err := realize.ReadRootStateFile(project, IgnorePath)
	if err != nil {
		return err
	}
	after, err := Rewrite(before.BeforeContent, ignore)
	if err != nil || bytes.Equal(before.BeforeContent, after) {
		return err
	}
	mode := os.FileMode(0o644)
	if exists {
		mode = os.FileMode(before.BeforeMode)
	} else if err := project.Mkdir(path.Dir(IgnorePath), 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return realize.WrapProjectAccessError("create "+path.Dir(IgnorePath), err)
	}
	return realize.WriteSetupFile(project, IgnorePath, after, mode)
}

// conflicts compares the decision with what Git will actually do. ACR owns
// only its block, so anything else that decides the lock is reported with the
// line that decides it and left alone.
func conflicts(ctx context.Context, projectDirectory, policy string, ignore bool) ([]cli.Notice, error) {
	if _, err := git(ctx, projectDirectory, "rev-parse", "--is-inside-work-tree"); err != nil {
		var exit *exec.ExitError
		if errors.Is(err, exec.ErrNotFound) || errors.As(err, &exit) {
			return nil, nil // No Git, or not a checkout: nothing can contradict the rule.
		}
		return nil, fmt.Errorf("inspect Git checkout: %w", err)
	}
	lock, err := decidingRule(ctx, projectDirectory, dependency.LockFilename)
	if err != nil {
		return nil, err
	}
	if !ignore {
		if !lock.ignores {
			return nil, nil
		}
		// Git never looks inside an excluded directory, so neither ACR's
		// negation nor one of the user's own can re-include the lock there.
		directory, err := decidingRule(ctx, projectDirectory, path.Dir(dependency.LockFilename))
		if err != nil {
			return nil, err
		}
		if directory.ignores {
			return []cli.Notice{{Code: CodeConflict, Message: fmt.Sprintf(
				"%s excludes the whole %s directory, and Git cannot re-include a file whose parent directory is excluded, so %s stays ignored although it is this project's reviewed pin and has to be committed (freshness %s). ACR did not edit that rule: narrow it so it no longer matches the directory, for example to '%s/*' followed by '!%s', then run 'acr init'.",
				directory.location, path.Dir(dependency.LockFilename), dependency.LockFilename, policy, path.Dir(dependency.LockFilename), dependency.LockFilename)}}, nil
		}
		return []cli.Notice{{Code: CodeConflict, Message: fmt.Sprintf(
			"%s ignores %s, but this project's lock is the reviewed pin and has to be committed (freshness %s). ACR did not edit that rule: remove it, then run 'acr init'.",
			lock.location, dependency.LockFilename, policy)}}, nil
	}
	var notices []cli.Notice
	if lock.location != "" && !lock.ignores {
		notices = append(notices, cli.Notice{Code: CodeConflict, Message: fmt.Sprintf(
			"%s keeps %s out of Git's ignore rules, but freshness install rewrites it every session and it must not be committed. ACR did not edit that rule: remove it, then run 'acr init'.",
			lock.location, dependency.LockFilename)})
	}
	tracked, err := realize.TrackedPaths(ctx, projectDirectory, []string{dependency.LockFilename, IgnorePath})
	if err != nil {
		return nil, err
	}
	if tracked[dependency.LockFilename] {
		notices = append(notices, cli.Notice{Code: CodeConflict, Message: fmt.Sprintf(
			"%s is tracked by Git, but freshness install rewrites it every session and it must not be committed. ACR did not change the index: run 'git rm --cached -- %s' and commit the removal.",
			dependency.LockFilename, dependency.LockFilename)})
	}
	if !tracked[IgnorePath] {
		shared, err := decidingRule(ctx, projectDirectory, IgnorePath)
		if err != nil {
			return nil, err
		}
		if shared.ignores {
			notices = append(notices, cli.Notice{Code: CodeConflict, Message: fmt.Sprintf(
				"%s ignores %s, so the rule that keeps %s out of commits cannot reach other clones. ACR did not edit that rule: un-ignore %s and commit it.",
				shared.location, IgnorePath, dependency.LockFilename, IgnorePath)})
		}
	}
	return notices, nil
}

type rule struct {
	location string // "<file>:<line>", empty when no pattern matches
	ignores  bool
}

// decidingRule asks Git which pattern decides target. --no-index keeps the
// answer about the rules alone, whether or not the path is tracked.
func decidingRule(ctx context.Context, projectDirectory, target string) (rule, error) {
	output, err := git(ctx, projectDirectory, "check-ignore", "-v", "--no-index", "--", target)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return rule{}, nil
		}
		return rule{}, fmt.Errorf("inspect Git ignore rules for %s: %w", target, err)
	}
	// <source>:<line>:<pattern>\t<path>
	evidence, _, _ := strings.Cut(strings.TrimRight(string(output), "\n"), "\t")
	fields := strings.SplitN(evidence, ":", 3)
	if len(fields) != 3 {
		return rule{}, fmt.Errorf("inspect Git ignore rules for %s: unexpected git check-ignore output %q", target, evidence)
	}
	return rule{location: fields[0] + ":" + fields[1], ignores: !strings.HasPrefix(fields[2], "!")}, nil
}

func git(ctx context.Context, projectDirectory string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, "git", args...)
	command.Dir = projectDirectory
	command.Env = append(command.Environ(), "LC_ALL=C", "GIT_OPTIONAL_LOCKS=0")
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil && stderr.Len() != 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return output, err
}
