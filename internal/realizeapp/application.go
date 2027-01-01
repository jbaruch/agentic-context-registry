package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Application adds realization commands to the dependency application.
type Application struct {
	service  *Service
	fallback cli.Application
}

// NewApplication constructs the complete shipped application boundary.
func NewApplication(github dependency.GitHub) *Application {
	resolver := dependency.NewResolver(github)
	return &Application{service: NewService(resolver), fallback: dependency.NewApplicationWithPreflight(github, checkProjectCapabilities)}
}

// agents is the invocation's --agent list, kept when check names its realize retry.
func capabilityError(ctx context.Context, err *adapter.UnsupportedError, command cli.Command, agents []string, untouched bool) *cli.Error {
	combinations := slices.Clone(err.Combinations)
	for i := range combinations {
		if combinations[i].Code == "" {
			combinations[i].Code = adapter.CodeUnsupportedAdapterCapability
		}
	}
	message := err.TextMessage()
	if untouched {
		// Check refuses as realize does, so it names the realize retry.
		retry := ""
		switch {
		case len(err.Choices) > 0 && command == cli.CommandCheck:
			retry = cli.AfterSetupCommand(ctx, cli.CommandRealize)
		case len(err.Choices) > 0:
			retry = cli.AfterSetupCommand(ctx, command)
		case command == cli.CommandCheck:
			retry = cli.RecoveryCommand(ctx, cli.CommandRealize, agents)
		}
		completesCommand := strings.HasSuffix(message, "run "+retry)
		message += "\nNothing was written."
		if retry != "" && !completesCommand {
			message += " Then retry: " + retry
		}
	}
	exit, code := cli.ExitConflict, adapter.CodeUnsupportedAdapterCapability
	if len(combinations) > 0 && !slices.ContainsFunc(combinations, func(c adapter.UnsupportedCombination) bool {
		return c.Code != string(adapter.ConflictGrokRuleHost) && c.Code != string(adapter.ConflictCopilotRuleHost)
	}) {
		exit, code = cli.ExitOperational, "realization_failed"
	}
	return &cli.Error{ExitCode: exit, Code: code, Message: message, Combinations: combinations, Actionable: true, Cause: err}
}

// invocationAgents is the --agent list, or nil so a recovery command omits it.
func invocationAgents(invocation cli.Invocation) []string {
	if len(invocation.Agents) == 0 {
		return nil
	}
	return invocation.Agents
}

// NewWindowsApplication admits only the native Codex project journey, without
// the Unix setup, migration, freshness or release-notice applications.
func NewWindowsApplication(github dependency.GitHub) cli.Application {
	app := NewApplication(github)
	return cli.ApplicationFunc(func(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
		switch invocation.Command {
		case cli.CommandInstall, cli.CommandUninstall:
			// A bare uninstall lists what is installed.
			if invocation.Command == cli.CommandUninstall && invocation.Source == "" {
				break
			}
			if err := checkWindowsSource(invocation); err != nil {
				return cli.Result{}, err
			}
		case cli.CommandCheck, cli.CommandRealize:
			if invocation.Track || len(invocation.Agents) != 0 && !slices.Equal(invocation.Agents, []string{"codex"}) {
				return cli.Result{}, dependency.WindowsProjectRefusal("Windows realization supports only the configured Codex adapter without --track")
			}
		default:
			return cli.Result{}, dependency.WindowsProjectRefusal("this project command is not available on Windows\nrun it on a supported Unix host")
		}
		return app.Execute(ctx, invocation)
	})
}

func checkWindowsSource(invocation cli.Invocation) error {
	scheme, err := dependency.SourceScheme(invocation.Source)
	if err != nil || scheme != dependency.SchemeGitHub || invocation.LocalPath != "" || invocation.Reconcile ||
		len(invocation.Agents) != 0 || invocation.FreshnessExplicit || invocation.IfMissing || invocation.Downgrade != cli.DowngradeUnset {
		return dependency.WindowsProjectRefusal("Windows install and uninstall require an explicit remote GitHub source and an existing Codex configuration\nsetup and pinning options are not available")
	}
	return nil
}

