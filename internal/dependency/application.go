package dependency

import (
	"context"
	"errors"
	"fmt"
	"maps"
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

// ValidateInstallSource checks explicit install notation before agent selection and
// setup, using the same validation and CLI diagnostics as the dependency commands.
func ValidateInstallSource(ctx context.Context, invocation cli.Invocation) error {
	var err error
	if invocation.LocalPath != "" {
		err = validateLocalPath(RequestedLocal, invocation.LocalPath)
	} else {
		err = validateInstallSource(cli.RecoveryProject(ctx, invocation.ProjectDirectory), invocation.Source, invocation.RequestedVersion)
	}
	if err != nil {
		return dependencyError(err)
	}
	return nil
}

// Execute dispatches dependency-state commands and preserves the shared CLI contract.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (output cli.Result, executeErr error) {
	invocation.ProjectDirectory = cli.RecoveryProject(ctx, invocation.ProjectDirectory)
	preflight := installPreflight{check: application.preflight, preview: invocation.DryRun}
	addingAgentsWithPackage := invocation.AddingInstallAgents && !invocation.Reconcile
	if preflight.check != nil && (!invocation.LockOnly || addingAgentsWithPackage) && (invocation.Command == cli.CommandInstall || invocation.Command == cli.CommandUpdate) {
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
			return cli.Result{}, changeFailure(ctx, invocation, err)
		}
		ctx = result.PreviewContext(ctx)
		notices := preflight.notices(result, invocation.DryRun)
		for _, locked := range result.Dependencies {
			if locked.Kind == ResolutionLocal && (invocation.LocalPath == "" || invocation.LocalPath == locked.Path) {
				message, text := LocalInstallNotice(ctx, invocation.ProjectDirectory, Declaration{Source: locked.Source, Requested: RequestedLocal, Path: locked.Path})
				notices = append(notices, cli.Notice{Code: cli.CodeLocalDependency, Message: message, TextMessage: text})
			}
		}
		return changeOutput(invocation, result, notices), nil
	case cli.CommandList, cli.CommandOutdated:
		project := invocation.ProjectDirectory
		list, err := loadDependencyList(project)
		if err != nil {
			return cli.Result{}, dependencyError(err)
		}
		var notices []cli.Notice
		if list.recovery != "" && invocation.Output == cli.OutputJSON {
			notices = append(notices, cli.Notice{Code: cli.CodeDependencyNeedsAttention, Message: list.recovery, JSONOnly: true})
		}
		if invocation.Command == cli.CommandOutdated && (list.recovery == "" || invocation.Output == cli.OutputJSON) {
			report, err := application.service.outdatedReport(ctx, project, list)
			if err != nil {
				return cli.Result{Notices: notices}, dependencyError(err)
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
			return cli.Result{}, changeFailure(ctx, invocation, err)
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
					Message: "A pending transaction may restore dependency state. Run `" + cli.ProjectCommand(invocation.ProjectDirectory, "acr", "realize") + "` before retrying update."})
			}
		}
		notices := preflight.notices(result, invocation.DryRun)
		return changeOutput(invocation, result, notices), nil
	case cli.CommandResume:
		result, err := application.service.Resume(ctx, invocation.ProjectDirectory, invocation.Source, invocation.DryRun)
		var notHeld *NotHeldError
		if errors.As(err, &notHeld) {
			tracks := "is pinned to " + diagnostic.Escape(notHeld.Requested)
			switch notHeld.Requested {
			case "latest":
				tracks = "tracks latest"
			case RequestedLocal:
				tracks = "follows its local directory"
			}
			return cli.Result{Message: fmt.Sprintf("%s has no rollback hold, so there is nothing to resume. It %s. Nothing was written.", diagnostic.Escape(notHeld.Source), tracks), Value: ChangeResult{Dependencies: notHeld.Dependencies}}, nil
		}
		if err != nil {
			return cli.Result{}, changeFailure(ctx, invocation, err)
		}
		return changeOutput(invocation, result, preflight.notices(result, invocation.DryRun)), nil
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

