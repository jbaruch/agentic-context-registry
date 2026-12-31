package lockpolicy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"runtime"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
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
	preview := invocation.DryRun || invocation.Command == cli.CommandValidate
	managePolicy := !preview
	switch invocation.Command {
	case cli.CommandUpdate, cli.CommandResume, cli.CommandValidate, cli.CommandCheck:
		managePolicy = false
	case cli.CommandMigrate:
		if invocation.Subcommand != "tessl" {
			return application.inner.Execute(ctx, invocation)
		}
	case cli.CommandInit, cli.CommandInstall, cli.CommandRealize, cli.CommandUninstall:
	default:
		return application.inner.Execute(ctx, invocation)
	}
	root, err := realize.OpenProjectRoot(invocation.ProjectDirectory)
	if err != nil {
		if !managePolicy {
			return application.inner.Execute(ctx, invocation)
		}
		result, commandErr := application.inner.Execute(ctx, invocation)
		return result, applyError(commandErr, err, invocation.ProjectDirectory)
	}
	defer root.Close()
	if invocation.Command == cli.CommandCheck || invocation.Command == cli.CommandRealize {
		// The command reports an agents.yaml it cannot decode, with its own retry.
		if err := dependency.CheckMissingProjectLock(root, runtime.GOOS); err != nil && !errors.As(err, new(*dependency.ProjectDecodeError)) {
			return cli.Result{}, err
		} else if err == nil && invocation.Command == cli.CommandCheck {
			return application.inner.Execute(ctx, invocation)
		}
	}
	// State the command cannot load is the command's to refuse.
	before, _, beforeErr := dependency.LoadRootStateForEdit(root)
	result, commandErr := application.inner.Execute(ctx, invocation)
	if preview {
		if local, ok := errors.AsType[*dependency.LocalSourceError](commandErr); before.UpgradeFrom != 0 && !(ok && local.Code == cli.CodeLocalSourceUnauthorized) {
			result.Notices = append(result.Notices, cli.Notice{Code: "schema_upgrade_pending",
				Message: fmt.Sprintf("To upgrade agents.yaml from schemaVersion %d to %d, run\n%s", before.UpgradeFrom, before.Project.SchemaVersion, strings.Join(before.Project.SchemaUpgradeCommands(invocation.ProjectDirectory), "\n"))})
		}
		return result, commandErr
	}
	if !managePolicy && before.UpgradeFrom == 0 {
		return result, commandErr
	}
	if err := realize.VerifyProjectRoot(root); err != nil {
		return result, applyError(commandErr, err, invocation.ProjectDirectory)
	}
	after, files, err := dependency.LoadRootStateForEdit(root)
	if err == nil && before.UpgradeFrom != 0 && after.UpgradeFrom == 0 && after.Project.SchemaVersion > before.UpgradeFrom {
		result.Notices = append(result.Notices, cli.Notice{Code: "schema_upgraded",
			Message: fmt.Sprintf("Upgraded agents.yaml schemaVersion from %d to %d.", before.UpgradeFrom, after.Project.SchemaVersion)})
	}
	if !managePolicy {
		return result, commandErr
	}
	if err != nil {
		// Recovery has its own reader. Only collapse failures of the same live
		// project file, so a new post-command failure still gets reported.
		var repeated *dependency.ProjectDecodeError
		failure, ok := errors.AsType[*cli.Error](commandErr)
		if ok && errors.As(err, &repeated) && errors.Is(beforeErr, repeated) && errors.Is(commandErr, repeated) {
			retry := cli.RecoveryCommand(ctx, invocation.Command, nil)
			return result, cli.NewActionableError(*failure).WithMessage("Could not load %s: %s\nFix the YAML, then run %s.", dependency.ProjectFilename, repeated, retry)
		}
		if beforeErr != nil && invocation.Command == cli.CommandUninstall && commandErr != nil && err.Error() == beforeErr.Error() {
			// An unchanged read failure belongs to uninstall, which already supplied recovery.
			return result, commandErr
		}
		if schema, ok := errors.AsType[dependency.LocalSchemaError](err); ok && errors.Is(beforeErr, schema) && errors.Is(commandErr, schema) {
			return result, commandErr
		}
		return result, applyError(commandErr, err, invocation.ProjectDirectory)
	}
	// Resolution can now fail before first-install setup is stored. Report an
	// existing malformed ignore block alongside that error without writing it.
	var failure *cli.Error
	if invocation.Command == cli.CommandInstall && (invocation.Source != "" || invocation.LocalPath != "") &&
		!files[0].BeforeExists && errors.As(commandErr, &failure) && failure.ExitCode == cli.ExitOperational {
		file, exists, readErr := realize.ReadRootStateFile(root, IgnorePath)
		if readErr == nil && exists {
			_, readErr = Rewrite(file.Content, invocation.Freshness == cli.FreshnessInstall && !invocation.Track)
		}
		if errors.Is(readErr, errMarkers) {
			readErr = diagnostic.WithAdvice(readErr, "apply the repaired lockfile rule with "+cli.ProjectCommand(invocation.ProjectDirectory, "acr", "init"))
		}
		return result, withPolicyDiagnostic(commandErr, readErr)
	}
	policy := after.Project.Freshness
	stored := before.Project.Freshness != policy || before.Project.TrackRealized != after.Project.TrackRealized
	// A command that fails after storing a policy still leaves it stored, so
	// its rule is applied and the command's own error is kept. A failed
	// command that stored nothing, such as a rejected init, writes nothing.
	if policy == "" || !stored && (invocation.Command != cli.CommandInit || commandErr != nil) {
		return result, commandErr
	}
	notices, err := apply(ctx, root, after.Project, &result)
	// Install may already have reported this file.
	if result.LockPolicyPath != "" && !strings.Contains(result.Message, result.LockPolicyPath) {
		confirmation := "Wrote " + result.LockPolicyPath + "."
		switch {
		case result.Message == "":
			result.Message = confirmation
		case invocation.Command == cli.CommandInit:
			result.Message = confirmation + "\n" + result.Message
		default:
			result.Message = strings.TrimRight(result.Message, "\n") + "\n" + confirmation
		}
	}
	result.Notices = append(result.Notices, notices...)
	return result, applyError(commandErr, err, invocation.ProjectDirectory)
}