// Execute dispatches realization and dependency commands.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	ctx = adapter.WithSkillSettings(ctx)
	var mode realize.Mode
	switch invocation.Command {
	case cli.CommandRealize:
		mode = realize.ModeApply
		if invocation.DryRun {
			mode = realize.ModeDryRun
		}
	case cli.CommandCheck:
		mode = realize.ModeCheck
	case cli.CommandVerify:
		return verify(cli.RecoveryProject(ctx, invocation.ProjectDirectory))
	case cli.CommandUninstall:
		return application.uninstall(ctx, invocation)
	case cli.CommandInstall, cli.CommandUpdate:
		return application.resolveThenRealize(ctx, invocation)
	case cli.CommandPrepareExclusion:
		authorize := func(projectDirectory string) error {
			err := dependency.AuthorizePendingLocalRecovery(projectDirectory)
			if local := dependency.LocalCLIError(err); local != nil {
				local.Message = local.Code + ": local recovery authorization could not be verified. To recover, preserve the owning worktree, journal and recovery record. Locate or restore the verified owning project with its original Git registration and matching authorization, then change to that restored project and retry with `" + cli.ProjectCommand(".", "acr", "prepare-exclusion") + "`. If you cannot verify the owner or authorization, leave the records intact and escalate."
				local.Actionable = true
				return local
			}
			return err
		}
		message, err := realize.PrepareExclusionRemoval(ctx, invocation.ProjectDirectory, authorize)
		if err != nil {
			var scoped *cli.Error
			if errors.As(err, &scoped) {
				return cli.Result{}, err
			}
			return cli.Result{}, realizationError(ctx, err, invocation)
		}
		return cli.Result{Message: message, Value: map[string]string{"message": message}}, nil
	case cli.CommandReconcileExclusion:
		message := "Removed the prepared recovery record. Shared files and project output were unchanged."
		err := realize.ReconcileGitExclusion(ctx, invocation.ProjectDirectory, invocation.ExclusionFenceHash)
		if err == realize.ErrNoPendingExclusion {
			message = "There is no pending recovery record here. Nothing was written. Retry the original ACR command."
		} else if err != nil {
			return cli.Result{}, realizationError(ctx, err, invocation)
		}
		return cli.Result{Message: message, Value: map[string]string{"message": message}}, nil
	default:
		return application.fallback.Execute(ctx, invocation)
	}
	result, err := application.service.run(ctx, invocation.ProjectDirectory, invocation.Agents, mode, invocation.Track, mode == realize.ModeApply, nil, &invocation)
	const rollbackMessage = "Rolled back the interrupted transaction."
	if err != nil {
		var output cli.Result
		if result.RolledBack {
			output = cli.Result{Message: rollbackMessage, Value: map[string]bool{"rolledBack": true}}
			if errors.Is(err, ErrNoAgentsSelected) {
				return output, cli.NewActionableError(cli.Error{
					ExitCode: cli.ExitOperational, Code: "realization_failed", Cause: err,
					Message: "Realization did not run because no agents are configured. Retry your original setup command.",
				})
			}
		}
		failure := realizationError(ctx, err, invocation)
		var scoped *cli.Error
		if result.dependencyRecovery != "" && errors.As(failure, &scoped) {
			scoped.TextMessage = scoped.Code + ": " + result.dependencyRecovery
			scoped.Message, scoped.Actionable = strings.ReplaceAll(scoped.TextMessage, "\n", "; "), true
		}
		return output, failure
	}
	message := realizationMessage(mode, result)
	if result.RolledBack {
		message = rollbackMessage + "\n" + message
	}
	return cli.Result{Message: message, Value: result, PackageContents: result.PackageContents, Notices: realizationNotices(invocation, result.Notices, mode == realize.ModeApply && !result.Plan.HasChanges(), mode == realize.ModeApply && (cli.IsInit(ctx) || result.first))}, nil
}