func (preflight installPreflight) notices(change ChangeResult, dryRun bool) []cli.Notice {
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
	if preflight.sharingNotice.Code != "" {
		result = append(result, preflight.sharingNotice)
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

type packageRepair struct{ error }

func (r *packageRepair) Unwrap() error { return r.error }

func changeFailure(ctx context.Context, invocation cli.Invocation, err error) *cli.Error {
	if undeclared := NotDeclaredCLIError(invocation.ProjectDirectory, err); undeclared != nil {
		return undeclared
	}
	failure := dependencyError(err)
	var pin *TesslPinRequiredError
	var local *LocalSourceError
	var manual *packageRepair
	if !errors.As(err, &pin) && !errors.As(err, &local) && !errors.As(err, &manual) {
		return failure
	}
	fixesTarget := pin != nil && invocation.IfMissing && invocation.Source == pin.Source ||
		local != nil && local.path != "" && invocation.LocalPath == local.path
	if !(fixesTarget && invocation.LockOnly && !invocation.DryRun && !invocation.FreshnessExplicit && len(invocation.Agents) == 0) {
		err = diagnostic.WithAdvice(err, "Then retry: "+cli.RecoveryCommand(ctx, invocation.Command, nil))
	}
	failure.Message, failure.TextMessage, failure.Actionable = diagnostic.Escape(err.Error()), diagnostic.AdviceText(err), true
	return failure
}

func dependencyError(err error) *cli.Error {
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
	var notFound *RepositoryNotFoundError
	if errors.As(err, &notFound) {
		return cli.NewActionableError(cli.Error{ExitCode: cli.ExitOperational, Code: "dependency_operation_failed", Message: notFound.Error(), Cause: err})
	}
	var vendorUsage *VendorUsageError
	if errors.As(err, &vendorUsage) {
		return &cli.Error{ExitCode: cli.ExitUsage, Code: "vendor_source_read_only", Message: message, Cause: err}
	}
	var downgrade *DowngradeRequiredError
	if errors.As(err, &downgrade) {
		return &cli.Error{ExitCode: cli.ExitUsage, Code: cli.CodeDowngradeChoiceRequired, Message: message, Cause: err}
	}

	// ParseSource refuses a source the caller typed on install, update, and
	// resume. That is usage. A SourceSchemeError is not this type: stored state
	// and an installed plugin manifest stay operational, and uninstall classifies
	// the argument at its own boundary. The runner replaces a bare name's message
	// with the local-directory hint.
	var invalid *invalidSourceError
	if errors.As(err, &invalid) {
		return &cli.Error{TextMessage: diagnostic.AdviceText(err), ExitCode: cli.ExitUsage, Code: "usage", Message: message, Cause: err, Actionable: true}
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
func NotDeclaredCLIError(project string, err error) *cli.Error {
	var notDeclared *NotDeclaredError
	if !errors.As(err, &notDeclared) {
		return nil
	}
	err = diagnostic.WithAdvice(err, "run `"+cli.ProjectCommand(project, "acr", "list")+"` to see the declared dependencies")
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
			vendored = append(vendored, item.status.description()+"\nTo track an upstream release, map this vendored package to its published repository with "+cli.ProjectCommand(project, "acr", "migrate", "tessl", "--map", "FROM=SOURCE")+".")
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
		message += "\nLocal (not tracked upstream):\n" + strings.Join(local, "\n") + "\n" + localCommitReminder
	}
	if len(vendored) != 0 {
		message += "\nVendored (not tracked upstream):\n" + strings.Join(vendored, "\n")
	}
	return message
}

// CurrentStateLine reports a change that left the dependency state as it was.
const CurrentStateLine = "Dependency state is already current."

func changeOutput(invocation cli.Invocation, result ChangeResult, notices []cli.Notice) cli.Result {
	if message := updatePreview(invocation, result); message != "" {
		return cli.Result{Message: message, Value: result, Notices: notices}
	}
	message := strings.TrimSuffix(CurrentStateLine, ".")
	if result.Changed {
		message = fmt.Sprintf("Dependency state updated in %s and %s", ProjectFilename, LockFilename)
		if invocation.DryRun {
			message = fmt.Sprintf("%s would update dependency state.\nRerun without --dry-run to write %s and %s", invocation.Command, ProjectFilename, LockFilename)
		}
	}
	if invocation.Reconcile && len(result.Dependencies) == 0 {
		if result.Changed {
			message = "No dependencies declared.\n" + message
		} else {
			message = "No dependencies declared"
		}
	}
	message += "."
	if !invocation.DryRun && invocation.LockOnly {
		result.FollowUp = LockFollowUp(invocation.ProjectDirectory, *result.proposed)
		if result.FollowUp != "" {
			message += "\n" + result.FollowUp
		}
	}
	shown := result
	if receipt := result.Receipt(invocation, nil); receipt != "" {
		message = receipt + "\n" + message
		// The receipt already describes this source's hold. Keep any sibling holds.
		shown.Held = slices.DeleteFunc(slices.Clone(result.Held), func(source string) bool { return source == invocation.Source })
	}
	if details := shown.Details(invocation.DryRun); details != "" {
		message += "\n" + details
	}
	return cli.Result{Message: message, Value: result, Notices: notices}
}

// Receipt names the package an install put in place, its version and source.
// It is empty for other commands. A repeat that changed no lock row says
// "Already" unless next, the ledger this run wrote, changed the package's files.
func (result ChangeResult) Receipt(invocation cli.Invocation, next *realize.Ledger) string {
	source := invocation.Source
	if i := slices.IndexFunc(result.Dependencies, func(locked LockedDependency) bool {
		return invocation.LocalPath != "" && locked.Kind == ResolutionLocal && locked.Path == invocation.LocalPath
	}); i >= 0 {
		source = result.Dependencies[i].Source
	}
	if invocation.Command != cli.CommandInstall || source == "" || result.proposed == nil {
		return ""
	}
	state := result.proposed
	index, found := findDeclaration(state.Project.Dependencies, source)
	if !found {
		return ""
	}
	identity := DependencyStatus{Declaration: state.Project.Dependencies[index], Locked: lockFor(*state, source)}.description()
	verb, past := "install", "Installed"
	if invocation.LockOnly || len(state.Project.Agents) == 0 {
		verb, past = "lock", "Locked"
	}
	switch {
	case !result.Changed && (next == nil || sameFiles(*state, *next, source)):
		past = "Already " + strings.ToLower(past)
	case invocation.DryRun:
		past = "Would " + verb
	}
	return past + " " + identity + "."
}

// updatePreview lists an update preview's changed versions first.
func updatePreview(invocation cli.Invocation, result ChangeResult) string {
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
	return ""
}

// sameFiles reports whether next records the files state records for source.
func sameFiles(state State, next realize.Ledger, source string) bool {
	before, err := realize.DecodeLedger(state.Lock.Realization)
	return err == nil && maps.Equal(sourceFiles(before, source), sourceFiles(next, source))
}

type sourceFile struct {
	path, hash string
}

func sourceFiles(ledger realize.Ledger, source string) map[sourceFile]bool {
	files := map[sourceFile]bool{}
	for _, target := range ledger.Targets {
		for _, entry := range target.Entries {
			if entry.Source == source {
				files[sourceFile{target.Path, entry.ManagedHash}] = true
			}
		}
	}
	return files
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

const localCommitReminder = "Keep machine-specific entries in " + ProjectFilename + " and " + LockFilename + " out of commits."

func (list dependencyList) message() string {
	if len(list.rows) == 0 {
		return "No dependencies declared."
	}
	var rows []string
	var local bool
	for _, status := range list.rows {
		// The recovery text already names a package that is only "not locked".
		if status.Locked != nil || status.Declaration.Requested == RequestedLocal {
			rows = append(rows, status.description())
		}
		local = local || status.Declaration.Requested == RequestedLocal
	}
	if local {
		rows = append(rows, localCommitReminder)
	}
	table := strings.Join(rows, "\n")
	if list.recovery != "" && table != "" {
		return list.recovery + "\n\n" + table
	}
	return list.recovery + table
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
	if d.Requested == "vendored" && status.Locked != nil {
		return row + "vendored " + status.installed() + " " + diagnostic.Escape(status.Locked.ContentHash)
	}
	row += status.installed()
	if status.Locked == nil && d.Requested != RequestedLocal {
		return row
	}
	switch {
	case d.Requested == RequestedLocal:
		row += " from " + diagnostic.Escape(d.Path)
		if status.authorized {
			row += " (authorized on this machine)"
		}
		return row
	case d.Hold != nil:
		if !lockMatchesReference(*status.Locked, d.Hold.Pin) {
			return row + " (requested hold at " + diagnostic.Escape(d.Hold.Pin) + " after rolling back " + diagnostic.Escape(d.Hold.Rejected) + ")"
		}
		return row + " (held after rolling back " + diagnostic.Escape(d.Hold.Rejected) + ")"
	case d.Requested == "latest":
		return row + " (tracks latest)"
	case status.Locked.Reference() == d.Requested:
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

// repairCommand returns the explicit write that authorizes a local path or pins a snapshot.
func repairCommand(project string, cause error) string {
	switch problem := cause.(type) {
	case *LocalSourceError:
		return cli.ProjectCommand(project, "acr", "install", "file:"+problem.path, "--lock-only")
	case *TesslPinRequiredError:
		return cli.ProjectCommand(project, "acr", "install", problem.Source+"@"+problem.Requested, "--lock-only")
	}
	return ""
}

func missingPin(project string, declaration Declaration) error {
	pin := &TesslPinRequiredError{declaration.Source, declaration.Requested}
	return diagnostic.WithAdvice(pin, "restore the reviewed lock or explicitly run `"+repairCommand(project, pin)+"` to establish one")
}

// RecoveryAdvice reports the repairs required before acting on the project.
func RecoveryAdvice(project string, state State) string {
	return projectNextSteps(project, state).recovery
}

// LockFollowUp reports what remains after publishing dependency state.
func LockFollowUp(project string, state State) string {
	repairs := RecoveryAdvice(project, state)
	var owners []string
	if len(state.Project.Agents) == 0 {
		agents, shared, err := state.CoveredAgents()
		if err != nil {
			return strings.TrimSpace(repairs + "\n" + diagnostic.Escape(err.Error()))
		}
		if !shared && len(agents) == 0 {
			return repairs
		}
		owners = agents
	} else if repairs != "" {
		// The final install in the repair sequence realizes configured agents.
		return repairs
	}
	return strings.TrimSpace(repairs + "\nRun `" + cli.RealizeCommand(project, owners) + "` to materialize locked artifacts.")
}

func projectNextSteps(project string, state State) dependencyList {
	list := dependencyList{rows: make([]DependencyStatus, 0, len(state.Project.Dependencies))}
	var problems, steps []string
	var latest bool
	for _, d := range state.Project.Dependencies {
		row := DependencyStatus{Declaration: d, Locked: lockFor(state, d.Source)}
		problem, authorize := row.problem(project)
		row.Problem = problem
		if row.Locked == nil && problem != "not locked" {
			row.Problem = "not locked. " + problem
		}
		if row.Problem != "" {
			problems = append(problems, diagnostic.Escape(d.Source)+": "+row.Problem)
		}
		if authorize != "" {
			steps = append(steps, authorize)
		}
		if row.Locked == nil && strings.HasPrefix(d.Source, "tessl:") {
			steps = append(steps, diagnostic.AdviceText(missingPin(project, d)))
		}
		latest = latest || d.Requested == "latest" && d.Hold == nil && !strings.HasPrefix(d.Source, "tessl:")
		list.rows = append(list.rows, row)
	}
	if len(problems) > 0 {
		line := "To repair, run " + cli.ProjectCommand(project, "acr", "install")
		if latest {
			// On its own line, so the command can be copied whole.
			line += "\nThis also updates packages tracking latest."
		}
		steps = append(steps, line)
		if len(steps) > 1 {
			for i, step := range steps {
				steps[i] = fmt.Sprintf("%d. %s", i+1, step)
			}
		}
		list.recovery = strings.Join(append(problems, steps...), "\n")
	}
	return list
}

const restoreVendor = "First restore the vendored tree from version control."

func (status *DependencyStatus) problem(project string) (problem, authorize string) {
	d := status.Declaration
	if d.Requested == RequestedLocal {
		root, err := authorizeLocal(project, d)
		status.authorized = err == nil
		var local *LocalSourceError
		if err != nil && !(errors.As(err, &local) && local.storeUnavailable) {
			if local != nil && local.Code == cli.CodeLocalSourceUnauthorized {
				authorize = "To authorize and refresh this directory, run " + repairCommand(project, local)
			}
			err = fmt.Errorf("local directory %q is not authorized on this machine", d.Path)
			// A stat only: nothing inside an unauthorized directory is read.
			if _, pathErr := localRoot(project, d.Path); pathErr != nil {
				err = fmt.Errorf("local directory %q is missing or inaccessible. Restore the local directory first", d.Path)
			}
		}
		status.LocalAuthorization, status.localAuthorizationText = localNotice(d, status.Locked != nil, err)
		if err != nil {
			if local != nil && local.storeUnavailable {
				return "local authorization store is unavailable. Correct the authorization store location or permissions first", ""
			}
			return err.Error(), authorize
		}
		_, actual, cleanup, err := snapshotLocal(root)
		if err != nil {
			return fmt.Sprintf("Fix the local package at %q first: %s", d.Path, diagnostic.Escape(err.Error())), ""
		}
		if err := cleanup(); err != nil {
			return diagnostic.Escape(err.Error()), ""
		}
		if actual.Source != d.Source {
			return diagnostic.Escape(localNameMismatch(d, actual.Source).Error()), ""
		}
		if status.Locked != nil && !status.Locked.matchesLocalContent(actual) {
			return "local files changed", ""
		}
	}
	if d.Requested == "vendored" {
		if _, _, err := readVendor(project, d.Source, status.Locked); err != nil {
			return "vendored content is missing or invalid. " + restoreVendor + " " + diagnostic.Escape(err.Error()), ""
		}
	}
	if status.Locked == nil {
		return "not locked", ""
	}
	return "", ""
}
