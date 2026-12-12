package lockpolicy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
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
	result, commandErr := application.inner.Execute(ctx, invocation)
	after, err := dependency.LoadState(invocation.ProjectDirectory)
	if err != nil {
		if commandErr != nil {
			return result, commandErr
		}
		return result, applyError(err)
	}
	policy := after.Project.Freshness
	// A command that fails after storing a policy, such as a first install
	// that cannot resolve its dependency, still leaves that policy stored, so
	// its rule is applied and the command's own error is kept.
	if policy == "" || invocation.Command != cli.CommandInit &&
		before.Project.Freshness == policy && before.Project.TrackRealized == after.Project.TrackRealized {
		return result, commandErr
	}
	notices, err := Apply(ctx, invocation.ProjectDirectory)
	result.Notices = append(result.Notices, notices...)
	if err != nil {
		err = applyError(err)
	}
	return result, errors.Join(commandErr, err)
}

func applyError(err error) error {
	return fmt.Errorf("the command completed, but ACR could not apply the lockfile ignore rule: %w; resolve that and run 'acr init' to apply it", err)
}

func ignores(project dependency.Project) bool {
	return project.Freshness == string(freshness.PolicyInstall) && !project.TrackRealized
}

// blockAgrees reports whether the shared file already states the decision.
// It reads without a claim, so it can only skip a write, never make one.
func blockAgrees(projectDirectory string, ignore bool) bool {
	content, err := os.ReadFile(filepath.Join(projectDirectory, filepath.FromSlash(IgnorePath)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	after, err := Rewrite(content, ignore)
	return err == nil && bytes.Equal(content, after)
}

// Apply writes the lock decision for the stored project policy into
// .agents/.gitignore and reports Git state that contradicts it. Tracked
// realization commits the lock under every policy, because the lock carries
// the hash acr verify checks.
func Apply(ctx context.Context, projectDirectory string) ([]cli.Notice, error) {
	project, err := write(projectDirectory)
	if err != nil || project.Freshness == "" {
		return nil, err
	}
	return conflicts(ctx, projectDirectory, project.Freshness, ignores(project))
}

// write takes the setup claim and names this file as one it writes, so it
// never overwrites an ignore file an interrupted realization still has to
// restore, and never recovers that realization as a side effect. A journal
// that restores only other paths, such as the Git exclusion file, is disjoint. It decides from the
// policy as stored under that claim, because a concurrent init may have
// changed it since the command finished. A file that already states the
// decision is left alone without a claim, so an unchanged init still works
// beside a pending recovery.
func write(projectDirectory string) (project dependency.Project, err error) {
	state, err := dependency.LoadState(projectDirectory)
	if err != nil {
		return project, err
	}
	if blockAgrees(projectDirectory, ignores(state.Project)) {
		return state.Project, nil
	}
	root, release, err := realize.ClaimSetupMutation(projectDirectory, false, IgnorePath)
	if err != nil {
		return project, err
	}
	defer func() { err = errors.Join(err, release()) }()
	if state, err = dependency.LoadState(projectDirectory); err != nil {
		return project, err
	}
	project = state.Project
	if project.Freshness == "" {
		return project, nil
	}
	before, exists, err := realize.ReadRootStateFile(root, IgnorePath)
	if err != nil {
		return project, err
	}
	after, err := Rewrite(before.BeforeContent, ignores(project))
	if err != nil || bytes.Equal(before.BeforeContent, after) {
		return project, err
	}
	mode := os.FileMode(0o644)
	if exists {
		mode = os.FileMode(before.BeforeMode)
	} else if err := root.Mkdir(path.Dir(IgnorePath), 0o755); err != nil && !errors.Is(err, os.ErrExist) {
		return project, realize.WrapProjectAccessError("create "+path.Dir(IgnorePath), err)
	}
	return project, realize.WriteSetupFile(root, IgnorePath, after, mode)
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
			return sharedFileNotice(ctx, projectDirectory, false)
		}
		// Git never looks inside an excluded directory, so neither ACR's
		// negation nor one of the user's own can re-include the lock there.
		directory, err := decidingRule(ctx, projectDirectory, path.Dir(dependency.LockFilename))
		if err != nil {
			return nil, err
		}
		if directory.ignores {
			return []cli.Notice{{Code: CodeConflict, Message: fmt.Sprintf(
				"%s excludes the whole %s directory, and Git cannot re-include a file whose parent directory is excluded, so %s stays ignored although it is this project's reviewed pin and has to be committed (freshness %s). ACR did not edit that rule: narrow it so it no longer matches the directory, for example to '%s/*' followed by '!%s' and '!%s', then run 'acr init'.",
				directory.location, path.Dir(dependency.LockFilename), dependency.LockFilename, policy, path.Dir(dependency.LockFilename), dependency.LockFilename, IgnorePath)}}, nil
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
		// A lock a broader rule already ignores needs no block to stay out of
		// commits in other clones. The probe is a sibling the block never names.
		probe, err := decidingRule(ctx, projectDirectory, path.Join(path.Dir(dependency.LockFilename), ".acr-lock-policy-probe"))
		if err != nil {
			return nil, err
		}
		if !probe.ignores || probe.location == "" || negatesLock(projectDirectory, probe.location) {
			shared, err := sharedFileNotice(ctx, projectDirectory, true)
			return append(notices, shared...), err
		}
	}
	return notices, nil
}

// negatesLock reports whether the file holding a rule, named as
// "<file>:<line>", also has a line that un-ignores the lock. That line would
// make the lock committable in other clones, and only ACR's block, which has
// to reach them, then keeps it out. An unreadable file counts as one.
func negatesLock(projectDirectory, location string) bool {
	name, _, _ := strings.Cut(location, ":")
	content, err := os.ReadFile(filepath.Join(projectDirectory, filepath.FromSlash(name)))
	if err != nil {
		return true
	}
	for _, line := range strings.Split(string(content), "\n") {
		if line = strings.TrimSpace(line); strings.HasPrefix(line, "!") && strings.Contains(line, path.Base(dependency.LockFilename)) {
			return true
		}
	}
	return false
}

// sharedFileNotice reports a rule that ignores the shared file the block
// lives in: the block then never reaches another clone.
func sharedFileNotice(ctx context.Context, projectDirectory string, ignore bool) ([]cli.Notice, error) {
	shared, err := decidingRule(ctx, projectDirectory, IgnorePath)
	if err != nil || !shared.ignores {
		return nil, err
	}
	effect := "keeps " + dependency.LockFilename + " committable"
	if ignore {
		effect = "keeps " + dependency.LockFilename + " out of commits"
	}
	return []cli.Notice{{Code: CodeConflict, Message: fmt.Sprintf(
		"%s ignores %s, so the rule that %s cannot reach other clones. ACR did not edit that rule: un-ignore %s and commit it.",
		shared.location, IgnorePath, effect, IgnorePath)}}, nil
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
