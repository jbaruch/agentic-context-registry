package dependency

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Service owns project declaration and lockfile operations.
type Service struct {
	resolver *Resolver
	holds    HoldPolicy
}

// ResolutionError identifies the failed source and whether outdated can repeat
// the lookup. The wrapped error retains the original diagnostic and status.
type ResolutionError struct {
	Source       string
	LatestLookup bool
	Err          error
}

func (err *ResolutionError) Error() string { return err.Err.Error() }

func (err *ResolutionError) Unwrap() error { return err.Err }

// VendorUsageError rejects lifecycle commands whose remote semantics do not
// apply to a local migration source.
type VendorUsageError struct {
	Source  string
	Command string
	project string
}

func (err *VendorUsageError) Error() string       { return err.message(false) }
func (err *VendorUsageError) TextMessage() string { return err.message(true) }
func (err *VendorUsageError) message(human bool) string {
	const format = "%s cannot mutate vendored dependency %s directly\nuse '%s' to rebuild local package state or map it to GitHub"
	return diagnostic.Messagef(human, format, err.Command, err.Source, cli.ProjectCommand(err.project, "acr", "migrate", "tessl", "--vendor-unmapped"))
}

// NewService constructs dependency project operations that honor the rollback
// holds declared in agents.yaml.
func NewService(resolver *Resolver) *Service {
	return &Service{resolver: resolver, holds: NewHoldPolicy(resolver)}
}

// NewServiceWithHoldPolicy constructs dependency operations with a substituted
// rollback-hold provider.
func NewServiceWithHoldPolicy(resolver *Resolver, holds HoldPolicy) *Service {
	if holds == nil {
		holds = noHolds{}
	}
	return &Service{resolver: resolver, holds: holds}
}

// ChangeResult describes a mutating dependency operation.
type ChangeResult struct {
	Changed      bool               `json:"changed"`
	Dependencies []LockedDependency `json:"dependencies"`
	Held         []string           `json:"held,omitempty"`
	Resumed      []string           `json:"resumed,omitempty"`
	Notices      []string           `json:"notices,omitempty"`
	// Versions reports the releases selected by update, resume or session freshness.
	Versions []VersionChange `json:"versions,omitempty"`

	tesslPins    []LockedDependency
	noticeTexts  []string
	proposed     *State
	localPreview *localPreview
}

// NoticeText is the text form of Notices[i], with its advice on separate lines.
func (result ChangeResult) NoticeText(i int) string {
	if i < len(result.noticeTexts) {
		return result.noticeTexts[i]
	}
	return ""
}

// Proposed returns the dependency state this change wrote, or would write
// under --dry-run, so a caller can preview realization of that exact state.
func (result ChangeResult) Proposed() (State, bool) {
	if result.proposed == nil {
		return State{}, false
	}
	return cloneState(*result.proposed), true
}

// VersionChange reports one dependency's locked version before and after an
// update, so an operator confirms an upgrade without reading installed files.
// From is empty when the dependency was declared but not locked.
type VersionChange struct {
	Previous *LockedDependency `json:"previous,omitempty"`
	New      *LockedDependency `json:"new,omitempty"`
	Source   string            `json:"source"`
	From     string            `json:"from,omitempty"`
	To       string            `json:"to"`
	Changed  bool              `json:"changed"`
}

// DependencyStatus pairs requested policy with its optional immutable lock.
type DependencyStatus struct {
	Declaration        Declaration       `json:"declaration"`
	LocalAuthorization string            `json:"localAuthorization,omitempty"`
	Locked             *LockedDependency `json:"locked,omitempty"`

	localAuthorizationText string
	directoryMissing       bool
}

// OutdatedStatus classifies one reported latest declaration.
type OutdatedStatus string

const (
	// OutdatedUpdate is an ordinary newer stable release.
	OutdatedUpdate OutdatedStatus = "update"
	// OutdatedHeld is a rollback hold whose barrier still stands.
	OutdatedHeld OutdatedStatus = "held"
	// OutdatedBeyondBarrier is a release published past a rollback barrier,
	// which only acr resume may adopt.
	OutdatedBeyondBarrier OutdatedStatus = "beyond-barrier"
	// OutdatedVendored is a local dependency with no remote update action.
	OutdatedVendored OutdatedStatus = "vendored"
	OutdatedLocal    OutdatedStatus = "local"
)

// OutdatedDependency reports one latest declaration that has advanced.
type OutdatedDependency struct {
	Source             string         `json:"source"`
	Path               string         `json:"path,omitempty"`
	Status             OutdatedStatus `json:"status"`
	CurrentTag         string         `json:"currentTag,omitempty"`
	CurrentCommit      string         `json:"currentCommit,omitempty"`
	CurrentContentHash string         `json:"currentContentHash,omitempty"`
	LatestTag          string         `json:"latestTag,omitempty"`
	LatestCommit       string         `json:"latestCommit,omitempty"`
	Hold               *Hold          `json:"hold,omitempty"`
	ResumeCommand      string         `json:"resumeCommand,omitempty"`
	Notice             string         `json:"notice,omitempty"`

	noticeText string
	status     DependencyStatus
}

