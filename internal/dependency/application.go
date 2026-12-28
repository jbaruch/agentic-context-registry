package dependency

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/commandline"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Application wires issue #5 dependency commands to the CLI boundary.
type Application struct {
	preflight InstallPreflight
	service   *Service
	fallback  cli.Application
}

// NewApplication constructs the dependency application with production
// fallbacks for commands owned by later implementation issues.
func NewApplication(github GitHub) *Application {
	return &Application{service: NewService(NewResolver(github)), fallback: cli.UnavailableApplication{}}
}

// NewApplicationWithPreflight checks capabilities before install or update commits state.
func NewApplicationWithPreflight(github GitHub, check InstallPreflight) *Application {
	app := NewApplication(github)
	app.preflight = check
	return app
}

// ValidateInstallSource checks explicit install notation before first-install
// setup, using the same validation and CLI diagnostics as the dependency commands.
func ValidateInstallSource(invocation cli.Invocation) error {
	var err error
	if invocation.LocalPath != "" {
		err = validateLocalPath(RequestedLocal, invocation.LocalPath)
	} else {
		err = validateInstallSource(invocation.ProjectDirectory, invocation.Source, invocation.RequestedVersion)
	}
	if err != nil {
		return dependencyError(err, invocation.ProjectDirectory)
	}
	return nil
}