// resolveThenRealize runs the dependency step, which writes agents.yaml and
// the lock, then realizes the project's selected agents through the service
// 'acr realize' and the freshness install policy use. --lock-only stops after
// the first step. A failed realization leaves the written state in place and
// names the plain 'acr realize' that finishes it.
func (application *Application) resolveThenRealize(ctx context.Context, invocation cli.Invocation) (result cli.Result, err error) {
	if invocation.LocalPath != "" && invocation.ChooseInstallSetup != nil && !invocation.LockOnly {
		var release func() error
		ctx, release = dependency.WithLocalInstallSnapshot(ctx)
		defer func() { err = dependency.WithPackageCleanup(err, release()) }()
	}
	result, err = application.fallback.Execute(ctx, invocation)
	if err != nil || invocation.LockOnly {
		return result, err
	}
	change, _ := result.Value.(dependency.ChangeResult)
	state, ok := change.Proposed()
	if !ok {
		return result, nil
	}
	if len(state.Project.Agents) == 0 {
		outcome := "nothing was realized"
		if invocation.DryRun {
			outcome = "nothing would be realized"
		}
		result.Message += "\nNo agents are configured in " + dependency.ProjectFilename + ", so " + outcome + ".\nRun `" + cli.ProjectCommand(cli.RecoveryProject(ctx, invocation.ProjectDirectory), "acr", "init") + "` to select agents."
		return result, nil
	}
	mode := realize.ModeApply
	var realized Result
	if invocation.DryRun {
		mode = realize.ModeDryRun
	}
	// An unchanged update can configure the live selection with the native
	// files in one transaction, after any interrupted transaction recovers.
	configureUpdate := invocation.Command == cli.CommandUpdate && !change.Changed && (state.Project.SharedSkills || slices.Contains(state.Project.Agents, "antigravity"))
	if configureUpdate {
		realized, err = application.service.run(ctx, invocation.ProjectDirectory, nil, mode, false, !invocation.DryRun, &change, &invocation)
	} else if invocation.DryRun {
		realized, err = application.service.RunState(change.PreviewContext(ctx), invocation.ProjectDirectory, state, nil, mode)
	} else {
		realized, err = application.service.ApplyResolved(ctx, invocation.ProjectDirectory, change, true)
	}
	if err != nil {
		var concurrent *ConcurrentStateChangeError
		if errors.As(err, &concurrent) {
			// The files were written, but nothing is installed.
			result.Message = strings.TrimPrefix(result.Message, change.Receipt(invocation, nil)+"\n")
		} else {
			result.Message = change.Details(invocation.DryRun)
		}
		var refusal *cli.Error
		if configureUpdate && errors.As(err, &refusal) && refusal.Actionable {
			return result, err
		}
		return result, afterResolveError(ctx, err, invocation, change.Changed)
	}
	message := realizationMessage(mode, realized)
	if invocation.Command == cli.CommandInstall && len(realized.setupFiles) > 0 {
		if changeCount(realized.Plan) == 0 {
			message = "No native changes for " + strings.Join(realized.Agents, ", ") + "."
		}
		message += "\nWrote " + strings.Join(realized.setupFiles, " and ") + "."
	}
	changes := changeCount(realized.Plan)
	written, removed, kept := splitRemoved(realized.Plan)
	if destinations := receiptDestinations("", written); destinations != "" {
		message += "\n" + destinations
	}
	verb := "Removed: "
	if invocation.DryRun {
		verb = "Would remove: "
	}
	if destinations := receiptDestinations(verb, removed); destinations != "" {
		message += "\n" + destinations
	}
	message += keptLine(kept, invocation.DryRun)
	if realized.RolledBack {
		message = "Rolled back the interrupted transaction.\n" + message
	}
	result.Notices = mergeNotices(result.Notices, realizationNotices(invocation, realized.Notices, mode == realize.ModeApply && !change.Changed && !realized.Plan.HasChanges(), invocation.ChooseInstallSetup != nil || invocation.AddingInstallAgents || realized.first))
	realized.Notices = nil
	result.PackageContents = realized.PackageContents
	result.Value = resolvedRealization{ChangeResult: change, Realization: realized}
	if invocation.Command != cli.CommandUpdate || mode != realize.ModeApply || realized.RolledBack || changes != 0 {
		receipt := change.Receipt(invocation, &realized.Plan)
		if strings.HasPrefix(receipt, "Already ") && !realized.RolledBack && changes == 0 {
			// The receipt already says nothing changed; keep only other details.
			_, rest, _ := strings.Cut(result.Message, "\n")
			rest = strings.TrimPrefix(strings.TrimPrefix(rest, dependency.CurrentStateLine), "\n")
			result.Message = strings.TrimSuffix(receipt+"\n"+rest, "\n")
			return result, nil
		}
		if receipt != "" {
			// Locked earlier, but this run put the package's files in place.
			_, rest, _ := strings.Cut(result.Message, "\n")
			result.Message = receipt + "\n" + rest
		}
		result.Message += "\n" + message
	}
	return result, nil
}