// NoticeText is the text form of Notice, with its advice on separate lines.
func (item OutdatedDependency) NoticeText() string { return item.noticeText }

// Actionable reports whether an ordinary reconcile would act on this row. A
// held steady state is reported when the operator asks, and stays silent at
// session start.
func (outdated OutdatedDependency) Actionable() bool {
	return outdated.Status != OutdatedHeld && outdated.Status != OutdatedVendored && outdated.Status != OutdatedLocal
}

// Install adds or changes one declaration and resolves it. A choice is
// required, and only accepted, when the requested reference rolls a latest
// declaration backwards.
func (service *Service) Install(ctx context.Context, root, source, requested string, choice DowngradeChoice, dryRun bool) (ChangeResult, error) {
	return service.install(ctx, root, source, requested, choice, dryRun, false, nil)
}

// InstallIfMissing preserves a declared request and rollback hold. Existing
// locks are reused; absent locks are resolved under the existing policy.
func (service *Service) InstallIfMissing(ctx context.Context, root, source, requested string, dryRun bool) (ChangeResult, error) {
	return service.install(ctx, root, source, requested, DowngradeUnset, dryRun, true, nil)
}

func validateInstallSource(project, source, requested string) error {
	scheme, err := remoteSourceScheme(source)
	if err != nil {
		return err
	}
	if scheme == SchemeVendor {
		return vendorMutationError(project, source, "install")
	}
	if scheme == SchemeNPM || scheme == SchemeSkillsSH || scheme == SchemeTessl {
		if err := validateRequestedForScheme(scheme, requested); err != nil {
			return &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Message: err.Error(), Cause: err}
		}
	} else if err := validateRequested(requested); err != nil {
		return fmt.Errorf("invalid requested policy %q for %s: %w", requested, source, err)
	}
	return nil
}