// Execute dispatches dependency-state commands and preserves the shared CLI contract.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (output cli.Result, executeErr error) {
	preflight := installPreflight{check: application.preflight, preview: invocation.DryRun}
	if preflight.check != nil && !invocation.LockOnly && (invocation.Command == cli.CommandInstall || invocation.Command == cli.CommandUpdate) {
		preflight.command = invocation.Command
		defer func() {
			executeErr = WithPackageCleanup(executeErr, preflight.release())
		}()
		preflight.packages = make(map[manifestKey]adapter.Package)
		ctx = context.WithValue(ctx, installPreflightKey{}, &preflight)
	}
	switch invocation.Command {
	case cli.CommandInstall:
		var result ChangeResult
		var err error
		if invocation.LocalPath != "" {
			result, err = application.service.installLocal(ctx, invocation.ProjectDirectory, invocation.LocalPath, invocation.DryRun, &invocation)
		} else if invocation.Reconcile {
			result, err = application.service.reconcile(ctx, invocation.ProjectDirectory, invocation.DryRun, &invocation, resolveSelection{}, nil)
		} else {
			choice := DowngradeUnset
			if !invocation.IfMissing {
				var choiceErr error
				choice, choiceErr = downgradeChoice(invocation.Downgrade)
				if choiceErr != nil {
					return cli.Result{}, choiceErr
				}
			}
			result, err = application.service.install(ctx, invocation.ProjectDirectory, invocation.Source, invocation.RequestedVersion, choice, invocation.DryRun, invocation.IfMissing, &invocation)
		}
		if err != nil {
			var commandErr *cli.Error
			if errors.As(err, &commandErr) {
				return cli.Result{}, commandErr
			}
			return cli.Result{}, dependencyError(err, invocation.ProjectDirectory)
		}
		notices := dependencyNotices(result, invocation.DryRun)
		if preflight.sharingNotice.Code != "" {
			notices = append(notices, preflight.sharingNotice)
		}
		for _, locked := range result.Dependencies {
			if locked.Kind == ResolutionLocal {
				message, text := LocalNotice(invocation.ProjectDirectory, Declaration{Source: locked.Source, Requested: RequestedLocal, Path: locked.Path})
				if invocation.DryRun && invocation.LocalPath != "" {
					prefix := "Would authorize local directory %s on this machine. "
					message, text = fmt.Sprintf(prefix, invocation.LocalPath)+message, fmt.Sprintf(prefix, diagnostic.Escape(invocation.LocalPath))+text
				}
				notices = append(notices, cli.Notice{Code: cli.CodeLocalDependency, Message: message, TextMessage: text})
			}
		}
		return cli.Result{Message: changeMessage(invocation, result), Value: result, Notices: notices}, nil
	case cli.CommandList:
		statuses, err := application.service.List(invocation.ProjectDirectory)
		if err != nil {
			return cli.Result{}, dependencyError(err, invocation.ProjectDirectory)
		}
		var notices []cli.Notice
		for _, status := range statuses {
			if status.LocalAuthorization != "" {
				notices = append(notices, cli.Notice{Code: cli.CodeLocalDependency, Message: status.LocalAuthorization, TextMessage: status.localAuthorizationText})
			}
		}
		return cli.Result{Message: listMessage(statuses, invocation.ProjectDirectory), Value: map[string]any{"dependencies": statuses}, Notices: notices}, nil
	case cli.CommandOutdated:
		report, err := application.service.OutdatedReport(ctx, invocation.ProjectDirectory)
		if err != nil {
			return cli.Result{}, dependencyError(err, invocation.ProjectDirectory)
		}
		return cli.Result{Message: outdatedMessage(report, invocation.ProjectDirectory), Value: map[string]any{"outdated": report.Dependencies}}, nil
	case cli.CommandUpdate:
		result, err := application.service.Update(ctx, invocation.ProjectDirectory, invocation.Source, invocation.DryRun)
		if err != nil {
			return cli.Result{}, dependencyError(err, invocation.ProjectDirectory)
		}
		// Without a write or an apply, no later claim checks the journal.
		if !invocation.DryRun && !result.Changed && (invocation.LockOnly || len(result.proposed.Project.Agents) == 0) {
			root, err := openStateRoot(invocation.ProjectDirectory)
			if err != nil {
				return cli.Result{}, dependencyError(err, invocation.ProjectDirectory)
			}
			defer root.Close()
			images, committed, err := realize.RootRecoveryBeforeImages(root, ProjectFilename, LockFilename)
			if err != nil {
				return cli.Result{}, dependencyError(err, invocation.ProjectDirectory)
			}
			if committed != nil {
				return cli.Result{}, dependencyError(committed, invocation.ProjectDirectory)
			}
			if len(images) != 0 {
				return cli.Result{}, cli.NewActionableError(cli.Error{ExitCode: cli.ExitOperational, Code: cli.CodePendingTransaction,
					Message: "A pending transaction may restore dependency state. Run '" + commandline.Project(invocation.ProjectDirectory, nil, "realize") + "' in the owning project before retrying update."})
			}
		}
		notices := dependencyNotices(result, invocation.DryRun)
		if preflight.sharingNotice.Code != "" {
			notices = append(notices, preflight.sharingNotice)
		}
		return cli.Result{Message: changeMessage(invocation, result), Value: result, Notices: notices}, nil
	case cli.CommandResume:
		result, err := application.service.Resume(ctx, invocation.ProjectDirectory, invocation.Source, invocation.DryRun)
		if err != nil {
			return cli.Result{}, dependencyError(err, invocation.ProjectDirectory)
		}
		return cli.Result{Message: changeMessage(invocation, result), Value: result, Notices: dependencyNotices(result, invocation.DryRun)}, nil
	default:
		return application.fallback.Execute(ctx, invocation)
	}
}

func (project *Project) applyInstallPolicy(invocation *cli.Invocation) {
	if invocation == nil {
		return
	}
	policy, _ := freshness.Resolve(project.Freshness, string(invocation.Freshness), invocation.FreshnessExplicit)
	project.Freshness = string(policy)
}

func (project *Project) applyInstallSetup(setup *cli.InstallSetup) {
	project.Agents = slices.Sorted(slices.Values(setup.Agents))
	project.Freshness = setup.Freshness
	if setup.Track {
		project.EnableTrackedRealization()
	}
}