func applyError(commandErr, policyErr error, projectDirectory string) error {
	if policyErr == nil || errors.Is(commandErr, dependency.ErrMissingProjectWithLock) && errors.Is(policyErr, dependency.ErrMissingProjectWithLock) {
		return commandErr
	}
	fix := "resolve that and run '" + cli.ProjectCommand(projectDirectory, "acr", "init") + "' to apply it"
	const prefix = "ACR could not apply the lockfile ignore rule: "
	policyErr = diagnostic.WithAdvice(fmt.Errorf(prefix+"%w", policyErr), fix)
	if commandErr == nil {
		return fmt.Errorf("the command completed, but %w", policyErr)
	}
	return withPolicyDiagnostic(commandErr, policyErr)
}

func withPolicyDiagnostic(commandErr, policyErr error) error {
	if policyErr == nil {
		return commandErr
	}
	joined := errors.Join(commandErr, policyErr)
	var primary *cli.Error
	if errors.As(commandErr, &primary) {
		failure := *primary
		if failure.TextMessage == "" {
			failure.TextMessage = diagnostic.Escape(failure.Message)
		}
		failure.TextMessage += "\n" + diagnostic.AdviceText(policyErr)
		failure.Message += "; " + policyErr.Error()
		failure.Cause = joined
		return &failure
	}
	return joined
}

func ignores(project dependency.Project) bool {
	return !project.TrackRealized && project.Freshness == string(freshness.PolicyInstall)
}

// blockAgrees reports whether the shared file already states the decision.
// It reads without a claim, so it can only skip a write, never make one.
func blockAgrees(root *os.Root, ignore bool) bool {
	before, _, err := realize.ReadRootStateFile(root, IgnorePath)
	if err != nil {
		return false
	}
	after, err := Rewrite(before.Content, ignore)
	return err == nil && bytes.Equal(before.Content, after)
}