func (service *Service) install(ctx context.Context, root, source, requested string, choice DowngradeChoice, dryRun, ifMissing bool, invocation *cli.Invocation) (ChangeResult, error) {
	if err := validateInstallSource(root, source, requested); err != nil {
		return ChangeResult{}, err
	}
	if strings.HasPrefix(source, "skills-sh:") && choice == DowngradeHold {
		return ChangeResult{}, cli.Error{Code: cli.CodeHoldUnsupported, ExitCode: cli.ExitUsage}.WithMessage("skills-sh commits are unordered\nuse --pin with a full commit")
	}
	project, err := openStateRoot(root)
	if err != nil {
		return ChangeResult{}, err
	}
	defer project.Close()
	state, beforeFiles, err := LoadRootStateFiles(project)
	if err != nil {
		return ChangeResult{}, err
	}
	var selectedSetup *cli.InstallSetup
	if invocation != nil && invocation.ChooseInstallSetup != nil && beforeFiles[0].BeforeExists {
		return ChangeResult{}, diagnostic.WithAdvice(fmt.Errorf("project was configured concurrently"), "retry against current state")
	}
	if err := CheckWindowsProjectState(state); err != nil {
		return ChangeResult{}, err
	}
	if err := CheckWindowsProjectTransactions(project); err != nil {
		return ChangeResult{}, err
	}
	before := cloneState(state)
	if runtime.GOOS != "windows" {
		if err := ApplyOfferedAgents(&state.Project, beforeFiles[0], invocation); err != nil {
			return ChangeResult{}, err
		}
		state.Project.applyInstallPolicy(invocation)
	}
	declaration := Declaration{Source: source, Requested: requested}
	refresh := requested == "latest"
	if index, exists := findDeclaration(state.Project.Dependencies, source); exists {
		previous := state.Project.Dependencies[index]
		if ifMissing {
			declaration, refresh = previous, false
		} else {
			declaration, refresh, err = applyDowngradeChoice(root, previous, lockFor(state, source), declaration, choice)
			if err != nil {
				return ChangeResult{}, err
			}
			if strings.HasPrefix(source, "tessl:") {
				if err := validateHold(declaration.Hold, declaration.Requested, SchemeTessl); err != nil {
					return ChangeResult{}, err
				}
			}
			refresh = refresh || requested == "latest" || previous.Requested != declaration.Requested
		}
		declaration.Extra = previous.Extra
		state.Project.Dependencies[index] = declaration
	} else {
		if choice != DowngradeUnset {
			return ChangeResult{}, diagnostic.WithAdvice(fmt.Errorf("%s is not declared, so --%s has nothing to roll back", source, choice), fmt.Sprintf("run '%s' first", cli.ProjectCommand(root, "acr", "install", source)))
		}
		refresh = true
		state.Project.Dependencies = append(state.Project.Dependencies, declaration)
	}
	if err := CheckWindowsProjectState(state); err != nil {
		return ChangeResult{}, err
	}
	selection := resolveSelection{installSource: source, ifMissing: ifMissing, explicitHold: choice == DowngradeHold}
	state, outcome, err := service.resolveState(ctx, root, state, map[string]bool{source: refresh}, selection)
	if err != nil {
		return ChangeResult{}, err
	}
	if invocation != nil && invocation.ChooseInstallSetup != nil {
		selectedSetup, err = invocation.ChooseInstallSetup(outcome.contents)
		if err != nil {
			return ChangeResult{}, err
		}
		state.Project.applyInstallSetup(selectedSetup)
	}
	if err := service.checkInstall(ctx, project, &state, beforeFiles[0].BeforeContent); err != nil {
		return ChangeResult{}, err
	}
	changed := !reflect.DeepEqual(before, state)
	if err := service.resolver.CheckWindowsPackages(ctx, state); err != nil {
		return ChangeResult{}, err
	}
	if runtime.GOOS == "windows" {
		if changed && !dryRun {
			edits, err := stateFileEdits(beforeFiles, state)
			if err != nil {
				return ChangeResult{}, err
			}
			if err := realize.CommitSelectedInstall(ctx, project, false, edits); err != nil {
				return ChangeResult{}, err
			}
		} else if !dryRun {
			if err := checkClaimedState(ctx, project, beforeFiles); err != nil {
				return ChangeResult{}, err
			}
		}
		return ChangeResult{Changed: changed, Dependencies: state.Lock.Dependencies, Held: outcome.held, Notices: outcome.notices, noticeTexts: outcome.noticeTexts, proposed: &state}, nil
	}
	// Selected GitHub and npm installs reserve the recoverable publication slot.
	// Ordinary setup may write its state beside a disjoint native journal.
	if selectedSetup != nil && !dryRun && !strings.Contains(source, "#") && !strings.HasPrefix(source, "npm:") {
		_, err := writeClaimedStateFrom(project, beforeFiles, state, func() (func() error, error) {
			return realize.ClaimRootInstallState(ctx, project, selectedSetup.Track)
		})
		if err != nil {
			return ChangeResult{}, err
		}
	} else if selectedSetup != nil && !dryRun {
		edits, err := stateFileEdits(beforeFiles, state)
		if err != nil {
			return ChangeResult{}, err
		}
		if err := realize.CommitSelectedInstall(ctx, project, selectedSetup.Track, edits); err != nil {
			var conflict *realize.FileTransactionConflictError
			if errors.As(err, &conflict) {
				err = errors.Join(stateChanged(conflict.Path), err)
			}
			return ChangeResult{}, err
		}
	} else if changed && !dryRun {
		local := hasLocalDeclarations(before) || hasLocalDeclarations(state)
		if local {
			// Check before removal stages its own inactive authorization record.
			if err := authorizeRootRecovery(project, true); err != nil {
				return ChangeResult{}, err
			}
		}
		operation := func() error {
			if local {
				return writeExpectedLocalState(ctx, project, beforeFiles, state)
			}
			_, err := WriteRootStateFrom(ctx, project, beforeFiles, state)
			return err
		}
		previousIndex, previouslyDeclared := findDeclaration(before.Project.Dependencies, source)
		if previouslyDeclared && before.Project.Dependencies[previousIndex].Requested == RequestedLocal && declaration.Requested != RequestedLocal {
			err = ChangeLocalRemoval(root, source, operation)
		} else {
			err = operation()
		}
		if err != nil {
			return ChangeResult{}, err
		}
	} else if !dryRun {
		// An unchanged install still acknowledges the lock. Do not acknowledge
		// an image from a pending transaction that could roll it back.
		if err := checkClaimedState(ctx, project, beforeFiles); err != nil {
			return ChangeResult{}, err
		}
	}
	return ChangeResult{Changed: changed, Dependencies: state.Lock.Dependencies, Held: outcome.held, Notices: outcome.notices, noticeTexts: outcome.noticeTexts, tesslPins: outcome.tesslPins, proposed: &state}, nil
}

// Reconcile refreshes latest declarations and reuses existing Tessl snapshots.
func (service *Service) Reconcile(ctx context.Context, root string, dryRun bool) (ChangeResult, error) {
	return service.reconcile(ctx, root, dryRun, nil, resolveSelection{}, nil)
}

// ReconcileForFreshness gives public registry replay and native validation
// the same state-file transaction as the proposed lock.
func (service *Service) ReconcileForFreshness(ctx context.Context, root string, apply func(*os.Root, State, []realize.StateFile) error) (ChangeResult, error) {
	// Session install overrides the stored policy without persisting it.
	return service.reconcile(ctx, root, false, nil, resolveSelection{installLatest: true}, apply)
}