func dependencyNotices(change ChangeResult, dryRun bool) []cli.Notice {
	result := make([]cli.Notice, 0, len(change.Notices)+len(change.tesslPins))
	for i, notice := range change.Notices {
		result = append(result, cli.Notice{Code: cli.CodeDependencyHoldResumable, Message: notice, TextMessage: change.NoticeText(i)})
	}
	action := "Pinned"
	if dryRun {
		action = "Would pin"
	}
	for _, pin := range change.tesslPins {
		result = append(result, cli.Notice{Code: cli.CodeTesslSnapshotPin, Message: fmt.Sprintf(
			"%s the observed public Tessl snapshot for %s (%s). Tessl did not provide an authenticated content digest. ACR will refuse different content for this locked version.",
			action, cli.DiagnosticToken(pin.Source+"@"+pin.PackageVersion), pin.ContentHash)})
	}
	return result
}

func downgradeChoice(choice cli.DowngradeChoice) (DowngradeChoice, error) {
	switch choice {
	case cli.DowngradeUnset:
		return DowngradeUnset, nil
	case cli.DowngradeHold:
		return DowngradeHold, nil
	case cli.DowngradePin:
		return DowngradePin, nil
	default:
		return DowngradeUnset, cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("unsupported downgrade choice %q\nuse --hold or --pin", choice)
	}
}

func dependencyError(err error, projectDirectory string) error {
	if local := LocalCLIError(err); local != nil {
		return local
	}
	if transaction := StateTransactionCLIError(err); transaction != nil {
		return transaction
	}
	var commandErr *cli.Error
	if errors.As(err, &commandErr) {
		return commandErr
	}
	var compatibility *manifest.CompatibilityError
	if errors.As(err, &compatibility) {
		return cli.NewActionableError(cli.Error{ExitCode: cli.ExitConflict, Code: "incompatible_package",
			Field: compatibility.Field, Message: err.Error(), Remedy: compatibility.Remedy, Cause: err})
	}
	message := diagnostic.Escape(err.Error())
	var missingSkill *skillNotInPackageError
	if errors.As(err, &missingSkill) {
		return cli.NewActionableError(cli.Error{ExitCode: cli.ExitOperational, Code: "artifact_not_in_package", Message: message, Cause: err})
	}
	var vendorUsage *VendorUsageError
	if errors.As(err, &vendorUsage) {
		return &cli.Error{ExitCode: cli.ExitUsage, Code: "vendor_source_read_only", Message: message, Cause: err}
	}
	var downgrade *DowngradeRequiredError
	if errors.As(err, &downgrade) {
		return &cli.Error{ExitCode: cli.ExitUsage, Code: cli.CodeDowngradeChoiceRequired, Message: message, Cause: err}
	}
	if notDeclared := NotDeclaredCLIError(err, projectDirectory); notDeclared != nil {
		return notDeclared
	}
	// ParseSource refuses a source the caller typed on install, update, and
	// resume. That is usage. A SourceSchemeError is not this type: stored state
	// and an installed plugin manifest stay operational, and uninstall classifies
	// the argument at its own boundary. Guidance and the install local-directory
	// hint are appended by the runner.
	var invalid *invalidSourceError
	if errors.As(err, &invalid) {
		return &cli.Error{TextMessage: diagnostic.AdviceText(err), ExitCode: cli.ExitUsage, Code: "usage", Message: message, Cause: err}
	}
	return &cli.Error{ExitCode: cli.ExitOperational, Code: "dependency_operation_failed", TextMessage: diagnostic.AdviceText(err), Message: message, Cause: err}
}

// StateTransactionCLIError preserves typed refusals shared by setup and
// dependency state writers.
func StateTransactionCLIError(err error) *cli.Error {
	var pending *realize.PendingTransactionError
	var recovery *realize.RecoveryConflictError
	var unsupported *realize.UnsupportedJournalVersionError
	var busy *realize.TransactionBusyError
	var unavailable *realize.TransactionLockUnavailableError
	var code string
	var actionable bool
	switch {
	case errors.As(err, &pending):
		code = cli.CodePendingTransaction
		actionable = pending.Actionable()
	case errors.As(err, &recovery):
		code = cli.CodeRecoveryConflict
		actionable = recovery.Actionable()
	case errors.As(err, &unsupported):
		code = cli.CodeUnsupportedJournalVersion
	case errors.As(err, &busy):
		code = cli.CodeTransactionBusy
	case errors.As(err, &unavailable):
		code = cli.CodeTransactionLockUnavailable
	default:
		return nil
	}
	return &cli.Error{ExitCode: cli.ExitOperational, Code: code, Message: err.Error(), Cause: err, Actionable: actionable}
}

