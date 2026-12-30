package dependency

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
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
		ctx = result.PreviewContext(ctx)
		for _, locked := range result.Dependencies {
			if locked.Kind == ResolutionLocal {
				message, text := LocalNotice(ctx, invocation.ProjectDirectory, Declaration{Source: locked.Source, Requested: RequestedLocal, Path: locked.Path})
				notices = append(notices, cli.Notice{Code: cli.CodeLocalDependency, Message: message, TextMessage: text})
			}
		}
		return cli.Result{Message: changeMessage(ctx, invocation, result), Value: result, Notices: notices}, nil
	case cli.CommandList, cli.CommandOutdated:
		project := cli.RecoveryProject(ctx, invocation.ProjectDirectory)
		list, err := loadDependencyList(project)
		if err != nil {
			return cli.Result{}, dependencyError(err, invocation.ProjectDirectory)
		}
		var notices []cli.Notice
		if list.recovery != "" {
			if invocation.Output != cli.OutputJSON {
				return cli.Result{Message: list.recovery}, nil
			}
			notices = append(notices, cli.Notice{Code: cli.CodeDependencyNeedsAttention, Message: list.recovery, JSONOnly: true})
		}
		if invocation.Command == cli.CommandOutdated {
			report, err := application.service.outdatedReport(ctx, project, list)
			if err != nil {
				return cli.Result{Notices: notices}, dependencyError(err, project)
			}
			return cli.Result{Message: outdatedMessage(report, project), Value: map[string]any{"outdated": report.Dependencies}, Notices: notices}, nil
		}
		for _, status := range list.rows {
			if invocation.Output == cli.OutputJSON && status.LocalAuthorization != "" {
				notices = append(notices, cli.Notice{Code: cli.CodeLocalDependency, Message: status.LocalAuthorization, TextMessage: status.localAuthorizationText})
			}
		}
		return cli.Result{Message: list.message(), Value: map[string]any{"dependencies": list.rows}, Notices: notices}, nil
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
					Message: "A pending transaction may restore dependency state. Run '" + cli.ProjectCommand(invocation.ProjectDirectory, "acr", "realize") + "' in the owning project before retrying update."})
			}
		}
		notices := dependencyNotices(result, invocation.DryRun)
		if preflight.sharingNotice.Code != "" {
			notices = append(notices, preflight.sharingNotice)
		}
		return cli.Result{Message: changeMessage(ctx, invocation, result), Value: result, Notices: notices}, nil
	case cli.CommandResume:
		result, err := application.service.Resume(ctx, invocation.ProjectDirectory, invocation.Source, invocation.DryRun)
		if err != nil {
			return cli.Result{}, dependencyError(err, invocation.ProjectDirectory)
		}
		return cli.Result{Message: changeMessage(ctx, invocation, result), Value: result, Notices: dependencyNotices(result, invocation.DryRun)}, nil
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
		actionable = busy.Actionable()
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
	return cli.Error{ExitCode: cli.ExitUsage, Code: cli.CodeDependencyNotDeclared, Cause: err, Actionable: true}.WithMessage("dependency %s is not declared\nrun '%s' to see the declared dependencies", notDeclared.Source, cli.ProjectCommand(projectDirectory, "acr", "list"))
}

func (item *OutdatedDependency) describeResume(project string) {
	item.ResumeCommand = cli.ProjectCommand(project, "acr", "resume", item.Source)
	headline := item.status.description()
	newer := cli.DiagnosticToken(item.LatestTag) + " is newer than the barrier."
	advice := "Review it, then run " + item.ResumeCommand + " to resume latest."
	item.Notice = headline + ". " + newer + " " + advice
	item.noticeText = headline + ". " + newer + "\n" + advice
}

// ActionCommand names the action for an actionable row in a healthy project.
func (item OutdatedDependency) ActionCommand(project string) string {
	if item.Status == OutdatedUpdate {
		return cli.ProjectCommand(project, "acr", "update", item.Source)
	}
	return item.ResumeCommand
}