func (service *Service) reconcile(ctx context.Context, root string, dryRun bool, invocation *cli.Invocation, selection resolveSelection, apply func(*os.Root, State, []realize.StateFile) error) (ChangeResult, error) {
	project, err := openStateRoot(root)
	if err != nil {
		return ChangeResult{}, err
	}
	defer project.Close()
	state, beforeFiles, err := LoadRootStateFiles(project)
	if err != nil {
		return ChangeResult{}, err
	}
	before := cloneState(state)
	if runtime.GOOS != "windows" {
		if err := ApplyOfferedAgents(&state.Project, beforeFiles[0], invocation); err != nil {
			return ChangeResult{}, err
		}
		state.Project.applyInstallPolicy(invocation)
	}
	refresh := make(map[string]bool)
	for _, declaration := range state.Project.Dependencies {
		if declaration.Requested == "latest" || declaration.Requested == RequestedLocal {
			refresh[declaration.Source] = true
		} else if strings.HasPrefix(declaration.Source, "tessl:") {
			if pin := lockFor(state, declaration.Source); pin == nil || pin.Requested != declaration.Requested {
				return ChangeResult{}, &TesslPinRequiredError{Source: declaration.Source, Requested: declaration.Requested, project: cli.RecoveryProject(ctx, root)}
			}
		}
	}
	state, outcome, err := service.resolveState(ctx, root, state, refresh, selection)
	if err != nil {
		return ChangeResult{}, err
	}
	if err := service.checkInstall(ctx, project, &state, beforeFiles[0].BeforeContent); err != nil {
		return ChangeResult{}, err
	}
	changed := !reflect.DeepEqual(before, state)
	// The lock schema also covers retained ownership after a source is removed.
	if apply != nil && (state.Project.SchemaVersion == NPMProjectSchemaVersion || state.Lock.SchemaVersion == NPMLockSchemaVersion ||
		state.Project.SchemaVersion == SkillsSHProjectSchemaVersion || state.Lock.SchemaVersion == SkillsSHLockSchemaVersion ||
		state.Project.SchemaVersion == TesslProjectSchemaVersion || state.Lock.SchemaVersion == TesslLockSchemaVersion) {
		if err := apply(project, state, beforeFiles); err != nil {
			return ChangeResult{}, err
		}
	} else if changed && !dryRun {
		if hasLocalDeclarations(state) {
			if err := authorizeRootRecovery(project, true); err != nil {
				return ChangeResult{}, err
			}
			err = writeExpectedLocalState(ctx, project, beforeFiles, state)
		} else {
			_, err = WriteRootStateFrom(ctx, project, beforeFiles, state)
		}
		if err != nil {
			return ChangeResult{}, err
		}
	} else if !dryRun {
		// Unchanged results also acknowledge the pair observed before resolution.
		if err := checkClaimedState(ctx, project, beforeFiles); err != nil {
			return ChangeResult{}, err
		}
	}
	result := ChangeResult{Changed: changed, Dependencies: state.Lock.Dependencies, Held: outcome.held, Notices: outcome.notices, noticeTexts: outcome.noticeTexts, proposed: &state}
	if selection.installLatest {
		result.Versions = versionChanges(before, state, "")
	}
	return result, nil
}

// Update refreshes one or all latest declarations without changing pins.
func (service *Service) Update(ctx context.Context, root, source string, dryRun bool) (ChangeResult, error) {
	// Refuse a bad SOURCE before reading the project, as install and resume do.
	// A missing directory must not hide a usage error behind an open failure.
	if source != "" {
		scheme, err := remoteSourceScheme(source)
		if err != nil {
			return ChangeResult{}, err
		}
		if scheme == SchemeVendor {
			return ChangeResult{}, vendorMutationError(root, source, "update")
		}
	}
	project, err := openStateRoot(root)
	if err != nil {
		return ChangeResult{}, err
	}
	defer project.Close()
	state, beforeFiles, err := LoadRootStateFiles(project)
	if err != nil {
		return ChangeResult{}, err
	}
	refresh := make(map[string]bool)
	if source != "" {
		index, exists := findDeclaration(state.Project.Dependencies, source)
		if !exists {
			return ChangeResult{}, &NotDeclaredError{Source: source}
		}
		if state.Project.Dependencies[index].Requested == "latest" {
			refresh[source] = true
		}
	} else {
		for _, declaration := range state.Project.Dependencies {
			if declaration.Requested == "latest" {
				refresh[declaration.Source] = true
			}
		}
	}
	before := cloneState(state)
	state, outcome, err := service.resolveState(ctx, root, state, refresh, resolveSelection{allowTesslUpdates: true})
	if err != nil {
		return ChangeResult{}, err
	}
	changed := !reflect.DeepEqual(before, state)
	if changed {
		if err := service.checkInstall(ctx, project, &state, beforeFiles[0].BeforeContent); err != nil {
			return ChangeResult{}, err
		}
	}
	if changed && !dryRun {
		if _, err := WriteRootStateFrom(ctx, project, beforeFiles, state); err != nil {
			return ChangeResult{}, err
		}
	}
	return ChangeResult{Changed: changed, Dependencies: state.Lock.Dependencies, Held: outcome.held, Notices: outcome.notices, noticeTexts: outcome.noticeTexts, Versions: versionChanges(before, state, source), tesslPins: outcome.tesslPins, proposed: &state}, nil
}

// versionChanges compares each resulting lock row with the row it replaced. A
// targeted update reports its source and any other row that moved; an
// untargeted one reports every row.
func versionChanges(before, after State, source string) []VersionChange {
	var changes []VersionChange
	for _, locked := range after.Lock.Dependencies {
		change := VersionChange{Source: locked.Source, To: locked.Reference(), Changed: true}
		previous := lockFor(before, locked.Source)
		if previous != nil {
			change.From = previous.Reference()
			change.Changed = !reflect.DeepEqual(*previous, locked)
		}
		if change.Changed {
			change.Previous = previous
			change.New = &locked
		} else if source != "" && locked.Source != source {
			continue
		}
		changes = append(changes, change)
	}
	return changes
}