// NotDeclaredCLIError maps an undeclared SOURCE argument to the shared usage
// refusal, or returns nil when err reports something else. uninstall, resume,
// and update all refuse an undeclared source identically.
func NotDeclaredCLIError(err error, projectDirectory string) *cli.Error {
	var notDeclared *NotDeclaredError
	if !errors.As(err, &notDeclared) {
		return nil
	}
	return cli.Error{ExitCode: cli.ExitUsage, Code: cli.CodeDependencyNotDeclared, Cause: err, Actionable: true}.WithMessage("dependency %s is not declared\nrun '%s' to see the declared dependencies", notDeclared.Source, commandline.Project(projectDirectory, nil, "list"))
}

// outdatedMessage counts the rows an ordinary reconcile would act on and lists
// held rows and rollback barriers separately, because neither is an ordinary
// update. An operator who runs the command sees a standing hold; session start
// suppresses the row before it reaches this renderer.
//
// The headline never claims dependencies are current unless a latest lookup
// actually ran: an empty project and an all-pinned one both report zero
// updates, and "all current" there reads as a success the command never
// confirmed.
func outdatedMessage(report OutdatedReport, projectDirectory string) string {
	actionable := 0
	var held, barriers, vendored, local, updates []string
	for _, item := range report.Dependencies {
		if item.Actionable() {
			actionable++
		}
		switch item.Status {
		case OutdatedUpdate:
			if _, ok := npmPackageName(item.Source); ok || strings.HasPrefix(item.Source, "skills-sh:") || strings.HasPrefix(item.Source, "tessl:") {
				current, latest := item.CurrentTag, item.LatestTag
				if latest == "" {
					current, latest = item.CurrentCommit, item.LatestCommit
				}
				if current == "" {
					current = "not locked"
				}
				updates = append(updates, fmt.Sprintf("%s %s -> %s", item.Source, current, latest))
			}
		case OutdatedHeld:
			held = append(held, fmt.Sprintf("%s (pin %s, barrier %s)", item.Source, item.Hold.Pin, item.Hold.Rejected))
		case OutdatedBeyondBarrier:
			barriers = append(barriers, fmt.Sprintf("%s (barrier %s, candidate %s)\nrun '%s'", item.Source, item.Hold.Rejected, item.LatestTag, item.ResumeCommand))
		case OutdatedLocal:
			local = append(local, item.noticeText)
		case OutdatedVendored:
			vendored = append(vendored, fmt.Sprintf("%s (%s, %s)\nrun '%s'", item.Source, item.CurrentTag, item.CurrentContentHash, commandline.Project(projectDirectory, nil, "migrate", "tessl", "--map", "<ws>/<pkg>=github:owner/repo")))
		}
	}
	message := "All dependencies tracking 'latest' are current."
	switch {
	case actionable == 1:
		message = "1 dependency tracking 'latest' is outdated."
	case actionable > 1:
		message = fmt.Sprintf("%d dependencies tracking 'latest' are outdated.", actionable)
	case report.Declared == 0:
		message = "No dependencies declared.\nNothing to check."
	case report.LatestTracked == 0 && len(local) != 0:
		message = "No dependencies track 'latest'.\nLocal paths are not tracked upstream."
	case report.LatestTracked == 0:
		message = "No dependencies track 'latest'.\nEvery declaration is pinned or vendored."
	}
	if len(updates) != 0 {
		message += "\n" + strings.Join(updates, "\n")
	}
	if len(held) != 0 {
		message += "\nHeld behind a rollback barrier:\n" + strings.Join(held, "\n")
	}
	if len(barriers) != 0 {
		message += "\nBeyond a rollback barrier:\n" + strings.Join(barriers, "\n")
	}
	if len(local) != 0 {
		message += "\nLocal (not tracked upstream):\n" + strings.Join(local, "\n")
	}
	if len(vendored) != 0 {
		message += "\nVendored (not tracked upstream):\n" + strings.Join(vendored, "\n")
	}
	return message
}