// mergeNotices appends the realization notices the dependency step has not
// already reported, such as the local-dependency notice both steps emit.
func mergeNotices(resolved, realized []cli.Notice) []cli.Notice {
	for _, notice := range realized {
		if !slices.Contains(resolved, notice) {
			resolved = append(resolved, notice)
		}
	}
	return resolved
}

// resolvedRealization is the JSON result of a command that resolved and
// realized: the dependency change plus the realization that followed it.
type resolvedRealization struct {
	dependency.ChangeResult
	Realization Result `json:"realization"`
}

// afterResolveError keeps the exit classification of a realization failure
// and says what the dependency step already wrote. A dry run wrote nothing.
func afterResolveError(ctx context.Context, err error, invocation cli.Invocation, changed bool) error {
	status, retry := "Nothing was written.", invocation.Command
	if changed && !invocation.DryRun {
		status, retry = "agents.yaml and .agents/registry.lock were written. No native files changed.", cli.CommandRealize
	}
	if duplicate := duplicateConfigRefusal(ctx, err, retry, status); duplicate != nil {
		return duplicate
	}
	failure := cli.Error{ExitCode: cli.ExitOperational, Code: "realization_failed", Message: err.Error(), Cause: err}
	if classified := (*cli.Error)(nil); errors.As(realizationError(ctx, err, invocation), &classified) {
		failure = *classified
	}
	var conflicts *realize.ConflictError
	if errors.As(err, &conflicts) {
		if grouped := diagnostic.AdviceText(err); grouped != "" {
			failure.TextMessage, failure.Message = grouped, grouped
		}
	}
	separator := "; "
	if invocation.Output != cli.OutputJSON {
		separator = "\n"
		if failure.TextMessage != "" {
			failure.Message = failure.TextMessage
		}
	}
	failure.TextMessage = ""
	var concurrent *ConcurrentStateChangeError
	switch {
	case errors.As(err, &concurrent):
		failure.Message = concurrent.Error()
	case invocation.DryRun:
		failure.Message = "realization preview failed after resolving dependencies" + separator + "nothing was written: " + failure.Message
	case changed:
		boundary := "realization failed after %s and %s were written: "
		if conflicts != nil {
			boundary = "%s and %s were written. No native files changed." + separator
		}
		followup := "fix the cause, then run " + cli.RecoveryCommand(ctx, cli.CommandRealize, nil)
		if conflicts != nil && conflicts.TextMessage() != "" {
			followup = "Then run " + cli.RecoveryCommand(ctx, cli.CommandRealize, nil)
		}
		failure.Message = fmt.Sprintf(boundary+"%s"+separator+"%s",
			dependency.ProjectFilename, dependency.LockFilename, failure.Message, followup)
	default:
		failure.Message = fmt.Sprintf("realization failed"+separator+"%s and %s were already current: %s"+separator+"fix the cause, then run %s",
			dependency.ProjectFilename, dependency.LockFilename, failure.Message, cli.RecoveryCommand(ctx, cli.CommandRealize, nil))
	}
	failure.Actionable = true
	return &failure
}