// Resume clears one rollback hold and resolves latest again. It is the only
// path back to latest, and it writes through the same two-file transaction as
// install.
func (service *Service) Resume(ctx context.Context, root, source string, dryRun bool) (ChangeResult, error) {
	scheme, err := remoteSourceScheme(source)
	if err != nil {
		return ChangeResult{}, err
	}
	if scheme == SchemeVendor {
		return ChangeResult{}, vendorMutationError(root, source, "resume")
	}
	project, err := openStateRoot(root)
	if err != nil {
		return ChangeResult{}, err
	}
	defer project.Close()
	state, beforeFiles, err := LoadRootStateFiles(project)
	if err != nil {
		return ChangeResult{}, err
	}
	index, exists := findDeclaration(state.Project.Dependencies, source)
	if !exists {
		return ChangeResult{}, &NotDeclaredError{Source: source}
	}
	if state.Project.Dependencies[index].Hold == nil {
		if state.Project.Dependencies[index].Requested == "latest" {
			return ChangeResult{Dependencies: state.Lock.Dependencies}, nil
		}
		return ChangeResult{}, fmt.Errorf("%s has no rollback hold; nothing to resume", source)
	}
	before := cloneState(state)
	state.Project.Dependencies[index].Hold = nil
	if lockIndex, locked := findLock(state.Lock.Dependencies, source); locked {
		state.Lock.Dependencies[lockIndex].Hold = nil
	}
	state, outcome, err := service.resolveState(ctx, root, state, map[string]bool{source: true}, resolveSelection{allowTesslUpdates: true})
	if err != nil {
		return ChangeResult{}, err
	}
	changed := !reflect.DeepEqual(before, state)
	if changed && !dryRun {
		if _, err := WriteRootStateFrom(ctx, project, beforeFiles, state); err != nil {
			return ChangeResult{}, err
		}
	}
	return ChangeResult{Changed: changed, Dependencies: state.Lock.Dependencies, Held: outcome.held, Resumed: []string{source}, Versions: versionChanges(before, state, source), proposed: &state, Notices: outcome.notices, noticeTexts: outcome.noticeTexts, tesslPins: outcome.tesslPins}, nil
}

// List returns stable declaration and lock status without network access.
func (service *Service) List(root string) ([]DependencyStatus, error) {
	report, err := loadDependencyList(root)
	return report.rows, err
}

type dependencyList struct {
	rows     []DependencyStatus
	recovery string
}

func loadDependencyList(root string) (dependencyList, error) {
	state, err := LoadState(root)
	if err != nil {
		return dependencyList{}, err
	}
	return describeDependencies(root, state), nil
}

// OutdatedReport carries the rows an update would act on alongside the two
// declaration counts a renderer needs to tell an empty project from one whose
// latest dependencies were all checked and found current.
type OutdatedReport struct {
	// Recovery names the prerequisite repair before any package action.
	Recovery string `json:"-"`

	// Declared counts every dependency in the project file.
	Declared int
	// LatestTracked counts the declarations a latest lookup was performed
	// for. Pinned and vendored declarations are excluded.
	LatestTracked int
	// Dependencies holds the reported rows.
	Dependencies []OutdatedDependency
}

// Outdated resolves latest identities without downloading archives or writing.
func (service *Service) Outdated(ctx context.Context, root string) ([]OutdatedDependency, error) {
	report, err := service.OutdatedReport(ctx, root)
	if err != nil {
		return nil, err
	}
	return report.Dependencies, nil
}

// OutdatedReport is Outdated with the declaration counts retained.
func (service *Service) OutdatedReport(ctx context.Context, root string) (OutdatedReport, error) {
	root = cli.RecoveryProject(ctx, root)
	list, err := loadDependencyList(root)
	if err != nil {
		return OutdatedReport{}, err
	}
	return service.outdatedReport(ctx, root, list)
}