// RealizeFollowUp ends the message of a command that wrote dependency state
// without realizing it.
func RealizeFollowUp(projectDirectory string) string {
	return ".\nRun '" + commandline.Project(projectDirectory, nil, "realize") + "' to materialize locked artifacts."
}

func changeMessage(invocation cli.Invocation, result ChangeResult) string {
	message := "Dependency state is already current"
	if result.Changed {
		message = fmt.Sprintf("Dependency state updated in %s and %s", ProjectFilename, LockFilename)
		if invocation.DryRun {
			message = fmt.Sprintf("%s would update dependency state.\nRerun without --dry-run to write %s and %s", invocation.Command, ProjectFilename, LockFilename)
		}
	}
	if !invocation.DryRun && (invocation.LockOnly || invocation.Command == cli.CommandResume && result.Changed) {
		message += RealizeFollowUp(invocation.ProjectDirectory)
	} else {
		message += "."
	}
	if details := result.Details(invocation.DryRun); details != "" {
		message += "\n" + details
	}
	return message
}

// Details reports versions and barriers independently of the dependency write status.
func (result ChangeResult) Details(dryRun bool) string {
	var lines []string
	for _, version := range result.Versions {
		lines = append(lines, version.String())
	}
	if len(result.Resumed) != 0 {
		if dryRun {
			lines = append(lines, fmt.Sprintf("Would resume latest for %s and retire its rollback barrier.", strings.Join(result.Resumed, ", ")))
		} else {
			lines = append(lines, fmt.Sprintf("Resumed latest for %s and retired its rollback barrier.", strings.Join(result.Resumed, ", ")))
		}
	}
	if len(result.Held) != 0 {
		lines = append(lines, fmt.Sprintf("Held behind a rollback barrier: %s.", strings.Join(result.Held, ", ")))
	}
	return strings.Join(lines, "\n")
}

// String renders the change as SOURCE OLD -> NEW, or as SOURCE VERSION
// unchanged when the lock row did not move.
func (version VersionChange) String() string {
	if !version.Changed {
		return fmt.Sprintf("%s %s unchanged", version.Source, version.To)
	}
	from := version.From
	if from == "" {
		from = "none"
	}
	return fmt.Sprintf("%s %s -> %s", version.Source, from, version.To)
}

func listMessage(statuses []DependencyStatus, projectDirectory string) string {
	if len(statuses) == 0 {
		return "No dependencies declared."
	}
	var builder strings.Builder
	for index, status := range statuses {
		if index != 0 {
			builder.WriteByte('\n')
		}
		builder.WriteString(status.Declaration.Source)
		builder.WriteByte('@')
		builder.WriteString(status.Declaration.Requested)
		if hold := status.Declaration.Hold; hold != nil {
			fmt.Fprintf(&builder, " [held %s, barrier %s]", hold.Pin, hold.Rejected)
		}
		if status.Locked == nil {
			builder.WriteString(" (not locked)\nrun '" + commandline.Project(projectDirectory, nil, "install") + "'")
			continue
		}
		builder.WriteString(" -> ")
		if status.Locked.Kind == ResolutionLocal {
			fmt.Fprintf(&builder, "local %s %s %s", status.Locked.Path, status.Locked.PackageVersion, status.Locked.ContentHash)
		} else if status.Locked.Kind == ResolutionVendor {
			fmt.Fprintf(&builder, "vendored %s %s", status.Locked.PackageVersion, status.Locked.ContentHash)
		} else if status.Locked.Kind == ResolutionVersion {
			builder.WriteString(status.Locked.PackageVersion)
		} else {
			builder.WriteString(status.Locked.Commit)
		}
	}
	return builder.String()
}