func apply(ctx context.Context, root *os.Root, project dependency.Project, result *cli.Result) ([]cli.Notice, error) {
	if !blockAgrees(root, ignores(project)) {
		var err error
		var written bool
		project, written, err = write(ctx, root)
		if written {
			result.LockPolicyPath = IgnorePath
		}
		if err != nil || project.Freshness == "" {
			return nil, err
		}
	}
	if err := realize.VerifyProjectRoot(root); err != nil {
		return nil, err
	}
	notices, err := conflicts(ctx, root.Name(), project.Freshness, ignores(project))
	if bindingErr := realize.VerifyProjectRoot(root); bindingErr != nil {
		return nil, errors.Join(err, bindingErr)
	}
	return notices, err
}

// write takes the setup claim and names this file as one it writes, so it
// never overwrites an ignore file an interrupted realization still has to
// restore, and never recovers that realization as a side effect. A journal
// that restores only other paths, such as the Git exclusion file, is disjoint. It decides from the
// policy as stored under that claim, because a concurrent init may have
// changed it since the command finished. A file that already states the
// decision is left alone without a claim, so an unchanged init still works
// beside a pending recovery.
func write(ctx context.Context, root *os.Root) (project dependency.Project, written bool, err error) {
	release, err := realize.ClaimRootSetupMutationContext(ctx, root)
	if err != nil {
		return project, false, err
	}
	defer func() { err = errors.Join(err, release()) }()
	return writeClaimed(root)
}

func writeClaimed(root *os.Root) (dependency.Project, bool, error) {
	state, _, err := dependency.LoadRootStateForEdit(root)
	project := state.Project
	if err != nil || project.Freshness == "" {
		return project, false, err
	}
	before, exists, err := realize.ReadRootStateFile(root, IgnorePath)
	if err != nil {
		return project, false, err
	}
	after, err := Rewrite(before.BeforeContent, ignores(project))
	if err != nil || bytes.Equal(before.BeforeContent, after) {
		return project, false, err
	}
	before.Content = after
	if !exists {
		before.Mode = 0o644
		if err := root.Mkdir(path.Dir(IgnorePath), 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return project, false, realize.WrapProjectAccessError("create "+path.Dir(IgnorePath), err)
		}
	}
	err = realize.WriteSetupFile(root, before)
	return project, err == nil, err
}

// conflicts compares the decision with what Git will actually do. ACR owns
// only its block, so anything else that decides the lock is reported with the
// line that decides it and left alone.
func conflicts(ctx context.Context, projectDirectory, policy string, ignore bool) ([]cli.Notice, error) {
	worktree, err := git(ctx, projectDirectory, nil, "rev-parse", "--is-inside-work-tree")
	if contextErr := ctx.Err(); contextErr != nil {
		return nil, contextErr
	}
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 128 &&
			bytes.HasPrefix(exit.Stderr, []byte("fatal: not a git repository (or any ")) {
			return nil, nil
		}
		failure := diagnostic.WithAdvice(fmt.Errorf("could not inspect the Git checkout for lockfile policy conflicts: %w", err), "restore Git access and run '"+cli.ProjectCommand(projectDirectory, "acr", "init")+"' to retry")
		return []cli.Notice{{Code: "git_access_failed", Message: failure.Error(), TextMessage: diagnostic.AdviceText(failure)}}, nil
	}
	if strings.TrimSpace(string(worktree)) == "false" {
		return nil, nil
	}
	lock, err := decidingRule(ctx, projectDirectory, dependency.LockFilename, ignore)
	if err != nil {
		return nil, err
	}
	if !ignore {
		if !lock.ignores {
			return sharedFileNotice(ctx, projectDirectory)
		}
		// Git never looks inside an excluded directory, so neither ACR's
		// negation nor one of the user's own can re-include the lock there.
		directory, err := decidingRule(ctx, projectDirectory, path.Dir(dependency.LockFilename), false)
		if err != nil {
			return nil, err
		}
		if directory.ignores {
			return []cli.Notice{{Code: CodeConflict, Message: fmt.Sprintf(
				"%s excludes the whole %s directory, and Git cannot re-include a file whose parent directory is excluded, so %s stays ignored although it is this project's reviewed pin and has to be committed (freshness %s). ACR did not edit that rule: narrow it so it no longer matches the directory, for example to '%s/*' followed by '!%s' and '!%s', then run '%s'.",
				directory.location, path.Dir(dependency.LockFilename), dependency.LockFilename, policy, path.Dir(dependency.LockFilename), dependency.LockFilename, IgnorePath, cli.ProjectCommand(projectDirectory, "acr", "init"))}}, nil
		}
		return []cli.Notice{{Code: CodeConflict, Message: fmt.Sprintf(
			"%s ignores %s, but this project's lock is the reviewed pin and has to be committed (freshness %s). ACR did not edit that rule: remove it, then run '%s'.",
			lock.location, dependency.LockFilename, policy, cli.ProjectCommand(projectDirectory, "acr", "init"))}}, nil
	}
	var notices []cli.Notice
	if lock.location != "" && !lock.ignores {
		notices = append(notices, cli.Notice{Code: CodeConflict, Message: fmt.Sprintf(
			"%s keeps %s out of Git's ignore rules, but freshness install rewrites it every session and it must not be committed. ACR did not edit that rule: remove it, then run '%s'.",
			lock.location, dependency.LockFilename, cli.ProjectCommand(projectDirectory, "acr", "init"))})
	}
	tracked, err := realize.TrackedPaths(ctx, projectDirectory, []string{dependency.LockFilename})
	if err != nil {
		return nil, err
	}
	if tracked[dependency.LockFilename] {
		notices = append(notices, cli.Notice{Code: CodeConflict, Message: fmt.Sprintf(
			"%s is tracked by Git, but freshness install rewrites it every session and it must not be committed. ACR did not change the index: run 'git rm --cached -- %s' and commit the removal.",
			dependency.LockFilename, dependency.LockFilename)})
	}
	shared, err := sharedFileNotice(ctx, projectDirectory)
	return append(notices, shared...), err
}