func (service *Service) outdatedReport(ctx context.Context, root string, list dependencyList) (OutdatedReport, error) {
	report := OutdatedReport{Declared: len(list.rows), Recovery: list.recovery}
	var result []OutdatedDependency
	for _, status := range list.rows {
		declaration := status.Declaration
		existing := status.Locked
		item := OutdatedDependency{Source: declaration.Source, status: status}
		if declaration.Requested == RequestedLocal || declaration.Requested == "vendored" {
			item.Status = OutdatedVendored
			if declaration.Requested == RequestedLocal {
				item.Status = OutdatedLocal
				item.Path = declaration.Path
				item.Notice, item.noticeText = status.LocalAuthorization, status.localAuthorizationText
			}
			if existing != nil {
				item.CurrentTag, item.CurrentContentHash = existing.PackageVersion, existing.ContentHash
			}
			result = append(result, item)
			continue
		}
		if declaration.Requested != "latest" {
			continue
		}
		report.LatestTracked++
		candidate, commit, err := service.resolver.latestIdentity(ctx, declaration.Source)
		if err != nil {
			return OutdatedReport{}, &ResolutionError{Source: declaration.Source, LatestLookup: true, Err: err}
		}
		item.Status = OutdatedUpdate
		if candidate.commit != "" {
			item.LatestCommit = candidate.commit
			if existing != nil {
				if existing.Commit == candidate.commit {
					continue
				}
				item.CurrentCommit = existing.Commit
			}
			result = append(result, item)
			continue
		}
		if version := candidate.packageVersion(); version != "" {
			item.LatestTag = version
			if existing != nil {
				item.CurrentTag = existing.PackageVersion
			}
			if hold := declaration.Hold; hold != nil {
				item.Status, item.Hold = OutdatedHeld, cloneHold(hold)
				if tagStrictlyNewer(version, hold.Rejected) {
					item.Status = OutdatedBeyondBarrier
					if report.Recovery == "" {
						item.describeResume(root)
					}
				}
			} else {
				if err := checkVersionRegression(existing, version); err != nil {
					return OutdatedReport{}, err
				}
				if sameVersionPrecedence(item.CurrentTag, version) {
					continue
				}
			}
			result = append(result, item)
			continue
		}
		release := candidate.github
		item.LatestTag, item.LatestCommit = release.Tag, commit
		current := false
		if existing != nil {
			item.CurrentTag = existing.Tag
			item.CurrentCommit = existing.Commit
			current = item.CurrentCommit == item.LatestCommit && item.CurrentTag == item.LatestTag && existing.ReleaseID == release.ID
		}
		if current && declaration.Hold == nil {
			continue
		}
		var decision HoldDecision
		_, projectPolicy := service.holds.(projectHolds)
		if hold := declaration.Hold; hold != nil && projectPolicy && (existing == nil || !lockMatchesReference(*existing, hold.Pin)) {
			// The project policy's held lock is missing: report from release
			// metadata instead of downloading and verifying the held archive only
			// to discard it. Other policies decide for themselves.
			decision.Skip = true
			if beyondBarrier(release, existing, hold) {
				decision.Notice, decision.NoticeText = resumeSuggestion(root, declaration.Source, hold, release.Tag)
			}
		} else {
			decision, err = service.holdsFor(root).Resolve(ctx, declaration, existing, release)
		}
		if err != nil {
			return OutdatedReport{}, &ResolutionError{Source: declaration.Source, Err: fmt.Errorf("resolve hold for %s: %w", declaration.Source, err)}
		}
		if decision.Skip && decision.Pin != nil {
			return OutdatedReport{}, fmt.Errorf("resolve hold for %s: decision cannot both skip and pin", declaration.Source)
		}
		if decision.Skip || decision.Pin != nil {
			item.Status = OutdatedHeld
			item.Hold = cloneHold(declaration.Hold)
			if decision.Notice != "" {
				item.Status = OutdatedBeyondBarrier
				if report.Recovery == "" {
					item.describeResume(root)
					if !projectPolicy {
						item.Notice, item.noticeText = decision.Notice, decision.NoticeText
					}
				}
			}
			result = append(result, item)
			continue
		}
		if current {
			continue
		}
		result = append(result, item)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Source < result[right].Source })
	report.Dependencies = result
	return report, nil
}

func lockFor(state State, source string) *LockedDependency {
	index, exists := findLock(state.Lock.Dependencies, source)
	if !exists {
		return nil
	}
	locked := state.Lock.Dependencies[index]
	return &locked
}

// OnlyLocalDependencies reports whether the whole lock can be resolved offline
// from explicitly authorized directories.
func (project Project) OnlyLocalDependencies() bool {
	return len(project.Dependencies) > 0 && !slices.ContainsFunc(project.Dependencies, func(d Declaration) bool { return d.Requested != RequestedLocal })
}

// ResolveLocalLock runs install's local resolution against the caller's state
// snapshot. The caller verifies prior content before committing the result.
func ResolveLocalLock(ctx context.Context, root string, state State) (State, error) {
	if !state.Project.OnlyLocalDependencies() {
		return State{}, errors.New("lock recovery requires only local declarations")
	}
	resolved, _, err := (&Service{}).resolveState(ctx, root, state, nil)
	return resolved, err
}

// MissingLockRepair gives the explicit install needed to reconstruct the lock.
func MissingLockRepair(root string, project Project) string {
	args := []string{"acr", "install"}
	lead := "To rebuild it, run "
	for _, d := range project.Dependencies {
		if d.Requested == RequestedLocal {
			if _, err := authorizeLocal(root, d); err != nil {
				args = append(args, localInstallArgument(d.Path))
				var local *LocalSourceError
				if errors.As(err, &local) {
					switch {
					case local.storeUnavailable:
						lead = "Correct the local authorization store location or permissions, then run "
					case local.Code == cli.CodeLocalSourceUnavailable:
						lead = fmt.Sprintf("Restore the local directory %q, then run ", d.Path)
					}
				}
				break
			}
		} else if strings.HasPrefix(d.Source, "tessl:") {
			args = append(args, d.Source+"@"+d.Requested)
			break
		}
	}
	return LockFilename + " is missing. Restore the reviewed lock if available. " + lead + cli.ProjectCommand(root, args...)
}

