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
		err = validateInstallSource(invocation.Source, invocation.RequestedVersion)
	}
	if err != nil {
		return dependencyError(err)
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
			return cli.Result{}, dependencyError(err)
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
		project := cli.RecoveryProject(ctx, invocation.ProjectDirectory)
		list, err := loadDependencyList(project)
		if err != nil {
			return cli.Result{}, dependencyError(err)
		}
		var notices []cli.Notice
		for _, status := range list.rows {
			if invocation.Output == cli.OutputJSON && status.LocalAuthorization != "" {
				notices = append(notices, cli.Notice{Code: cli.CodeLocalDependency, Message: status.LocalAuthorization, TextMessage: status.localAuthorizationText})
			}
		}
		value := map[string]any{"dependencies": list.rows}
		if list.recovery != "" {
			value["recovery"] = list.recovery
		}
		return cli.Result{Message: list.message(project), Value: value, Notices: notices}, nil
	case cli.CommandOutdated:
		project := cli.RecoveryProject(ctx, invocation.ProjectDirectory)
		report, err := application.service.OutdatedReport(ctx, invocation.ProjectDirectory)
		if err != nil {
			return cli.Result{}, dependencyError(err)
		}
		value := map[string]any{"outdated": report.Dependencies}
		if report.recovery != "" {
			value["recovery"] = report.recovery
		}
		return cli.Result{Message: outdatedMessage(report, project), Value: value}, nil
	case cli.CommandUpdate:
		result, err := application.service.Update(ctx, invocation.ProjectDirectory, invocation.Source, invocation.DryRun)
		if err != nil {
			return cli.Result{}, dependencyError(err)
		}
		// Without a write or an apply, no later claim checks the journal.
		if !invocation.DryRun && !result.Changed && (invocation.LockOnly || len(result.proposed.Project.Agents) == 0) {
			root, err := openStateRoot(invocation.ProjectDirectory)
			if err != nil {
				return cli.Result{}, dependencyError(err)
			}
			defer root.Close()
			images, committed, err := realize.RootRecoveryBeforeImages(root, ProjectFilename, LockFilename)
			if err != nil {
				return cli.Result{}, dependencyError(err)
			}
			if committed != nil {
				return cli.Result{}, dependencyError(committed)
			}
			if len(images) != 0 {
				return cli.Result{}, cli.NewActionableError(cli.Error{ExitCode: cli.ExitOperational, Code: cli.CodePendingTransaction,
					Message: "A pending transaction may restore dependency state. Run 'acr realize' in the owning project before retrying update."})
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
			return cli.Result{}, dependencyError(err)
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

func dependencyError(err error) error {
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
	if notDeclared := NotDeclaredCLIError(err); notDeclared != nil {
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
func NotDeclaredCLIError(err error) *cli.Error {
	var notDeclared *NotDeclaredError
	if !errors.As(err, &notDeclared) {
		return nil
	}
	return &cli.Error{ExitCode: cli.ExitUsage, Code: cli.CodeDependencyNotDeclared, TextMessage: diagnostic.AdviceText(err), Message: diagnostic.Escape(err.Error()), Cause: err}
}

func (item *OutdatedDependency) describeResume(project string) {
	item.ResumeCommand = cli.ProjectCommand(project, "acr", "resume", item.Source)
	headline := item.status.description()
	newer := cli.DiagnosticToken(item.LatestTag) + " is newer than the barrier."
	advice := "Review it, then run " + item.ResumeCommand + " to resume latest."
	item.Notice = headline + ". " + newer + " " + advice
	item.noticeText = headline + ". " + newer + "\n" + advice
}

func outdatedMessage(report OutdatedReport, project string) string {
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
			if report.recovery == "" {
				row += "\nRun " + cli.ProjectCommand(project, "acr", "update", item.Source)
			}
			rows = append(rows, row)
		case OutdatedHeld, OutdatedBeyondBarrier:
			row := item.status.description() + "."
			if item.Status == OutdatedBeyondBarrier {
				row += " " + diagnostic.Escape(item.LatestTag) + " is available."
				if item.ResumeCommand != "" {
					row += "\nRun " + item.ResumeCommand
				}
			} else {
				if item.Hold != nil && (item.LatestTag == item.Hold.Rejected || tagProvenNotNewer(item.LatestTag, item.Hold.Rejected)) {
					row += " No newer release is available."
				} else {
					row += " The rollback hold still applies."
				}
				if item.status.Locked == nil && report.recovery == "" {
					row += " " + item.status.lockRemedy(project)
				}
			}
			rows = append(rows, row)
		case OutdatedLocal:
			local = append(local, item.status.listRow(project, report.recovery == ""))
		case OutdatedVendored:
			row := item.status.listRow(project, report.recovery == "")
			if report.recovery == "" {
				row += "\nTo track an upstream release, map this vendored package to its published repository with acr migrate tessl --map."
			}
			vendored = append(vendored, row)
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
	if report.recovery != "" {
		message += "\n" + report.recovery
	}
	return message
}

// RealizeFollowUp ends the message of a command that wrote dependency state
// without realizing it.
const RealizeFollowUp = ".\nRun 'acr realize' to materialize locked artifacts."

func changeMessage(invocation cli.Invocation, result ChangeResult) string {
	message := "Dependency state is already current"
	if result.Changed {
		message = fmt.Sprintf("Dependency state updated in %s and %s", ProjectFilename, LockFilename)
		if invocation.DryRun {
			message = fmt.Sprintf("%s would update dependency state.\nRerun without --dry-run to write %s and %s", invocation.Command, ProjectFilename, LockFilename)
		}
	}
	if !invocation.DryRun && (invocation.LockOnly || invocation.Command == cli.CommandResume && result.Changed) {
		message += RealizeFollowUp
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

func (list dependencyList) message(project string) string {
	if len(list.rows) == 0 {
		return "No dependencies declared."
	}
	rows := make([]string, 0, len(list.rows))
	for _, status := range list.rows {
		rows = append(rows, status.listRow(project, list.recovery == ""))
	}
	if list.recovery != "" {
		rows = append(rows, list.recovery)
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
	installed := status.installed()
	if d.Requested == "vendored" {
		if status.Locked == nil {
			return row + "vendored (not locked)"
		}
		return row + "vendored " + installed + " " + diagnostic.Escape(status.Locked.ContentHash)
	}
	if status.Locked == nil {
		installed = "(" + installed + ")"
	}
	row += installed
	switch {
	case d.Requested == RequestedLocal:
		row += " from " + diagnostic.Escape(d.Path)
		authorization := "authorized on this machine"
		if status.localAuthErr != nil {
			authorization = "not authorized on this machine"
		}
		row += " (" + authorization + "). Keep this machine-specific entry in " + ProjectFilename + " and " + LockFilename + " out of commits."
		if status.localAuthErr != nil {
			detail := diagnostic.AdviceText(status.localAuthErr)
			if detail == "" {
				detail = diagnostic.Escape(status.localAuthErr.Error())
			}
			row += "\n" + detail
		}
		return row
	case d.Hold != nil:
		if status.Locked == nil || !lockMatchesReference(*status.Locked, d.Hold.Pin) {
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

func (status DependencyStatus) listRow(project string, includeRemedy bool) string {
	row := status.description()
	if includeRemedy && status.Locked == nil && status.localAuthErr == nil {
		row += " " + status.lockRemedy(project)
	}
	return row
}

func (status DependencyStatus) lockRemedy(project string) string {
	d := status.Declaration
	if strings.HasPrefix(d.Source, "tessl:") {
		return "Restore the reviewed lock or accept new content with " + cli.ProjectCommand(project, "acr", "install", d.Source+"@"+d.Requested)
	}
	command := cli.ProjectCommand(project, "acr", "install")
	if d.Requested == "vendored" {
		return "Restore the reviewed vendored tree and lock, or rebuild the lock from the complete tree with " + command
	}
	return "Run " + command
}

// Even a targeted update or resume resolves the rest of the project.
func describeDependencies(project string, state State) dependencyList {
	list := dependencyList{rows: make([]DependencyStatus, len(state.Project.Dependencies))}
	policy, _ := freshness.Resolve(state.Project.Freshness, "", false)
	var paths, removals, pins, advice []string
	var held, storeUnavailable bool
	for i, d := range state.Project.Dependencies {
		row := &list.rows[i]
		row.Declaration, row.Locked = d, lockFor(state, d.Source)
		if row.Locked == nil && strings.HasPrefix(d.Source, "tessl:") && (d.Hold != nil || d.Requested != "latest" || policy != freshness.PolicyInstall) {
			held = held || d.Hold != nil
			pins = append(pins, d.Source+"@"+d.Requested)
		}
		if d.Requested != RequestedLocal {
			continue
		}
		_, row.localAuthErr = authorizeLocal(project, d)
		var local *LocalSourceError
		if errors.As(row.localAuthErr, &local) {
			if local.cause == nil {
				storeUnavailable = true
			} else {
				row.localAuthErr = &LocalSourceError{Code: local.Code, Err: local.cause}
				if _, err := localRoot(project, d.Path); err != nil {
					removals = append(removals, d.Source)
				} else {
					paths = append(paths, localInstallArgument(d.Path))
				}
			}
		}
		row.LocalAuthorization, row.localAuthorizationText = localNotice(d, row.Locked != nil, row.localAuthErr)
	}

	if len(pins) > 0 {
		advice = append(advice, "Restore the reviewed lock ("+LockFilename+") first to preserve pins and holds for "+strings.Join(pins, ", ")+".")
	}
	if storeUnavailable {
		advice = append(advice, "Restore access to the machine authorization store.")
	}
	if len(removals) > 0 {
		advice = append(advice, "Restore the local directory for each missing source, or remove its declaration with the corresponding command.")
		for i, source := range removals {
			args := []string{source}
			if i < len(removals)-1 || len(paths) > 0 || len(pins) > 0 {
				args = append(args, "--lock-only")
			}
			advice = append(advice, cli.ProjectCommand(project, append([]string{"acr", "uninstall"}, args...)...))
		}
	}
	if held || storeUnavailable || len(removals) > 0 {
		list.recovery = strings.Join(append(advice, "Then recheck with "+cli.ProjectCommand(project, "acr", "list")), "\n")
		return list
	}
	if len(paths) > 0 {
		advice = append(advice, "Before installing, verify each local manifest name matches the owner/package in its declared source. Restore the correct checkout or correct mismatches first.")
	}
	for i, path := range paths {
		args := []string{path}
		if i < len(paths)-1 || len(pins) > 0 {
			args = append(args, "--lock-only")
		}
		advice = append(advice, cli.ProjectCommand(project, append([]string{"acr", "install"}, args...)...))
	}
	if len(pins) == 1 {
		advice = append(advice, "If you cannot restore the lock, an explicit install accepts new content from Tessl.", cli.ProjectCommand(project, "acr", "install", pins[0]))
	} else if len(pins) > 1 {
		advice = append(advice, "An explicit install accepts new content from Tessl. Set aside the declarations missing Tessl pins, then restore and explicitly install them one at a time with their requested versions and settings.")
	}
	list.recovery = strings.Join(advice, "\n")
	return list
}