// sharedFileNotice reports a rule that ignores the shared file the block
// lives in: the block then never reaches another clone. A file already in the
// index is committed whatever the rules say, so it is not reported. Whether
// some other rule would decide the lock the same way in every clone is not
// guessed at: that depends on files and negations this checkout cannot vouch
// for, and the notice is advisory.
func sharedFileNotice(ctx context.Context, projectDirectory string) ([]cli.Notice, error) {
	shared, err := decidingRule(ctx, projectDirectory, IgnorePath, false)
	if err != nil || !shared.ignores {
		return nil, err
	}
	return []cli.Notice{{Code: CodeConflict, Message: fmt.Sprintf(
		"%s ignores %s, so the lock policy cannot reach other clones. ACR did not edit that rule: un-ignore %s and commit it.",
		shared.location, IgnorePath, IgnorePath)}}, nil
}

type rule struct {
	location string // "<file>:<line>", empty when no pattern matches
	ignores  bool
}

// Only an ignored lock needs rule evidence even when already tracked.
func decidingRule(ctx context.Context, projectDirectory, target string, noIndex bool) (rule, error) {
	args := []string{"check-ignore", "-v", "-z", "--stdin"}
	if noIndex {
		args = append(args, "--no-index")
	}
	output, err := git(ctx, projectDirectory, strings.NewReader(target+"\x00"), args...)
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(exit.Stderr) == 0 {
			return rule{}, nil
		}
		return rule{}, fmt.Errorf("inspect Git ignore rules for %s: %w", target, err)
	}
	source, line, ignores, ok := realize.ParseCheckIgnore(output)
	if !ok {
		return rule{}, fmt.Errorf("inspect Git ignore rules for %s: unexpected git check-ignore output %q", target, output)
	}
	return rule{location: source + ":" + line, ignores: ignores}, nil
}

func git(ctx context.Context, projectDirectory string, stdin io.Reader, args ...string) ([]byte, error) {
	output, err := realize.RunInspectionGitWithStdin(ctx, projectDirectory, "git "+args[0], stdin, args...)
	var exit *exec.ExitError
	if errors.As(err, &exit) && len(exit.Stderr) != 0 {
		err = fmt.Errorf("%w: %s", err, strings.TrimSpace(string(exit.Stderr)))
	}
	return output, err
}