// uninstall refuses a malformed SOURCE at the command boundary, where an
// invalid argument belongs, and hands everything else to the service.
// SourceSchemeError is that argument's typed refusal. Any other error from
// the check stays operational, as a source read from stored state does.
func (application *Application) uninstall(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	if invocation.Source == "" {
		refusal := &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Message: "usage: " + cli.UsageLine(cli.CommandUninstall)}
		refusal = withInstalledSources(refusal, invocation.ProjectDirectory, "\n")
		if commands := uninstallCommands(ctx, invocation.ProjectDirectory); commands != "" {
			refusal.TextMessage = commands
		}
		return cli.Result{}, refusal
	}
	if _, err := dependency.SourceScheme(invocation.Source); err != nil {
		var invalid *dependency.SourceSchemeError
		if errors.As(err, &invalid) {
			return cli.Result{}, &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Message: invalid.Error(), Actionable: true, Cause: err}
		}
		return cli.Result{}, realizationError(ctx, err, invocation)
	}
	result, err := application.service.uninstall(ctx, invocation.ProjectDirectory, invocation.Source, invocation.DryRun, invocation.LockOnly)
	if err != nil {
		if errors.Is(err, errUninstallRolledBack) {
			return cli.Result{Value: map[string]bool{"rolledBack": true}}, cli.NewActionableError(cli.Error{
				ExitCode: cli.ExitOperational, Code: "realization_failed", Message: err.Error(), Cause: err,
			})
		}
		failure := uninstallError(ctx, err, invocation)
		var undeclared *cli.Error
		if errors.As(failure, &undeclared) && undeclared.Code == cli.CodeDependencyNotDeclared {
			// The commands replace the advice to list the dependencies.
			cause, _, _ := strings.Cut(undeclared.TextMessage, "\n")
			undeclared = withInstalledSources(undeclared, invocation.ProjectDirectory, ". ")
			if commands := uninstallCommands(ctx, invocation.ProjectDirectory); commands != "" {
				undeclared.TextMessage = cause + "\n" + commands
			}
			return cli.Result{}, undeclared
		}
		return cli.Result{}, failure
	}
	return cli.Result{
		PackageContents: result.contents,
		Message:         uninstallMessage(result, invocation.DryRun, invocation.LockOnly),
		Value:           result,
		Notices:         realizationNotices(invocation, result.Notices, false, false),
	}, nil
}

func withInstalledSources(refusal *cli.Error, project, separator string) *cli.Error {
	summary, err := installedSources(project)
	text := summary
	if err != nil {
		summary = diagnostic.Escape(err.Error())
		text = diagnostic.AdviceText(err)
		if text == "" {
			text = summary
		}
	}
	if refusal.TextMessage == "" {
		refusal.TextMessage = refusal.Message
	}
	refusal.TextMessage += "\n" + text
	refusal.Message += separator + summary
	refusal.Actionable = true
	return refusal
}

// installedSources lists what uninstall can remove, so a wrong or missing
// SOURCE leads to the right one.
func installedSources(project string) (string, error) {
	state, err := dependency.LoadState(project)
	if err != nil {
		return "", err
	}
	if len(state.Project.Dependencies) == 0 {
		return "No dependencies are installed.", nil
	}
	sources := make([]string, 0, len(state.Project.Dependencies))
	for _, declaration := range state.Project.Dependencies {
		sources = append(sources, diagnostic.Escape(declaration.Source))
	}
	return "Installed: " + strings.Join(sources, ", ") + ".", nil
}

// uninstallCommands names each installed package as the command that removes
// it. It is empty when the project state cannot be read.
func uninstallCommands(ctx context.Context, project string) string {
	state, err := dependency.LoadState(project)
	if err != nil {
		return ""
	}
	if len(state.Project.Dependencies) == 0 {
		return "No dependencies are installed."
	}
	lines := []string{"Name the package to remove:"}
	for _, declaration := range state.Project.Dependencies {
		lines = append(lines, cli.ProjectCommand(cli.RecoveryProject(ctx, ""), "acr", "uninstall", declaration.Source))
	}
	return strings.Join(lines, "\n")
}

func uninstallError(ctx context.Context, err error, invocation cli.Invocation) error {
	if notDeclared := dependency.NotDeclaredCLIError(cli.RecoveryProject(ctx, ""), err); notDeclared != nil {
		return notDeclared
	}
	var remaining *RemainingPackagesError
	if errors.As(err, &remaining) {
		return &cli.Error{ExitCode: cli.ExitOperational, Code: "remaining_packages_unavailable", Message: err.Error(), TextMessage: remaining.TextMessage(), Actionable: true, Cause: err}
	}
	return realizationError(ctx, err, invocation)
}