// ResolveMissingTessl fills gaps in a migration plan without refreshing unrelated packages.
func (service *Service) ResolveMissingTessl(ctx context.Context, state *State) error {
	pending := State{Project: Project{Freshness: state.Project.Freshness}}
	for _, declaration := range state.Project.Dependencies {
		if strings.HasPrefix(declaration.Source, "tessl:") && lockFor(*state, declaration.Source) == nil {
			pending.Project.Dependencies = append(pending.Project.Dependencies, declaration)
		}
	}
	if len(pending.Project.Dependencies) == 0 {
		return nil
	}
	resolved, _, err := service.resolveState(ctx, "", pending, nil)
	if err != nil {
		return err
	}
	state.Lock.Dependencies = append(state.Lock.Dependencies, resolved.Lock.Dependencies...)
	state.Project.SchemaVersion = max(state.Project.SchemaVersion, resolved.Project.SchemaVersion)
	state.Lock.SchemaVersion = max(state.Lock.SchemaVersion, resolved.Lock.SchemaVersion)
	sortState(&state.Project, &state.Lock)
	return nil
}

// resolveOutcome reports what one resolution pass did beyond the state itself.
type resolveOutcome struct {
	// contents describes the single verified dependency of a first install.
	contents    cli.PackageContents
	notices     []string
	noticeTexts []string
	held        []string
	tesslPins   []LockedDependency
}

type resolveSelection struct {
	installLatest     bool
	installSource     string
	ifMissing         bool
	explicitHold      bool
	allowTesslUpdates bool // Only explicit update or resume, and only for refresh entries.
}