func outdatedMessage(report OutdatedReport, project string) string {
	if report.Recovery != "" {
		return report.Recovery
	}
	actionable := 0
	var vendored, local, rows []string
	for _, item := range report.Dependencies {
		if item.Actionable() {
			actionable++
		}
		switch item.Status {
		case OutdatedUpdate:
			current, latest := item.status.installed(), diagnostic.Escape(item.LatestTag)
			if latest == "" {
				latest = diagnostic.Escape(item.LatestCommit)
			}
			if item.CurrentTag != "" && item.CurrentTag == item.LatestTag {
				if item.CurrentCommit != item.LatestCommit {
					current += " (" + diagnostic.Escape(item.CurrentCommit) + ")"
					latest += " (" + diagnostic.Escape(item.LatestCommit) + ")"
				} else {
					latest += " (republished release)"
				}
			}
			row := fmt.Sprintf("%s %s -> %s", diagnostic.Escape(item.Source), current, latest)
			row += "\nRun " + item.ActionCommand(project)
			rows = append(rows, row)
		case OutdatedHeld, OutdatedBeyondBarrier:
			row := item.status.description() + "."
			if item.Status == OutdatedBeyondBarrier {
				row += " " + diagnostic.Escape(item.LatestTag) + " is available."
				if item.ResumeCommand != "" {
					row += "\nRun " + item.ResumeCommand
				}
			} else if item.Hold != nil && (item.LatestTag == item.Hold.Rejected || tagProvenNotNewer(item.LatestTag, item.Hold.Rejected)) {
				row += " No newer release is available."
			} else {
				row += " The rollback hold still applies."
			}
			rows = append(rows, row)
		case OutdatedLocal:
			local = append(local, item.status.description())
		case OutdatedVendored:
			vendored = append(vendored, item.status.description()+"\nTo track an upstream release, map this vendored package to its published repository with acr migrate tessl --map.")
		}
	}
	message := "All dependencies tracking 'latest' are current."
	switch {
	case actionable == 1:
		message = "1 dependency tracking 'latest' is outdated."
	case actionable > 1:
		message = fmt.Sprintf("%d dependencies tracking 'latest' are outdated.", actionable)
	case len(rows) != 0:
		message = strings.Join(rows, "\n")
	case report.Declared == 0:
		message = "No dependencies declared.\nNothing to check."
	case report.LatestTracked == 0 && len(local) != 0:
		message = "No dependencies track 'latest'."
	case report.LatestTracked == 0:
		message = "No dependencies track 'latest'.\nEvery declaration is pinned or vendored."
	}
	if actionable > 0 {
		message += "\n" + strings.Join(rows, "\n")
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
func RealizeFollowUp(project string) string {
	return ".\nRun `" + cli.ProjectCommand(project, "acr", "realize") + "` to materialize locked artifacts."
}

func changeMessage(ctx context.Context, invocation cli.Invocation, result ChangeResult) string {
	if invocation.Command == cli.CommandResume && !result.Changed {
		identity := diagnostic.Escape(invocation.Source)
		if index, ok := findLock(result.Dependencies, invocation.Source); ok {
			identity += "@" + diagnostic.Escape(result.Dependencies[index].Reference())
		}
		return fmt.Sprintf("%s already tracks latest. No rollback hold, nothing to resume.", identity)
	}
	if invocation.Command == cli.CommandUpdate && invocation.DryRun && result.Changed {
		result.Versions = slices.Clone(result.Versions)
		slices.SortStableFunc(result.Versions, func(a, b VersionChange) int {
			if a.Changed == b.Changed {
				return 0
			}
			if a.Changed {
				return -1
			}
			return 1
		})
		if details := result.Details(true); details != "" {
			return details + "\nNothing written. Rerun without --dry-run to apply."
		}
	}
	message := "Dependency state is already current"
	if result.Changed {
		message = fmt.Sprintf("Dependency state updated in %s and %s", ProjectFilename, LockFilename)
		if invocation.DryRun {
			message = fmt.Sprintf("%s would update dependency state.\nRerun without --dry-run to write %s and %s", invocation.Command, ProjectFilename, LockFilename)
		}
	}
	if !invocation.DryRun && (invocation.LockOnly || invocation.Command == cli.CommandResume && result.Changed) {
		project := cli.RecoveryProject(ctx, invocation.ProjectDirectory)
		message += lockFollowUp(project, result.proposed)
	} else {
		message += "."
	}
	if invocation.Command == cli.CommandInstall && invocation.Source != "" && result.proposed != nil {
		message = result.installReceipt(invocation) + "\n" + message
		// The receipt already describes this source's hold. Keep any sibling holds.
		if index := slices.Index(result.Held, invocation.Source); index >= 0 {
			result.Held = slices.Delete(slices.Clone(result.Held), index, index+1)
		}
	}
	if details := result.Details(invocation.DryRun); details != "" {
		message += "\n" + details
	}
	return message
}

func (result ChangeResult) installReceipt(invocation cli.Invocation) string {
	state := result.proposed
	index, found := findDeclaration(state.Project.Dependencies, invocation.Source)
	if !found {
		return ""
	}
	status := DependencyStatus{Declaration: state.Project.Dependencies[index], Locked: lockFor(*state, invocation.Source)}
	var identity string
	if status.Declaration.Requested == RequestedLocal {
		identity = diagnostic.Escape(invocation.Source) + " " + status.installed() + " from " + diagnostic.Escape(status.Declaration.Path)
	} else {
		identity = status.description()
	}
	switch {
	case !result.Changed && (invocation.LockOnly || invocation.DryRun):
		return "Already locked " + identity + "."
	case !result.Changed:
		return "Already installed " + identity + "."
	case invocation.DryRun && invocation.LockOnly:
		return "Would lock " + identity + "."
	case invocation.DryRun:
		return "Would install " + identity + "."
	case invocation.LockOnly:
		return "Locked " + identity + "."
	default:
		return "Installed " + identity + "."
	}
}

func lockFollowUp(project string, state *State) string {
	if state == nil {
		return RealizeFollowUp(project)
	}
	for _, declaration := range state.Project.Dependencies {
		if declaration.Requested != RequestedLocal {
			continue
		}
		_, err := authorizeLocal(project, declaration)
		var local *LocalSourceError
		if errors.As(err, &local) && local.Code == cli.CodeLocalSourceUnauthorized && !local.storeUnavailable {
			return ".\nRun `" + declaration.authorizeCommand(project) + "` to authorize and refresh this directory."
		}
	}
	if len(state.Lock.Dependencies) < len(state.Project.Dependencies) {
		return ".\nRun `" + cli.ProjectCommand(project, "acr", "install") + "` to finish resolving dependencies."
	}
	return RealizeFollowUp(project)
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

func (list dependencyList) message() string {
	if list.recovery != "" {
		return list.recovery
	}
	if len(list.rows) == 0 {
		return "No dependencies declared."
	}
	rows := make([]string, 0, len(list.rows))
	for _, status := range list.rows {
		rows = append(rows, status.description())
	}
	return strings.Join(rows, "\n")
}

func (status DependencyStatus) installed() string {
	locked := status.Locked
	switch {
	case locked == nil:
		return "not locked"
	case locked.Kind == ResolutionLocal:
		return diagnostic.Escape(locked.PackageVersion)
	case locked.Kind == ResolutionCommit && locked.PackageVersion != "":
		return fmt.Sprintf("%s (commit %s)", diagnostic.Escape(locked.PackageVersion), diagnostic.Escape(locked.Commit))
	default:
		return diagnostic.Escape(locked.Reference())
	}
}

func (status DependencyStatus) description() string {
	d := status.Declaration
	row := diagnostic.Escape(d.Source) + " "
	if d.Requested == "vendored" {
		return row + "vendored " + status.installed() + " " + diagnostic.Escape(status.Locked.ContentHash)
	}
	row += status.installed()
	switch {
	case d.Requested == RequestedLocal:
		row += " from " + diagnostic.Escape(d.Path)
		return row + " (authorized on this machine). Keep this machine-specific entry in " + ProjectFilename + " and " + LockFilename + " out of commits."
	case d.Hold != nil:
		if !lockMatchesReference(*status.Locked, d.Hold.Pin) {
			return row + " (requested hold at " + diagnostic.Escape(d.Hold.Pin) + " after rolling back " + diagnostic.Escape(d.Hold.Rejected) + ")"
		}
		return row + " (held after rolling back " + diagnostic.Escape(d.Hold.Rejected) + ")"
	case d.Requested == "latest":
		return row + " (tracks latest)"
	case status.Locked != nil && status.Locked.Reference() == d.Requested:
		return row + " (pinned)"
	default:
		return row + " (pinned to " + diagnostic.Escape(d.Requested) + ")"
	}
}

// UnavailableLocalDirectories identifies local prerequisites alongside a failed download.
func UnavailableLocalDirectories(project string, declarations Project) string {
	var missing []string
	for _, d := range declarations.Dependencies {
		if d.Requested == RequestedLocal {
			if _, err := localRoot(project, d.Path); err != nil {
				missing = append(missing, diagnostic.Escape(d.Source)+": local directory "+cli.DiagnosticToken(d.Path)+" is unavailable.")
			}
		}
	}
	return strings.Join(missing, "\n")
}

// RecoveryAdvice reports the repairs required before acting on the project.
func RecoveryAdvice(project string, state State) string {
	return describeDependencies(project, state).recovery
}

func describeDependencies(project string, state State) dependencyList {
	list := dependencyList{rows: make([]DependencyStatus, 0, len(state.Project.Dependencies))}
	var problems []string
	var latest bool
	for _, d := range state.Project.Dependencies {
		row := DependencyStatus{Declaration: d, Locked: lockFor(state, d.Source)}
		row.Problem = row.problem(project)
		if row.Locked == nil && row.Problem != "not locked" {
			row.Problem = "not locked. " + row.Problem
		}
		if row.Problem != "" {
			problems = append(problems, diagnostic.Escape(d.Source)+": "+row.Problem)
		}
		latest = latest || d.Requested == "latest" && d.Hold == nil && !strings.HasPrefix(d.Source, "tessl:")
		list.rows = append(list.rows, row)
	}
	if len(problems) > 0 {
		line := "To repair, run " + cli.ProjectCommand(project, "acr", "install")
		if latest {
			line = "This also updates packages tracking latest. " + line
		}
		list.recovery = strings.Join(append(problems, line), "\n")
	}
	return list
}

func (status *DependencyStatus) problem(project string) string {
	d := status.Declaration
	if d.Requested == RequestedLocal {
		root, err := authorizeLocal(project, d)
		var local *LocalSourceError
		if err != nil && !(errors.As(err, &local) && local.storeUnavailable) {
			err = fmt.Errorf("local directory %q is not authorized on this machine", d.Path)
			if _, pathErr := localRoot(project, d.Path); pathErr != nil {
				err = fmt.Errorf("local directory %q is missing or inaccessible", d.Path)
			}
		}
		status.LocalAuthorization, status.localAuthorizationText = localNotice(d, status.Locked != nil, err)
		if err != nil {
			if local != nil && local.storeUnavailable {
				return "local authorization store is unavailable"
			}
			return err.Error()
		}
		if status.Locked != nil {
			_, actual, cleanup, err := snapshotLocal(root)
			if err != nil {
				return "local files could not be read or validated"
			}
			if err := cleanup(); err != nil {
				return diagnostic.Escape(err.Error())
			}
			if !status.Locked.matchesLocalContent(actual) {
				return "local files changed"
			}
		}
	}
	if status.Locked == nil {
		return "not locked"
	}
	switch status.Locked.Kind {
	case ResolutionVendor:
		if _, _, err := materializeVendor(project, *status.Locked); err != nil {
			return "vendored content is missing or differs from the lock"
		}
	case ResolutionRelease, ResolutionCommit, ResolutionVersion, ResolutionLocal:
	default:
		return "unrecognized lock kind " + cli.DiagnosticToken(string(status.Locked.Kind))
	}
	return ""
}