// uninstallMessage names the removed release, the agents it covered and where
// it removed native files. Under --lock-only nothing was realized, so it names
// the follow-up instead.
func uninstallMessage(result UninstallResult, dryRun, lockOnly bool) string {
	removed := result.Source
	if result.Removed != nil {
		removed += "@" + result.Removed.Reference()
	}
	verb := "Removed"
	if dryRun {
		verb = "Would remove"
	}
	if lockOnly && dryRun && result.VendorTreeRemoval != nil {
		return fmt.Sprintf("Would remove %s from %s and %s and delete the entire vendor tree at %s.", removed, dependency.ProjectFilename, dependency.LockFilename, result.VendorTreeRemoval.Path)
	}
	if lockOnly {
		message := fmt.Sprintf("%s %s from %s and %s.", verb, removed, dependency.ProjectFilename, dependency.LockFilename)
		if result.followUp != "" {
			message += "\n" + result.followUp
		}
		return message
	}
	message := fmt.Sprintf("%s %s", verb, removed)
	if len(result.Agents) != 0 {
		message += " for " + strings.Join(result.Agents, ", ")
	}
	message += "."
	written, gone, kept := splitRemoved(result.Plan)
	if destinations := receiptDestinations(verb+" from: ", append(written, gone...)); destinations != "" {
		message += "\n" + destinations
	}
	return message + keptLine(kept, dryRun)
}

// realizationNotices converts realization notices for output. A missing
// session-start update check is said in text only when setup chose the
// selection or this is the project's first realization (setup is true);
// JSON always carries it.
func realizationNotices(invocation cli.Invocation, notices []adapter.Notice, unchangedApply, setup bool) []cli.Notice {
	result := make([]cli.Notice, 0, len(notices))
	session := invocation.SessionMaintenance()
	for _, notice := range notices {
		if unchangedApply && invocation.Output != cli.OutputJSON && notice.Code == adapter.CodeHookSkipped {
			continue
		}
		if !setup && invocation.Output != cli.OutputJSON && notice.Code == adapter.CodeHookSkipped && freshness.RoutineRealizationNotice(notice) {
			continue
		}
		if session && freshness.RoutineRealizationNotice(notice) {
			continue
		}
		message, text := notice.Message, notice.TextMessage
		if notice.Path != "" {
			message = notice.Path + ": " + message
			if text != "" {
				text = notice.Path + ": " + text
			}
		}
		result = append(result, cli.Notice{Code: notice.Code, Message: message, TextMessage: text})
	}
	return result
}

// duplicateConfigRefusal names the actual write boundary and the command
// that can finish once the owner has reconciled their config.
func duplicateConfigRefusal(ctx context.Context, err error, retry cli.Command, status string) *cli.Error {
	var conflict *preserve.ConflictError
	var native *adapter.NativeValidationError
	remedy := "Then run"
	if errors.As(err, &conflict) && conflict.Code == preserve.CodeDuplicateConfigEntry {
		remedy = "Reconcile the duplicate entries in " + conflict.Path + ", then run"
	} else if !errors.As(err, &native) || native.Code != adapter.CodeDuplicateConfigEntry {
		return nil
	}
	return cli.Error{ExitCode: cli.ExitConflict, Code: "realization_conflict", Cause: err, Actionable: true}.WithMessage(
		"%s\n%s %s %s", err.Error(), status, remedy, cli.RecoveryCommand(ctx, retry, nil))
}