func (service *Service) resolveState(ctx context.Context, root string, state State, refresh map[string]bool, selections ...resolveSelection) (State, resolveOutcome, error) {
	locks := make([]LockedDependency, 0, len(state.Project.Dependencies))
	var outcome resolveOutcome
	project := cli.RecoveryProject(ctx, root)
	var selection resolveSelection
	if len(selections) > 0 {
		selection = selections[0]
	}
	for _, declaration := range state.Project.Dependencies {
		if selection.ifMissing && selection.installSource != declaration.Source {
			if existing := lockFor(state, declaration.Source); existing != nil {
				locks = append(locks, *existing)
			}
			continue
		}
		tessl := strings.HasPrefix(declaration.Source, "tessl:")
		refreshRequested := refresh[declaration.Source]
		tesslInstall := tessl && selection.installSource == declaration.Source && !selection.ifMissing
		if tessl && !tesslInstall && !(selection.allowTesslUpdates && refreshRequested) {
			existing := lockFor(state, declaration.Source)
			if existing != nil && existing.Requested == declaration.Requested {
				locks = append(locks, *existing)
				continue
			}
			installLatest := selection.installLatest || state.Project.Freshness == string(cli.FreshnessInstall)
			if existing != nil || selection.ifMissing || selection.allowTesslUpdates || declaration.Requested != "latest" || !installLatest {
				return State{}, resolveOutcome{}, &TesslPinRequiredError{Source: declaration.Source, Requested: declaration.Requested, project: project}
			}
		}
		if declaration.Requested == RequestedLocal {
			sourceRoot, err := authorizeLocal(root, declaration)
			if err != nil {
				return State{}, resolveOutcome{}, err
			}
			existing := lockFor(state, declaration.Source)
			if existing != nil && !refresh[declaration.Source] {
				locks = append(locks, *existing)
				continue
			}
			pkg, locked, cleanup, err := snapshotLocal(sourceRoot)
			if err != nil {
				return State{}, resolveOutcome{}, err
			}
			if err := releaseVerified(ctx, locked.Source, locked.ContentHash, pkg, cleanup); err != nil {
				return State{}, resolveOutcome{}, err
			}
			if locked.Source != declaration.Source {
				return State{}, resolveOutcome{}, localError(root, cli.CodeLocalSourceChanged, declaration, fmt.Errorf("manifest identifies %s", cli.DiagnosticToken(locked.Source)))
			}
			locked.Path = declaration.Path
			locks = append(locks, locked)
			state.Project.SchemaVersion = max(state.Project.SchemaVersion, LocalSchemaVersion)
			continue
		}
		if scheme, _ := SourceScheme(declaration.Source); scheme == SchemeVendor {
			if index, exists := findLock(state.Lock.Dependencies, declaration.Source); exists {
				locked := state.Lock.Dependencies[index]
				if locked.Requested == declaration.Requested {
					locks = append(locks, locked)
					continue
				}
			}
			locked, err := rebuildVendorLock(root, declaration)
			if err != nil {
				return State{}, resolveOutcome{}, err
			}
			locks = append(locks, locked)
			continue
		}
		var existing *LockedDependency
		if index, exists := findLock(state.Lock.Dependencies, declaration.Source); exists {
			locked := state.Lock.Dependencies[index]
			existing = &locked
			if locked.Requested == declaration.Requested && !refreshRequested && !tesslInstall {
				locks = append(locks, locked)
				continue
			}
		}
		var locked LockedDependency
		var err error
		var latestLookup bool
		if declaration.Requested == "latest" {
			var candidate resolutionCandidate
			if tesslInstall && selection.explicitHold && declaration.Hold != nil {
				// Use the rejected barrier as a stand-in candidate to skip the
				// version listing. It cannot clear the barrier, so hold resolution
				// uses the held pin.
				candidate.tesslVersion = declaration.Hold.Rejected
			} else {
				candidate, err = service.resolver.candidate(ctx, declaration)
				latestLookup = err != nil
			}
			if err == nil {
				var decision HoldDecision
				if version := candidate.packageVersion(); version != "" {
					if hold := declaration.Hold; hold != nil {
						decision, err = (projectHolds{resolver: service.resolver, project: project}).resolve(ctx, declaration, existing, version, tagStrictlyNewer(version, hold.Rejected))
					} else {
						err = checkVersionRegression(existing, version)
						if tessl && existing != nil && sameVersionPrecedence(existing.PackageVersion, version) {
							// Build metadata does not justify changing a pinned publication.
							candidate.tesslVersion = existing.PackageVersion
						}
					}
				} else if candidate.commit == "" {
					decision, err = service.holdsFor(project).Resolve(ctx, declaration, existing, candidate.github)
				}
				if decision.Notice != "" {
					outcome.notices = append(outcome.notices, decision.Notice)
					outcome.noticeTexts = append(outcome.noticeTexts, decision.NoticeText)
				}
				if err == nil {
					if decision.Skip && decision.Pin != nil {
						err = fmt.Errorf("hold for %s cannot both skip and pin", declaration.Source)
					}
				}
				if err == nil {
					switch {
					case decision.Skip:
						outcome.held = append(outcome.held, declaration.Source)
						if existing == nil {
							err = fmt.Errorf("hold for %s cannot skip without an existing lock", declaration.Source)
						} else {
							// Retain the resolved lock data but never a stale
							// requested policy from before a re-declaration.
							locked = *existing
							locked.Requested = declaration.Requested
							if tesslInstall {
								var cleanup func() error
								_, cleanup, err = service.resolver.MaterializeLocked(ctx, locked)
								if err == nil {
									err = cleanup()
								}
							}
						}
					case decision.Pin != nil:
						outcome.held = append(outcome.held, declaration.Source)
						locked = *decision.Pin
						err = validateHeldPin(declaration, locked)
					default:
						locked, outcome.contents, err = service.resolver.resolveAt(ctx, declaration, candidate)
					}
				}
			}
		} else {
			locked, outcome.contents, err = service.resolver.resolve(ctx, declaration)
		}
		if err != nil {
			var resolution *ResolutionError
			if !errors.As(err, &resolution) {
				err = &ResolutionError{Source: declaration.Source, LatestLookup: latestLookup, Err: err}
			}
			return State{}, resolveOutcome{}, fmt.Errorf("resolve %s@%s: %w", declaration.Source, declaration.Requested, err)
		}
		if existing != nil && strings.HasPrefix(locked.Source, "skills-sh:") && existing.Commit == locked.Commit && existing.ContentHash != locked.ContentHash {
			return State{}, resolveOutcome{}, skillsSHDigestMismatch(locked)
		}
		if locked.Kind == ResolutionVersion && existing != nil && locked.PackageVersion == existing.PackageVersion && locked.ContentHash != existing.ContentHash {
			if tessl {
				return State{}, resolveOutcome{}, tesslDrift(locked)
			}
			return State{}, resolveOutcome{}, npmContentHashMismatch(locked.Source, locked.PackageVersion)
		}
		if tessl && (existing == nil || locked.PackageVersion != existing.PackageVersion) {
			outcome.tesslPins = append(outcome.tesslPins, locked)
		}
		locks = append(locks, locked)
	}
	state.Lock.Dependencies = locks
	// Preserve the grade of existing ownership while incorporating new rows.
	projectRequired, _ := requiredProjectSchema(state.Project)
	state.Project.SchemaVersion = max(state.Project.SchemaVersion, projectRequired)
	lockRequired, _ := requiredLockRowSchema(state.Lock.Dependencies)
	state.Lock.SchemaVersion = max(state.Lock.SchemaVersion, lockRequired)
	sortState(&state.Project, &state.Lock)
	sort.Strings(outcome.held)
	return state, outcome, nil
}

func vendorMutationError(project, source, command string) error {
	return &VendorUsageError{Source: source, Command: command, project: project}
}

func validateHeldPin(declaration Declaration, locked LockedDependency) error {
	project := Project{Dependencies: []Declaration{declaration}}
	project.SchemaVersion, _ = requiredProjectSchema(project)
	lock := Lockfile{Dependencies: []LockedDependency{locked}}
	lock.SchemaVersion, _ = requiredLockRowSchema(lock.Dependencies)
	if err := validateState(project, lock); err != nil {
		return fmt.Errorf("hold returned an invalid pinned lock: %w", err)
	}
	return nil
}

func cloneState(state State) State {
	project := state.Project
	project.Agents = append([]string(nil), state.Project.Agents...)
	project.Dependencies = append([]Declaration(nil), state.Project.Dependencies...)
	for index := range project.Dependencies {
		project.Dependencies[index].Hold = cloneHold(project.Dependencies[index].Hold)
	}
	lock := state.Lock
	lock.Dependencies = append([]LockedDependency{}, state.Lock.Dependencies...)
	for index := range lock.Dependencies {
		lock.Dependencies[index].Hold = cloneLockHold(lock.Dependencies[index].Hold)
	}
	return State{Project: project, Lock: lock}
}