func realizationError(ctx context.Context, err error, invocation cli.Invocation) error {
	command := invocation.Command
	var usage *cli.Error
	if errors.As(err, &usage) && (usage.Code == "usage" || usage.Code == "setup_cancelled" || usage.Code == "not_implemented" || usage.Code == adapter.CodeUnsupportedAdapterCapability || usage.Code == "realization_conflict" || usage.Code == "realization_failed") {
		return usage
	}
	if duplicate := duplicateConfigRefusal(ctx, err, command, "Nothing was written."); duplicate != nil {
		return duplicate
	}
	if local := dependency.LocalCLIError(err); local != nil {
		return local
	}
	var tesslTarget *realize.TesslOwnedTargetError
	if errors.As(err, &tesslTarget) {
		return &cli.Error{ExitCode: cli.ExitConflict, Code: "tessl_owned_target", Message: err.Error(), Cause: err}
	}
	var gitMetadata *realize.GitMetadataError
	gitActionable := errors.As(err, &gitMetadata)
	if transaction := dependency.StateTransactionCLIError(err); transaction != nil {
		transaction.Actionable = transaction.Actionable || gitActionable
		return transaction
	}
	var changes *realize.ChangesError
	if errors.As(err, &changes) {
		retry := cli.RecoveryCommand(ctx, cli.CommandRealize, invocationAgents(invocation))
		return &cli.Error{ExitCode: cli.ExitChanges, Code: "realization_changes", TextMessage: diagnostic.AdviceText(err) + "\nRun " + retry + ".", Message: err.Error() + "; run " + retry, Actionable: true, Cause: err}
	}
	var capability *adapter.UnsupportedError
	if errors.As(err, &capability) {
		return capabilityError(ctx, capability, command, invocationAgents(invocation), command == cli.CommandRealize || command == cli.CommandCheck)
	}
	var compatibility *manifest.CompatibilityError
	if errors.As(err, &compatibility) {
		return cli.NewActionableError(cli.Error{ExitCode: cli.ExitConflict, Code: "incompatible_package",
			Field: compatibility.Field, Message: err.Error(), Remedy: compatibility.Remedy, Cause: err})
	}
	var graphConflict *preserve.GraphError
	if errors.As(err, &graphConflict) {
		conflict := cli.Error{ExitCode: cli.ExitConflict, Code: "realization_conflict", Message: err.Error(), Cause: err}
		text := diagnostic.AdviceText(err)
		if text == "" {
			text = diagnostic.Escape(err.Error())
		}
		lines := []string{text}
		var unresolved, invalid, otherConflict bool
		for _, diagnostic := range graphConflict.Diagnostics {
			switch {
			case diagnostic.Line != 0 && diagnostic.Code == preserve.CodeUnresolvedInclude:
				unresolved = true
			case diagnostic.Line != 0 && diagnostic.Code == preserve.CodeInvalidInclude:
				invalid = true
			default:
				// Other codes and file-level findings also need repair.
				otherConflict = true
			}
		}
		if unresolved {
			lines = append(lines, "create the missing file or any missing directories in its path, or correct or remove the unresolved import")
		}
		if invalid {
			lines = append(lines, "point the invalid import at a regular file inside the project or remove it")
		}
		if unresolved || invalid {
			if otherConflict {
				lines = append(lines, "resolve the conflicting managed content")
			}
			if command == cli.CommandRealize || command == cli.CommandUninstall {
				lines[len(lines)-1] += ", then retry your original command"
			}
			lines[len(lines)-1] += ", then run `" + cli.ProjectCommand(cli.RecoveryProject(ctx, ""), "acr", "check") + "`"
			conflict.Actionable = true
		}
		conflict.TextMessage = strings.Join(lines, "\n")
		lines[0] = err.Error()
		conflict.Message = strings.Join(lines, "; ")
		return &conflict
	}
	var engineConflict *realize.ConflictError
	var preserveConflict *preserve.ConflictError
	var malformed *adapter.MalformedOutputError
	var duplicate *adapter.DuplicateEntryError
	var native *adapter.NativeValidationError
	var mixed *MixedAdapterTargetError
	var fileConflict *realize.FileTransactionConflictError
	if errors.As(err, &engineConflict) || errors.As(err, &preserveConflict) || errors.As(err, &malformed) || errors.As(err, &duplicate) || errors.As(err, &native) || errors.As(err, &mixed) || errors.As(err, &fileConflict) {
		// A preservation refusal with its own remedy needs no generic recovery line.
		actionable := (engineConflict != nil || preserveConflict != nil) && diagnostic.AdviceText(err) != ""
		return &cli.Error{ExitCode: cli.ExitConflict, Code: "realization_conflict", Message: err.Error(), Cause: err, Actionable: actionable}
	}
	failure := &cli.Error{ExitCode: cli.ExitOperational, Code: "realization_failed", Message: err.Error(), Cause: err}
	failure.TextMessage = diagnostic.AdviceText(err)
	failure.Actionable = gitActionable || command == cli.CommandPrepareExclusion && failure.TextMessage != ""
	return failure
}
