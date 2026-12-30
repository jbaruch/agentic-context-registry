package migrateapp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/producerconvert"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

// Error is a named migration failure suitable for the CLI JSON envelope.
type Error struct {
	TextMessage string
	Code        string
	Message     string
	Cause       error
	Remedy      string
	// Actionable is set by a producer only when Message tells the user what to do.
	Actionable bool
}

func (err *Error) Error() string { return err.Message }
func (err *Error) Unwrap() error { return err.Cause }

// Options controls one coexistence migration.
type Options struct {
	InstallLatest  bool
	DryRun         bool
	Finalize       bool
	VendorUnmapped bool
	FileMappings   []migrate.Mapping
	CLIMappings    []migrate.Mapping
	// AcceptReviewedChanges is the acceptance token a finalization preview
	// issued. It authorizes the differences that preview listed and nothing
	// else; an empty value accepts nothing.
	AcceptReviewedChanges string
}

// Service inventories and migrates Tessl consumers and converts Tessl plugin packages.
type Service struct {
	github   dependency.GitHub
	resolver *dependency.Resolver
	realizer *realizeapp.Service
}

// NewService constructs the read-only inventory service retained for callers
// that do not need network-backed migration.
func NewService() *Service { return &Service{} }

func newService(github dependency.GitHub) *Service {
	resolver := dependency.NewResolver(github)
	return &Service{
		github: github, resolver: resolver, realizer: realizeapp.NewService(resolver),
	}
}

// Inventory opens a root-confined snapshot and returns the dry-run report.
func (service *Service) Inventory(projectDirectory string) (report migrate.Report, err error) {
	snapshot, err := adapter.NewRootSnapshot(projectDirectory)
	if err != nil {
		return migrate.Report{}, fmt.Errorf("open project %q: %w", projectDirectory, err)
	}
	defer func() {
		if closeErr := snapshot.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close project %q: %w", projectDirectory, closeErr))
		}
	}()
	return migrate.Inventory(snapshot)
}

// ConvertClean plans and applies a confined ACR-only producer transaction.
func (service *Service) ConvertClean(ctx context.Context, opts producerconvert.Options) (producerconvert.Report, error) {
	// Clean mode publishes to the explicit target, after the same .git trim Prepare applies.
	target := strings.TrimSuffix(opts.Repository, ".git")
	return producerconvert.ConvertHonoring(opts, service.verifiedPrivateDestination(ctx, opts.PackageRoot, "", target, opts.PackageVersion))
}

// Convert runs producer conversion for one package root.
func (service *Service) Convert(ctx context.Context, opts tesslplugin.Options) (tesslplugin.Report, error) {
	if opts.PackageRoot == "" {
		opts.PackageRoot = "."
	}
	opts.PrivateDestination = service.verifiedPrivateDestination(ctx, opts.PackageRoot, opts.Repository, "", "")
	return tesslplugin.Convert(opts)
}

// repositoryVisibilityReader is the repository GET the production GitHub client
// already serves. A double without it leaves private: true unverified.
type repositoryVisibilityReader interface {
	RepositoryVisibility(context.Context, dependency.Repository) (dependency.RepositoryVisibility, error)
}

// verifiedPrivateDestination asks the provider about the resolved destination
// before mapping. It returns a zero destination when the package is not private
// or the destination cannot be resolved, so those paths make no provider call.
func (service *Service) verifiedPrivateDestination(ctx context.Context, packageRoot, repositoryFlag, targetRepository, targetVersion string) tesslplugin.PrivateDestination {
	repository, private, err := tesslplugin.InspectPrivateDestination(packageRoot, repositoryFlag, targetRepository, targetVersion)
	if err != nil || !private {
		return tesslplugin.PrivateDestination{}
	}
	decision := tesslplugin.PrivateDestination{Repository: repository}
	reader, ok := service.github.(repositoryVisibilityReader)
	if !ok {
		return decision
	}
	parsed, err := dependency.ParseSource("github:" + strings.TrimPrefix(repository, "https://github.com/"))
	if err != nil {
		decision.Guidance = "it is not a valid lowercase GitHub owner/repository, so GitHub was not asked\ncorrect the package name and repository, then retry"
		return decision
	}
	visibility, err := reader.RepositoryVisibility(ctx, parsed)
	var failure *dependency.VisibilityError
	switch {
	case errors.As(err, &failure):
		decision.Guidance = visibilityGuidance[failure.Failure]
	case err != nil:
		// A reader without categories keeps the generic refusal.
	case visibility.Private && (visibility.Visibility == "private" || visibility.Visibility == "internal"):
		decision.Visibility = visibility.Visibility
	case !visibility.Private && visibility.Visibility == "public":
		decision.Visibility = "public"
	default:
		decision.Guidance = visibilityGuidance[dependency.VisibilityMalformed]
	}
	return decision
}

// visibilityGuidance is the fixed remedy for each failed visibility read, one
// line per cause and fix. The upstream response is never shown, so it cannot
// inject or leak text.
var visibilityGuidance = map[dependency.VisibilityFailure]string{
	dependency.VisibilityCredentialMissing:  "no GitHub credential was found\nset GH_TOKEN or GITHUB_TOKEN, run 'gh auth login', or configure Git HTTPS credentials for github.com, then retry",
	dependency.VisibilityCredentialRejected: "GitHub rejected the discovered credential\nreplace the expired or revoked token (GH_TOKEN and GITHUB_TOKEN take precedence over gh and Git credentials), then retry",
	dependency.VisibilityRateLimited:        "GitHub rate-limited the request\nwait for the limit to reset, then retry",
	dependency.VisibilityInaccessible:       "GitHub did not show the repository to the discovered credential\nconfirm the repository exists and the credential has read access to it, then retry",
	dependency.VisibilityMalformed:          "GitHub returned incomplete or contradictory repository metadata\nretry, and report the response if it persists",
	dependency.VisibilityUnreachable:        "GitHub could not be reached or failed to answer\ncheck network access and retry",
}

// Migrate resolves mapped packages, plans their ACR-native realization, and
// applies only ACR-owned state in coexistence mode.
func (service *Service) Migrate(ctx context.Context, projectDirectory string, options Options) (report migrate.MigrationReport, err error) {
	if service.github == nil || service.resolver == nil || service.realizer == nil {
		return migrate.MigrationReport{}, errors.New("migration service requires a GitHub resolver")
	}
	root, err := realize.OpenProjectRoot(projectDirectory)
	if err != nil {
		return migrate.MigrationReport{}, err
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	ctx = dependency.WithPackageCache(ctx, root, !options.DryRun && !options.Finalize)
	var project *realize.ProjectClaim
	if !options.DryRun {
		var rolledBack bool
		if !options.Finalize {
			project, err = realize.ClaimRootProjectContext(ctx, root)
			if err != nil {
				return migrate.MigrationReport{}, err
			}
			defer func() { err = errors.Join(err, project.Close()) }()
			if err := dependency.AuthorizePendingRootRecovery(project.Root()); err != nil {
				return migrate.MigrationReport{}, err
			}
			rolledBack, err = project.Recover(ctx)
		} else {
			if err := dependency.AuthorizePendingLocalRecovery(projectDirectory); err != nil {
				return migrate.MigrationReport{}, err
			}
			rolledBack, err = realize.RecoverTransactionsWithStatus(ctx, projectDirectory)
		}
		if rolledBack {
			defer func() {
				report.RolledBack = true
				report.Wrote = true
			}()
		}
		if err != nil {
			return migrate.MigrationReport{}, err
		}
	}
	manifestPath := filepath.Join(projectDirectory, "tessl.json")
	tesslRoot := filepath.Join(projectDirectory, ".tessl")
	_, manifestErr := os.Lstat(manifestPath)
	_, rootErr := os.Lstat(tesslRoot)
	if errors.Is(rootErr, os.ErrNotExist) && (manifestErr == nil || errors.Is(manifestErr, os.ErrNotExist)) {
		report := emptyMigrationReport(options)
		if manifestErr == nil {
			report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: migrate.CodeTesslNotInstalled, Path: ".tessl"})
		}
		if options.Finalize {
			blocker := migrate.Blocker{
				Code: migrate.CodeTesslNotInstalled, Detail: "no Tessl manifest or installation found",
				Remedy: "skip finalization for this project",
			}
			if manifestErr == nil {
				blocker.Path = ".tessl"
				blocker.Detail = "the .tessl installation is missing"
				blocker.Remedy = "restore the Tessl installation if you intend to migrate it, then run '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl") + "' before finalizing"
			}
			report.Blockers = append(report.Blockers, blocker)
			// A remaining tessl.json is unfinished Tessl state, so refuse.
			if manifestErr == nil {
				return report, &Error{
					Code: "finalization_blocked", Message: blockedFinalizationMessage(report.Blockers, "; "), TextMessage: blockedFinalizationMessage(report.Blockers, "\n"), Remedy: blockedFinalizationRemedy(report.Blockers), Actionable: true,
				}
			}
		}
		return report, nil
	}
	if options.Finalize && errors.Is(manifestErr, os.ErrNotExist) && rootErr == nil {
		return migrate.MigrationReport{}, &Error{Code: "finalization_blocked", Message: "tessl.json is missing while .tessl still exists; restore the manifest before finalization", TextMessage: "tessl.json is missing while .tessl still exists\nrestore the manifest before finalization", Cause: manifestErr, Actionable: true}
	}
	if info, err := os.Lstat(manifestPath); errors.Is(err, os.ErrNotExist) {
		return migrate.MigrationReport{}, namedError(cli.CodeTesslManifestAbsent, "tessl.json is required to establish live Tessl package ownership", err)
	} else if err != nil {
		return migrate.MigrationReport{}, fmt.Errorf("inspect tessl.json: %w", err)
	} else if !info.Mode().IsRegular() {
		return migrate.MigrationReport{}, namedError(cli.CodeTesslManifestAbsent, "tessl.json must be a regular file", nil)
	}
	inventory, err := service.Inventory(projectDirectory)
	if err != nil {
		return migrate.MigrationReport{}, err
	}
	automaticPackages := make([]migrate.PackageReport, 0, len(inventory.Packages))
	var manualPackages []migrate.PackageReport
	for _, pkg := range inventory.Packages {
		if pkg.Reason == migrate.ReasonRootSkill {
			manualPackages = append(manualPackages, pkg)
		} else {
			automaticPackages = append(automaticPackages, pkg)
		}
	}
	if len(manualPackages) != 0 {
		// Keep the full inventory even if a later package cannot resolve. Root
		// skills never reach mapping or vendoring, but other packages still do.
		defer func() {
			if report.SchemaVersion == 0 {
				report = emptyMigrationReport(options)
			}
			report.Packages = inventory.Packages
			report.FinalizationReady = false
			for _, pkg := range manualPackages {
				report.Blockers = append(report.Blockers, migrate.Blocker{
					Code: pkg.Reason, Path: ".tessl/plugins/" + pkg.TesslIdentity, Kind: "package",
					Detail: "ACR v1 cannot represent a package-root skill tree", Remedy: pkg.Remedy,
				})
			}
			if err == nil {
				pkg := manualPackages[0]
				cause := "Tessl package " + migrate.DiagnosticToken(pkg.TesslIdentity) + " requires manual migration"
				const next = "see Package inventory for the complete inventory and guidance"
				err = &Error{Code: pkg.Reason, TextMessage: cause + "\n" + next, Message: cause + "; " + next, Remedy: pkg.Remedy, Actionable: true}
			}
			migrate.SortMigrationReport(&report)
		}()
		if len(automaticPackages) == 0 && !options.Finalize {
			return emptyMigrationReport(options), nil
		}
	}
	if options.Finalize {
		// A supported config that does not parse cannot be realized either, so
		// the equivalence comparison downstream would fail with a decoder
		// message and no report. Refuse here, with the blocker and the remedy.
		if blockers := malformedConfigBlockers(projectDirectory, inventory); len(blockers) != 0 {
			report := emptyMigrationReport(options)
			report.Blockers = blockers
			report.Retained = malformedConfigRetentions(inventory)
			report.Notes = append(report.Notes, migrate.CoexistenceNote{
				Code: "inventory-incomplete", Detail: "equivalence comparison was skipped because a supported agent config does not parse",
			})
			migrate.SortMigrationReport(&report)
			return report, &Error{
				Code: "finalization_blocked", Message: blockedFinalizationMessage(report.Blockers, "; "), TextMessage: blockedFinalizationMessage(report.Blockers, "\n"), Remedy: blockedFinalizationRemedy(report.Blockers), Actionable: len(report.Blockers) != 0,
			}
		}
	}
	existing, beforeFiles, err := dependency.LoadStateForEdit(projectDirectory)
	if err != nil {
		return migrate.MigrationReport{}, err
	}
	base := existing
	existingVendors := make(map[string]bool)
	for _, d := range existing.Project.Dependencies {
		if identity, parseErr := dependency.ParseVendorSource(d.Source); parseErr == nil {
			existingVendors[identity.FullName()] = true
		}
	}
	policy, _ := freshness.Resolve(existing.Project.Freshness, string(freshness.PolicyInstall), options.InstallLatest)
	base.Project.Freshness = string(policy)
	mappings, err := migrate.ResolveMappingsWithVendorSources(automaticPackages, options.FileMappings, options.CLIMappings, options.VendorUnmapped, existingVendors, existing.Project.Dependencies, base.Project.Freshness == string(freshness.PolicyInstall))
	if err != nil {
		var unmapped *migrate.UnmappedPackageError
		var conflict *migrate.MappingConflictError
		switch {
		case errors.As(err, &unmapped):
			if options.Finalize {
				return migrate.MigrationReport{}, &Error{Code: "finalization_blocked", Message: err.Error(), TextMessage: diagnostic.AdviceText(err), Cause: err, Actionable: true}
			}
			// The mapping refusal still stops migration. Only carry forward
			// hook guidance already collected by inventory.
			var notes []migrate.CoexistenceNote
			for _, pkg := range inventory.Packages {
				for _, artifact := range pkg.Artifacts {
					if artifact.Kind == "hook" && artifact.Classification == "unsupported" {
						notes = append(notes, artifactClassificationNote(pkg.TesslIdentity, artifact))
					}
				}
			}
			if len(notes) != 0 {
				report = emptyMigrationReport(options)
				report.Notes = notes
				migrate.SortMigrationReport(&report)
			}
			return report, &Error{Code: cli.CodeUnmappedPackage, Message: err.Error(), TextMessage: diagnostic.AdviceText(err), Cause: err, Actionable: true}
		case errors.As(err, &conflict):
			return migrate.MigrationReport{}, &Error{Code: cli.CodeMappingConflict, Message: err.Error(), Cause: err, Actionable: true}
		default:
			return migrate.MigrationReport{}, err
		}
	}
	vendorPlans, err := service.planVendors(projectDirectory, mappings)
	if err != nil {
		return migrate.MigrationReport{}, classifyVendorError(projectDirectory, err)
	}
	for _, plan := range vendorPlans {
		if err := service.resolver.RegisterVendorPreview(plan.Source, filepath.Join(projectDirectory, ".tessl", "plugins", filepath.FromSlash(plan.Identity)), plan.Manifest); err != nil {
			return migrate.MigrationReport{}, classifyVendorError(projectDirectory, err)
		}
	}
	defer service.resolver.ClearVendorPreviews()
	desired, mappings, err := service.resolveState(ctx, projectDirectory, base, mappings, vendorPlans)
	if err != nil {
		return migrate.MigrationReport{}, err
	}
	localPaths := desired.UnlockedLocalPaths()
	if err := dependency.NewService(service.resolver).ResolveMissingPins(ctx, projectDirectory, &desired); err != nil {
		if source, ok := errors.AsType[*dependency.LocalSourceError](err); ok && source.Code == cli.CodeLocalSourceUnauthorized && source.InstallCommand != "" {
			commands := desired.Project.SchemaUpgradeCommands(projectDirectory)
			if len(commands) == 1 {
				return migrate.MigrationReport{}, recoveryError(source.Code, "Local authorization is required.", "To authorize the directory, run", err, source.InstallCommand)
			}
			return migrate.MigrationReport{}, recoveryError(source.Code, "Local authorization is required.", "Authorize the local directories in order:", err, commands...)
		}
		return migrate.MigrationReport{}, err
	}
	desired.Project.Agents = selectedAgents(inventory)
	if len(desired.Project.Agents) == 0 {
		// Migration selects from Tessl's native evidence, not agents.yaml or
		// --agent. Refuse here before either compatibility or realization can
		// suggest a recovery that cannot supply that missing evidence.
		remedy := "restore or generate this Tessl consumer's native output for a supported agent (for example, installed rule output under .cursor/rules or skill links under .claude/skills, .codex/skills, or .cursor/skills), then rerun '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl") + "' with the same options"
		return migrate.MigrationReport{}, recoveryError("migrate_failed", "no supported agent output detected in the Tessl inventory for claude-code, codex, or cursor", remedy, nil, "agents.yaml alone does not supply migration coverage")
	}
	desired.Project.SharedSkills = sharedSurfaceDeclared(existing, inventory)
	if desired.Project.SharedSkills && desired.Project.SchemaVersion < dependency.SharedSkillsSchemaVersion {
		// The declaration and its schema version move together, the way the
		// vendor bump does in resolveState: a file that carries newly
		// meaningful state is the only file that carries the new version.
		desired.Project.SchemaVersion = dependency.SharedSkillsSchemaVersion
	}
	superseded, err := service.validateSupersedes(ctx, projectDirectory, existing, desired, mappings)
	if err != nil {
		return migrate.MigrationReport{}, err
	}
	if err := compatibleMigrationState(projectDirectory, existing, desired, superseded, mappings); err != nil {
		return migrate.MigrationReport{}, err
	}
	// The detected agents are the full persisted selection, not a temporary subset.
	preview, err := service.realizer.RunState(ctx, projectDirectory, desired, nil, realize.ModeDryRun)
	if err != nil {
		return migrate.MigrationReport{}, err
	}
	if err := realize.ValidateTesslOwnedTargets(preview.Plan); err != nil {
		return migrate.MigrationReport{}, err
	}
	report, err = service.buildReport(ctx, projectDirectory, inventory, mappings, desired, preview, options.DryRun || options.Finalize)
	if err != nil {
		return migrate.MigrationReport{}, err
	}
	for _, path := range localPaths {
		report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: "local-lock-recovery", Path: path})
	}
	for _, plan := range vendorPlans {
		report.Vendored = append(report.Vendored, migrate.VendoredPackage{Source: plan.Source, Destination: plan.Destination, Version: plan.Version, ContentHash: plan.ContentHash})
	}
	if options.Finalize {
		// Nothing below may return before the report describes this
		// invocation. A failure that escaped with the coexistence mode and the
		// "nothing written yet" flag reported readiness and an empty blocker
		// list while the envelope failed — the opposite of what happened.
		report.Mode = "finalize"
		report.DryRun = options.DryRun
		report.Wrote = false
		report.Blockers = []migrate.Blocker{}
		report.AcceptedChanges = []migrate.AcceptedChange{}
		var finalizePlan migrate.FinalizePlan
		var accepted migrate.AcceptedSet
		refuse := func(blocker migrate.Blocker, err error) (migrate.MigrationReport, error) {
			report.FinalizationReady = false
			report.Blockers = append(report.Blockers, blocker)
			report.Retained = finalizationRetentions(inventory, accepted, finalizePlan.Retained)
			migrate.SortMigrationReport(&report)
			return report, err
		}
		// The evidence bundle is computed from this run's own inventory,
		// mappings, and resolved locks. A token only ever matches the bundle
		// the run recomputed, so acceptance cannot outlive the old package,
		// the resolved replacement, or the differences it was granted against.
		offered, err := buildAcceptance(inventory, mappings, desired.Lock, report.EffectiveDiffs)
		if err != nil {
			return refuse(migrate.Blocker{
				Code: blockerPlanFailed, Detail: "the reviewed-change evidence could not be computed for this project",
				Remedy: "resolve the reported failure, then re-run '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize") + "'",
			}, err)
		}
		if len(offered.Changes) != 0 {
			acceptanceCopy := offered
			report.Acceptance = &acceptanceCopy
		}
		reviewable := offered.Grants()
		staleAcceptance := false
		switch {
		case options.AcceptReviewedChanges == "":
		case offered.Token != "" && options.AcceptReviewedChanges == offered.Token:
			accepted = reviewable
			report.AcceptedChanges = append([]migrate.AcceptedChange{}, offered.Changes...)
		default:
			staleAcceptance = true
		}
		ledger, err := realize.DecodeLedger(desired.Lock.Realization)
		if err != nil {
			return refuse(migrate.Blocker{
				Code: blockerPlanFailed, Detail: "the realization ledger could not be decoded",
				Remedy: "restore a valid .agents/registry.lock from version control or regenerate it through the ACR migration workflow, review the result, then rerun " + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize"),
			}, err)
		}
		// The shared skill surface and the Tessl MCP integration are covered
		// by computed per-entry evidence, not by a declared coverage flag, so
		// their gates only exist once the plan has been built against the
		// ledger. Planning is read-only and runs before the readiness
		// decision for exactly that reason.
		plan, planBlockers, err := planFinalization(projectDirectory, inventory, ledger, accepted)
		if err != nil {
			return refuse(migrate.Blocker{
				Code: blockerPlanFailed, Detail: "finalization could not build a removal plan for this project",
				Remedy: "resolve the reported failure, then re-run '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize") + "'",
			}, err)
		}
		finalizePlan = plan
		report.Blockers = append(append([]migrate.Blocker{}, coverageBlockers(projectDirectory, inventory, report.EffectiveDiffs, accepted, reviewable)...), planBlockers...)
		if staleAcceptance {
			report.Blockers = append(report.Blockers, staleAcceptanceBlocker(projectDirectory, offered))
		}
		report.FinalizationReady = len(report.Blockers) == 0
		if !report.FinalizationReady {
			report.Retained = finalizationRetentions(inventory, accepted, finalizePlan.Retained)
			migrate.SortMigrationReport(&report)
			return report, &Error{
				Code:    "finalization_blocked",
				Message: blockedFinalizationMessage(report.Blockers, "; "), TextMessage: blockedFinalizationMessage(report.Blockers, "\n"),
				Remedy:     blockedFinalizationRemedy(report.Blockers),
				Actionable: len(report.Blockers) != 0,
			}
		}
		if preview.Plan.HasChanges() {
			remedy := "run '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl") + "' first, review and commit its output, then finalize"
			return refuse(migrate.Blocker{
				Code: blockerPendingCoexistence, Detail: "the coexistence realization plan is not applied", Remedy: remedy,
			}, &Error{
				Code:    "finalization_blocked",
				Message: "ACR coexistence state is not current; run '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl") + "' first, review and commit its output, then finalize", TextMessage: "ACR coexistence state is not current\nrun '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl") + "' first, review and commit its output, then finalize",
				Remedy:     remedy,
				Actionable: true,
			})
		}
		versionControlled, err := ensureFinalizationTracked(projectDirectory, desired)
		if err != nil {
			var trackingErr *Error
			if !errors.As(err, &trackingErr) {
				return report, err
			}
			return refuse(migrate.Blocker{
				Code: blockerUntrackedState, Detail: trackingErr.Message, Remedy: trackingErr.Remedy,
			}, trackingErr)
		}
		if !versionControlled {
			report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: "no-version-control", Detail: "Git tracking checks are not applicable"})
		}
		report.Removed, report.Retained = finalizationRecords(finalizePlan, ledger)
		exclusionContext := ctx
		if desired.Project.TrackRealized {
			exclusionContext = realize.WithoutGitExclusion(ctx)
		}
		reanchored, excludes, exclusionNotes, err := plannedReanchors(exclusionContext, projectDirectory, ledger, finalizePlan)
		if err != nil {
			return report, err
		}
		report.StaleReferences, err = findStaleReferences(projectDirectory, report.Removed)
		if err != nil {
			report.Removed = []migrate.RemovalRecord{}
			report.Reanchored = []migrate.ReanchoredTarget{}
			report.StaleReferences = []migrate.StaleReference{}
			return refuse(migrate.Blocker{
				Code:   migrate.BlockerStaleReferenceScanFailed,
				Detail: "the stale-reference scan did not complete",
				Remedy: "resolve the reported read or stability problem, then retry '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize", "--dry-run") + "' with the same options",
			}, err)
		}
		report.Reanchored = reanchored
		addTransactionNotes(&report, exclusionNotes)
		if excludes {
			report.Notes = append(report.Notes, migrate.CoexistenceNote{
				Code: "git-exclusion", Path: ".git/info/exclude",
				Detail: "finalization updates the local Git exclusion block in the same transaction",
			})
		}
		if options.DryRun {
			migrate.SortMigrationReport(&report)
			return report, nil
		}
		applied, err := applyFinalization(ctx, projectDirectory, beforeFiles, &desired, finalizePlan)
		if err != nil {
			// Do not present planned removals or re-anchors as completed
			// finalization when the transaction returned an error.
			report.Removed = []migrate.RemovalRecord{}
			report.Reanchored = []migrate.ReanchoredTarget{}
			report.StaleReferences = []migrate.StaleReference{}
			var busy *realize.TransactionBusyError
			if errors.As(err, &busy) {
				return refuse(migrate.Blocker{
					Code: cli.CodeTransactionBusy, Detail: err.Error(),
					Remedy: "follow the claim diagnostic, then retry finalization",
				}, err)
			}
			var migrationErr *Error
			if !errors.As(err, &migrationErr) {
				migrationErr = &Error{Code: cli.CodeFinalizationFailed, Message: err.Error(), Cause: err}
			} else if migrationErr != err {
				// Keep the original classification and the transaction's
				// recovery result, if one was established.
				classified := *migrationErr
				classified.Message, classified.Cause = err.Error(), err
				migrationErr = &classified
			}
			blocker := migrate.Blocker{
				Code: blockerFinalizationFailed, Detail: migrationErr.Message,
				Remedy: "resolve the reported failure, then re-run '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize") + "' in the owning project",
			}
			var incomplete *realize.IncompleteRecoveryError
			if errors.As(err, &incomplete) {
				blocker.Code = blockerRecoveryConflict
				blocker.Remedy = fmt.Sprintf("rollback was not confirmed; inspect the reported failure and any journal at %s, then re-run '%s' in the owning project", migrate.DiagnosticToken(incomplete.JournalDir), cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize"))
			}
			if migrationErr.Remedy != "" {
				blocker.Remedy = migrationErr.Remedy
			}
			return refuse(blocker, migrationErr)
		}
		report.Lock = desired.Lock
		report.Reanchored = applied
		report.Mode = "finalized"
		report.DryRun = false
		report.Wrote = len(finalizePlan.Edits) != 0 || len(applied) != 0
		migrate.SortMigrationReport(&report)
		return report, nil
	}
	var copies []realize.VendorTreeInstall
	for _, plan := range vendorPlans {
		copies = append(copies, vendorTreeCopy(plan))
	}
	if options.DryRun {
		_, notes, err := planLegacyVendorStaging(projectDirectory, copies)
		if err != nil {
			return migrate.MigrationReport{}, err
		}
		report.Notes = append(report.Notes, notes...)
	} else {
		var vendors realize.VendorTreeChanges
		var legacyNotes []migrate.CoexistenceNote
		applied, err := service.realizer.ApplyStateFromWithVendorTrees(ctx, project, existing, desired, nil, func() (realize.VendorTreeChanges, error) {
			// Observe live installs and retirements after recovery, so even
			// vendor-only work goes through a transaction.
			var err error
			if vendors.Installs, err = planVendorInstalls(projectDirectory, vendorPlans); err != nil {
				return realize.VendorTreeChanges{}, classifyVendorError(projectDirectory, err)
			}
			if vendors.Retirements, legacyNotes, err = planLegacyVendorStaging(projectDirectory, copies); err != nil {
				return realize.VendorTreeChanges{}, err
			}
			if options.VendorUnmapped {
				vendors.Retirements = append(vendors.Retirements, superseded...)
			} else {
				vendors.Cleanups = superseded
			}
			return vendors, nil
		})
		if err != nil {
			return migrate.MigrationReport{}, err
		}
		report.Notes = append(report.Notes, legacyNotes...)
		for _, notice := range applied.Notices {
			note := realize.TransactionNote{Code: notice.Code, Path: notice.Path, Message: notice.Message}
			if !slices.Contains(preview.Plan.TransactionNotes, note) {
				addTransactionNotes(&report, []realize.TransactionNote{note})
			}
		}
		report.DryRun = false
		for _, op := range applied.EvidenceChanges {
			report.Plan.Operations = append(report.Plan.Operations, migrate.MigrationOperation{Kind: string(op.Kind), Path: filepath.ToSlash(op.Path)})
		}
		report.Wrote = len(vendors.Installs)+len(vendors.Retirements)+len(vendors.Cleanups)+len(applied.EvidenceChanges) != 0 || applied.Plan.HasChanges()
	}
	migrate.SortMigrationReport(&report)
	return report, nil
}

// blockedFinalizationMessage names the gates that fired rather than listing
// every possible one, so the diagnostic states what actually happened.
func blockedFinalizationMessage(blockers []migrate.Blocker, separator string) string {
	if len(blockers) == 0 {
		return "Tessl finalization is blocked by the reported diffs, ambiguity, lossiness, mappings, or uncovered agents"
	}
	codes := make([]string, 0, len(blockers))
	seen := make(map[string]bool, len(blockers))
	for _, blocker := range blockers {
		if seen[blocker.Code] {
			continue
		}
		seen[blocker.Code] = true
		codes = append(codes, blocker.Code)
	}
	sort.Strings(codes)
	return fmt.Sprintf("Tessl finalization is blocked by %d condition(s): %s%ssee blockers[] for each path and remedy", len(blockers), strings.Join(codes, ", "), separator)
}

// blockedFinalizationRemedy surfaces the first remedy verbatim; the rest are
// in blockers[] and in the text report.
func blockedFinalizationRemedy(blockers []migrate.Blocker) string {
	for _, blocker := range blockers {
		if blocker.Remedy != "" {
			return blocker.Remedy
		}
	}
	return ""
}

func finalizationRetentions(inventory migrate.Report, accepted migrate.AcceptedSet, planned []migrate.RetentionRecord) []migrate.RetentionRecord {
	var retained []migrate.RetentionRecord
	seenRecords := make(map[migrate.RetentionRecord]bool, len(planned))
	seenPaths := make(map[string]bool, len(planned))
	// A host can contain distinct planned retentions. Suppress inventory fallbacks by path.
	for _, record := range planned {
		if seenRecords[record] {
			continue
		}
		seenRecords[record] = true
		seenPaths[record.Path] = true
		retained = append(retained, record)
	}
	addFallback := func(record migrate.RetentionRecord) {
		if !seenPaths[record.Path] {
			seenPaths[record.Path] = true
			retained = append(retained, record)
		}
	}
	for _, record := range inventory.Ambiguous {
		addFallback(migrate.RetentionRecord{Path: record.Path, Reason: record.Reason})
	}
	for _, record := range inventory.Unsupported {
		addFallback(migrate.RetentionRecord{Path: record.Path, Reason: record.Reason})
	}
	for _, pkg := range inventory.Packages {
		for _, artifact := range pkg.Artifacts {
			if artifact.Classification == "migratable" && (len(artifact.Lossy) == 0 || accepted.Covers(pkg.TesslIdentity, artifact.Kind, artifact.ID)) {
				continue
			}
			for _, native := range artifact.Natives {
				addFallback(migrate.RetentionRecord{Path: native, Kind: artifact.Kind, ID: artifact.ID, Reason: artifact.Classification})
			}
		}
	}
	return retained
}

func (service *Service) validateSupersedes(ctx context.Context, projectDirectory string, existing, desired dependency.State, mappings []migrate.Mapping) ([]realize.VendorTreeRetirement, error) {
	var result []realize.VendorTreeRetirement
	for _, mapping := range mappings {
		oldSource := "vendor:" + mapping.From
		if mapping.Source == oldSource {
			continue
		}
		oldLock, hasOld := lockBySource(existing.Lock.Dependencies, oldSource)
		if !hasOld {
			continue
		}
		identity, err := dependency.ParseVendorSource(oldSource)
		if err != nil {
			return nil, fmt.Errorf("parse superseded vendor source %q: %w", oldSource, err)
		}
		newLock, hasNew := lockBySource(desired.Lock.Dependencies, mapping.Source)
		if !hasNew {
			continue
		}
		oldPackage, oldCleanup, err := service.resolver.MaterializeLockedAt(ctx, projectDirectory, oldLock)
		if err != nil {
			return nil, classifyResolutionError(oldSource, err)
		}
		newPackage, newCleanup, err := service.resolver.MaterializeLockedAt(ctx, projectDirectory, newLock)
		if err != nil {
			return nil, errors.Join(classifyResolutionError(mapping.Source, err), oldCleanup())
		}
		oldSet, oldErr := migrate.FromPackage(mapping.From, adapter.Package{Source: oldSource, Root: os.DirFS(oldPackage.Root), Manifest: oldPackage.Manifest})
		newSet, newErr := migrate.FromPackage(mapping.From, adapter.Package{Source: mapping.Source, Root: os.DirFS(newPackage.Root), Manifest: newPackage.Manifest})
		cleanupErr := errors.Join(newCleanup(), oldCleanup())
		if oldErr != nil || newErr != nil || cleanupErr != nil {
			return nil, errors.Join(oldErr, newErr, cleanupErr)
		}
		diffs := migrate.CompareEffective(oldSet, newSet)
		if len(diffs) != 0 {
			first := diffs[0]
			detail := migrate.DiagnosticToken(first.Package) + " " + migrate.DiagnosticToken(first.Kind) + " " + migrate.DiagnosticToken(first.ID) + ": " + first.Reason
			if len(diffs) > 1 {
				detail += fmt.Sprintf("; and %d more", len(diffs)-1)
			}
			return nil, namedError(cli.CodeEffectiveMismatch, fmt.Sprintf("%s cannot supersede %s because effective artifacts differ: %s", migrate.DiagnosticToken(mapping.Source), migrate.DiagnosticToken(oldSource), detail), nil)
		}
		destination := filepath.Join(".agents", "vendor", identity.Workspace, identity.Package)
		supersede, err := realize.PlanVendorTreeRetirement(projectDirectory, filepath.ToSlash(destination))
		if err != nil {
			return nil, fmt.Errorf("plan superseded %s retirement: %w", oldSource, err)
		}
		hash, err := hashVendorTree(filepath.Join(projectDirectory, destination))
		if err != nil {
			return nil, fmt.Errorf("verify %s before supersede removal: %w", oldSource, err)
		}
		if hash != oldLock.ContentHash {
			remedy := fmt.Sprintf("save your edits to %s elsewhere, restore the exact vendor tree recorded in the lock, then rerun '%s' with the same options", migrate.DiagnosticToken(filepath.ToSlash(destination)), cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl"))
			return nil, recoveryError(cli.CodeVendorCollision, fmt.Sprintf("refuse to remove modified %s: expected %s, found %s", oldSource, oldLock.ContentHash, hash), remedy, nil)
		}
		result = append(result, supersede)
	}
	return result, nil
}

func compatibleMigrationState(projectDirectory string, existing, desired dependency.State, superseded []realize.VendorTreeRetirement, mappings []migrate.Mapping) error {
	if len(superseded) != 0 {
		retiredSources := make(map[string]bool, len(superseded))
		for _, retirement := range superseded {
			retiredSources["vendor:"+strings.TrimPrefix(retirement.Path(), ".agents/vendor/")] = true
		}
		existing.Project.Dependencies = slices.DeleteFunc(slices.Clone(existing.Project.Dependencies), func(declaration dependency.Declaration) bool {
			return retiredSources[declaration.Source]
		})
		existing.Lock.Dependencies = slices.DeleteFunc(slices.Clone(existing.Lock.Dependencies), func(locked dependency.LockedDependency) bool {
			return retiredSources[locked.Source]
		})
	}
	return compatibleProjectState(projectDirectory, existing, desired, mappings...)
}

func (service *Service) planVendors(projectDirectory string, mappings []migrate.Mapping) (plans []migrate.VendorPlan, err error) {
	snapshot, err := adapter.NewRootSnapshot(projectDirectory)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, snapshot.Close()) }()
	installs, err := migrate.LoadInstalls(snapshot)
	if err != nil {
		return nil, err
	}
	byIdentity := make(map[string]migrate.PackageInstall, len(installs))
	for _, install := range installs {
		byIdentity[install.TesslIdentity] = install
	}
	for _, mapping := range mappings {
		scheme, schemeErr := dependency.SourceScheme(mapping.Source)
		if schemeErr != nil {
			return nil, schemeErr
		}
		if scheme != dependency.SchemeVendor {
			continue
		}
		install, ok := byIdentity[mapping.From]
		if !ok {
			return nil, &migrate.VendorEscapeError{Reason: fmt.Sprintf("installed package %s is missing", mapping.From)}
		}
		plan, planErr := migrate.PlanVendor(snapshot, install)
		if planErr != nil {
			return nil, planErr
		}
		plans = append(plans, plan)
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].Source < plans[j].Source })
	return plans, nil
}

// planLegacyVendorStaging reports every legacy stage, including the ones that
// apply retires, so dry-run and apply describe the same tree moves.
func planLegacyVendorStaging(projectDirectory string, copies []realize.VendorTreeInstall) ([]realize.VendorTreeRetirement, []migrate.CoexistenceNote, error) {
	retirements, ambiguous, err := realize.PlanLegacyVendorRetirements(projectDirectory, copies)
	if err != nil {
		return nil, nil, classifyVendorError(projectDirectory, err)
	}
	var notes []migrate.CoexistenceNote
	for _, retirement := range retirements {
		notes = append(notes, migrate.CoexistenceNote{Code: "legacy_vendor_staging_retirement", Path: retirement.Path(),
			Detail: "matches a planned vendor package; apply moves it to .agents/.acr-recovered-vendors-<transaction-id>/"})
	}
	for _, filename := range ambiguous {
		notes = append(notes, migrate.CoexistenceNote{Code: "ambiguous_legacy_vendor_staging", Path: filename,
			Detail: "staging ownership could not be verified; review its contents before moving or removing it"})
	}
	return retirements, notes, nil
}

func classifyVendorError(projectDirectory string, err error) error {
	if err == nil {
		return nil
	}
	var missingPath *tesslplugin.DeclaredPathError
	if errors.As(err, &missingPath) {
		return recoveryError(string(manifest.CodePathNotFound), fmt.Sprintf("declared plugin %s path %s does not exist", migrate.DiagnosticToken(missingPath.Kind), migrate.DiagnosticToken(missingPath.Path)), migrate.SourcePackageRepairRemedy, err, "alternatively, map the package to a published ACR source with --map FROM=github:owner/repository[@TAG]")
	}
	var escape *migrate.VendorEscapeError
	if errors.As(err, &escape) {
		return namedError(cli.CodeVendorEscape, err.Error(), err)
	}
	var collision *vendorCollisionError
	if errors.As(err, &collision) {
		remedy := "inspect the named vendor tree and move it aside to preserve its contents, then rerun '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl") + "' with the same options"
		return recoveryError(cli.CodeVendorCollision, err.Error(), remedy, err)
	}
	var validation *manifest.ValidationErrors
	if errors.As(err, &validation) && len(validation.Issues) != 0 {
		issue := validation.Issues[0]
		code := string(issue.Code)
		return recoveryError(code, diagnostic.Escape(err.Error()), migrate.SourcePackageRepairRemedy, err, "alternatively, map the package to a published ACR source with --map FROM=github:owner/repository[@TAG]")
	}
	return err
}

func (service *Service) resolveState(ctx context.Context, projectDirectory string, existing dependency.State, mappings []migrate.Mapping, vendorPlans []migrate.VendorPlan) (dependency.State, []migrate.Mapping, error) {
	state := dependency.State{
		Project: dependency.Project{SchemaVersion: dependency.BaselineSchemaVersion, Freshness: existing.Project.Freshness, TrackRealized: existing.Project.TrackRealized, Extra: existing.Project.Extra},
		Lock:    dependency.Lockfile{SchemaVersion: dependency.BaselineSchemaVersion, Realization: existing.Lock.Realization, RealizationHash: existing.Lock.RealizationHash, Extra: existing.Lock.Extra},
	}
	if len(vendorPlans) != 0 {
		state.Project.SchemaVersion = dependency.VendorSchemaVersion
		state.Lock.SchemaVersion = dependency.VendorSchemaVersion
	}
	// A retained declaration can record a hold or a vendor source the mapped
	// set does not, and a file carrying that state may not be stamped below
	// the version that expresses it.
	if existing.Project.SchemaVersion > state.Project.SchemaVersion {
		state.Project.SchemaVersion = existing.Project.SchemaVersion
	}
	if existing.Lock.SchemaVersion > state.Lock.SchemaVersion {
		state.Lock.SchemaVersion = existing.Lock.SchemaVersion
	}
	planBySource := make(map[string]migrate.VendorPlan, len(vendorPlans))
	for _, plan := range vendorPlans {
		planBySource[plan.Source] = plan
	}
	seenSources := make(map[string]string)
	for index := range mappings {
		mapping := &mappings[index]
		if previous, exists := seenSources[mapping.Source]; exists && previous != mapping.From {
			return dependency.State{}, nil, namedError(cli.CodeMappingConflict, fmt.Sprintf("Tessl packages %s and %s both map to %s", migrate.DiagnosticToken(previous), migrate.DiagnosticToken(mapping.From), migrate.DiagnosticToken(mapping.Source)), nil)
		}
		seenSources[mapping.Source] = mapping.From
		scheme, err := dependency.SourceScheme(mapping.Source)
		if err != nil {
			return dependency.State{}, nil, err
		}
		if scheme == dependency.SchemeVendor {
			plan, ok := planBySource[mapping.Source]
			if !ok {
				return dependency.State{}, nil, namedError(cli.CodeVendorEscape, fmt.Sprintf("no source tree was found for %s", mapping.Source), nil)
			}
			mapping.Requested = "vendored"
			declaration := dependency.Declaration{Source: mapping.Source, Requested: "vendored"}
			if previous, ok := declarationBySource(existing.Project.Dependencies, mapping.Source); ok {
				// Valid vendor declarations have no hold. Keep caller extensions
				// while the mapping remains authoritative for source and request.
				declaration.Extra = previous.Extra
			}
			state.Project.Dependencies = append(state.Project.Dependencies, declaration)
			state.Lock.Dependencies = append(state.Lock.Dependencies, dependency.LockedDependency{Source: mapping.Source, Requested: "vendored", Kind: dependency.ResolutionVendor, PackageVersion: plan.Version, ContentHash: plan.ContentHash})
			continue
		}
		requested, locked, candidate, reused, err := service.resolveMapping(ctx, existing, *mapping)
		if err != nil {
			return dependency.State{}, nil, err
		}
		mapping.Requested = requested
		declaration := dependency.Declaration{Source: mapping.Source, Requested: requested}
		if previous, ok := declarationBySource(existing.Project.Dependencies, mapping.Source); ok {
			declaration.Hold = previous.Hold
			declaration.Extra = previous.Extra
			if requested == dependency.RequestedLocal {
				declaration.Path = previous.Path
			}
		}
		state.Project.Dependencies = append(state.Project.Dependencies, declaration)
		if reused {
			state.Lock.Dependencies = append(state.Lock.Dependencies, locked)
			continue
		}
		if scheme == dependency.SchemeTessl || requested == dependency.RequestedLocal {
			continue
		}
		if candidate == nil {
			release, candidateErr := service.resolver.Candidate(ctx, declaration)
			if candidateErr != nil {
				return dependency.State{}, nil, service.classifyReleaseFailure(ctx, *mapping, requested, "migrate_failed", fmt.Sprintf("resolve requested %s for %s: %s", migrate.DiagnosticToken(requested), migrate.DiagnosticToken(mapping.Source), diagnostic.Escape(candidateErr.Error())), candidateErr)
			}
			candidate = &release
		}
		resolved, err := service.resolver.ResolveAt(ctx, declaration, *candidate)
		if err != nil {
			return dependency.State{}, nil, classifyResolutionError(mapping.Source, err)
		}
		state.Lock.Dependencies = append(state.Lock.Dependencies, resolved)
	}
	retainUnmappedDependencies(existing, mappings, &state)
	sort.Slice(state.Project.Dependencies, func(i, j int) bool {
		return state.Project.Dependencies[i].Source < state.Project.Dependencies[j].Source
	})
	sort.Slice(state.Lock.Dependencies, func(i, j int) bool { return state.Lock.Dependencies[i].Source < state.Lock.Dependencies[j].Source })
	if err := validateSourceCollisions(projectDirectory, state.Project.Dependencies, seenSources); err != nil {
		return dependency.State{}, nil, err
	}
	return state, mappings, nil
}

// retainUnmappedDependencies carries every declaration and lock the Tessl
// mapping does not name into the desired state. A package the project already
// installed with ACR is not part of that mapping, and migration adds packages
// rather than replacing the project: its request, resolution, hold and
// extension fields survive byte for byte, so the run neither re-resolves it to
// a new version nor drops its realized artifacts.
//
// A vendored tree the mapping supersedes is the one exception. That source is
// replaced by the upstream one in the same run, which removes its tree, so
// retaining the declaration would re-declare a package that is on its way out.
func retainUnmappedDependencies(existing dependency.State, mappings []migrate.Mapping, state *dependency.State) {
	replaced := make(map[string]bool, 2*len(mappings))
	for _, mapping := range mappings {
		replaced[mapping.Source] = true
		replaced["vendor:"+mapping.From] = true
	}
	for _, declaration := range existing.Project.Dependencies {
		if !replaced[declaration.Source] {
			state.Project.Dependencies = append(state.Project.Dependencies, declaration)
		}
	}
	for _, locked := range existing.Lock.Dependencies {
		if !replaced[locked.Source] {
			state.Lock.Dependencies = append(state.Lock.Dependencies, locked)
		}
	}
}

func validateSourceCollisions(projectDirectory string, declarations []dependency.Declaration, mappedFrom map[string]string) error {
	const retryWithRevisedMapping = ", then repeat the original migration invocation with the revised mapping and all other original options, including --project and --vendor-unmapped if supplied"
	seen := make(map[string]string)
	for _, declaration := range declarations {
		_, identity, found := strings.Cut(declaration.Source, ":")
		if !found {
			continue
		}
		if previous, exists := seen[identity]; exists && previous != declaration.Source {
			first, second := migrate.DiagnosticToken(previous), migrate.DiagnosticToken(declaration.Source)
			fromFirst, fromSecond := mappedFrom[previous], mappedFrom[declaration.Source]
			var remedy string
			switch {
			case fromFirst != "" && fromSecond != "":
				remedy = fmt.Sprintf("revise the mapping for Tessl package %s or %s (for example with --map or --mapping-file) so the targets have distinct package names", migrate.DiagnosticToken(fromFirst), migrate.DiagnosticToken(fromSecond)) + retryWithRevisedMapping
			case fromFirst != "" || fromSecond != "":
				from := fromFirst
				if from == "" {
					from = fromSecond
				}
				remedy = fmt.Sprintf("revise the mapping for Tessl package %s to use a non-conflicting target (for example with --map or --mapping-file)", migrate.DiagnosticToken(from)) + retryWithRevisedMapping
			default:
				remedy = fmt.Sprintf("if you intend to remove one of the existing dependencies, preview uninstalling the full source %s or %s with '%s', replacing SOURCE with the complete selected source. After removing the intended dependency from that project, repeat the original migration invocation with the same options", first, second, cli.ProjectCommand(projectDirectory, "acr", "uninstall", "SOURCE", "--dry-run"))
			}
			return recoveryError(cli.CodeVendorCollision, fmt.Sprintf("%s and %s derive the same native package name", first, second), remedy, nil)
		}
		seen[identity] = declaration.Source
	}
	return nil
}

func (service *Service) resolveMapping(ctx context.Context, existing dependency.State, mapping migrate.Mapping) (string, dependency.LockedDependency, *dependency.Release, bool, error) {
	declaration, hasDeclaration := declarationBySource(existing.Project.Dependencies, mapping.Source)
	locked, hasLock := lockBySource(existing.Lock.Dependencies, mapping.Source)
	if mapping.Explicit || mapping.Requested == "latest" {
		if hasDeclaration && hasLock && declaration.Requested == mapping.Requested && locked.Requested == mapping.Requested {
			return mapping.Requested, locked, nil, true, nil
		}
		return mapping.Requested, dependency.LockedDependency{}, nil, false, nil
	}
	if hasDeclaration && hasLock && declaration.Requested == locked.Requested && dependency.TagMatchesVersion(locked.Tag, mapping.TesslVersion) {
		return declaration.Requested, locked, nil, true, nil
	}
	repository, err := dependency.ParseSource(mapping.Source)
	if err != nil {
		return "", dependency.LockedDependency{}, nil, false, err
	}
	plain, plainErr := service.github.ReleaseByTag(ctx, repository, mapping.TesslVersion)
	prefixed, prefixedErr := service.github.ReleaseByTag(ctx, repository, "v"+mapping.TesslVersion)
	plainFound := plainErr == nil
	prefixedFound := prefixedErr == nil
	if plainErr != nil && !isNotFound(plainErr) {
		return "", dependency.LockedDependency{}, nil, false, plainErr
	}
	if prefixedErr != nil && !isNotFound(prefixedErr) {
		return "", dependency.LockedDependency{}, nil, false, prefixedErr
	}
	if plainFound && prefixedFound {
		message := fmt.Sprintf("both %s and %s are release tags for %s", migrate.DiagnosticToken(mapping.TesslVersion), migrate.DiagnosticToken("v"+mapping.TesslVersion), migrate.DiagnosticToken(mapping.Source))
		remedy := "select an available release tag, then repeat the original migration with a --map value for this Tessl package using the same original FROM and SOURCE values and that tag"
		return "", dependency.LockedDependency{}, nil, false, recoveryError(cli.CodeAmbiguousTesslVersion, message, remedy, nil)
	}
	if !plainFound && !prefixedFound {
		message := fmt.Sprintf("neither %s nor %s is a release tag for %s", migrate.DiagnosticToken(mapping.TesslVersion), migrate.DiagnosticToken("v"+mapping.TesslVersion), migrate.DiagnosticToken(mapping.Source))
		return "", dependency.LockedDependency{}, nil, false, service.classifyReleaseFailure(ctx, mapping, mapping.TesslVersion, cli.CodeTesslVersionUnavailable, message, plainErr)
	}
	if prefixedFound {
		return prefixed.Tag, dependency.LockedDependency{}, &prefixed, false, nil
	}
	return plain.Tag, dependency.LockedDependency{}, &plain, false, nil
}

func compatibleProjectState(projectDirectory string, existing, desired dependency.State, mappings ...migrate.Mapping) error {
	if len(existing.Project.Agents) != 0 && !reflect.DeepEqual(sortedStrings(existing.Project.Agents), sortedStrings(desired.Project.Agents)) {
		return &Error{Code: cli.CodeProjectStateConflict, Message: "existing agents.yaml selects different agents; reconcile it before migration", TextMessage: "existing agents.yaml selects different agents\nreconcile it before migration"}
	}
	if err := declarationConflict(projectDirectory, existing.Project.Dependencies, desired.Project.Dependencies, mappings); err != nil {
		return err
	}
	if !locksRetained(existing.Lock.Dependencies, desired.Lock.Dependencies) {
		return &Error{Code: cli.CodeProjectStateConflict, Message: "existing registry.lock disagrees with the Tessl mapping; reconcile it before migration", TextMessage: "existing registry.lock disagrees with the Tessl mapping\nreconcile it before migration"}
	}
	return nil
}

func (service *Service) buildReport(ctx context.Context, projectDirectory string, inventory migrate.Report, mappings []migrate.Mapping, state dependency.State, result realizeapp.Result, dryRun bool) (migrate.MigrationReport, error) {
	encodedLedger, err := realize.EncodeLedger(result.Plan.NextLedger)
	if err != nil {
		return migrate.MigrationReport{}, err
	}
	state.Lock.Realization = encodedLedger
	report := migrate.MigrationReport{
		SchemaVersion: migrate.MigrationReportSchemaVersion, DryRun: dryRun, Wrote: !dryRun && result.Plan.HasChanges(), Mode: "coexistence",
		Mappings: append([]migrate.Mapping(nil), mappings...), Project: state.Project, Lock: state.Lock,
		Plan: migrate.MigrationPlan{LedgerChanged: result.Plan.LedgerChanged},
	}
	var toolOwned, tesslOwned, unmanaged ownershipBucket
	for _, operation := range result.Plan.Operations {
		row := migrate.MigrationOperation{Kind: string(operation.Kind), Path: filepath.ToSlash(operation.Path)}
		if operation.Kind == realize.OperationRemove {
			switch {
			case operation.DeletesFile():
				row.Effect = "delete-file"
			case operation.BeforeHash == operation.AfterHash:
				row.Effect = "drop-ownership"
			default:
				row.Effect = "remove-managed-content"
			}
		}
		report.Plan.Operations = append(report.Plan.Operations, row)
		if operation.Kind != realize.OperationPreserve {
			toolOwned.add(migrate.OwnershipRecord{Path: filepath.ToSlash(operation.Path), Kind: "path"})
		}
	}
	for _, target := range result.Plan.NextLedger.Targets {
		for _, entry := range target.Entries {
			toolOwned.add(migrate.OwnershipRecord{Path: target.Path, Kind: string(entry.ArtifactKind), ID: entry.ArtifactID, Package: entry.Source})
		}
	}
	toolOwned.add(migrate.OwnershipRecord{Path: dependency.ProjectFilename, Kind: "state"})
	toolOwned.add(migrate.OwnershipRecord{Path: dependency.LockFilename, Kind: "state"})
	tesslOwned.add(migrate.OwnershipRecord{Path: "tessl.json", Kind: "manifest"})
	for _, pkg := range inventory.Packages {
		tesslOwned.add(migrate.OwnershipRecord{Path: ".tessl/plugins/" + pkg.TesslIdentity, Kind: "package", Package: pkg.TesslIdentity})
		for _, artifact := range pkg.Artifacts {
			for _, native := range artifact.Natives {
				tesslOwned.add(migrate.OwnershipRecord{Path: native, Kind: artifact.Kind, ID: artifact.ID, Package: pkg.TesslIdentity})
			}
		}
	}
	for _, record := range inventory.Unmapped {
		tesslOwned.add(migrate.OwnershipRecord{Path: record.Path, Kind: "path", Reason: record.Reason})
	}
	for _, record := range inventory.Preserved {
		unmanaged.add(migrate.OwnershipRecord{Path: record.Path, Kind: "fragment", Reason: record.Reason})
	}
	if err := addTesslHostOwnership(projectDirectory, inventory, &tesslOwned); err != nil {
		return migrate.MigrationReport{}, err
	}
	report.ToolOwned = toolOwned.records
	report.TesslOwned = tesslOwned.records
	report.Unmanaged = unmanaged.records

	tesslEffective := migrate.FromInventory(inventory)
	var acrEffective migrate.EffectiveSet
	acrNatives := make(map[migrate.EffectiveKey][]string)
	for _, mapping := range mappings {
		locked, ok := lockBySource(state.Lock.Dependencies, mapping.Source)
		if !ok {
			continue
		}
		materialized, cleanup, err := service.resolver.MaterializeLockedAt(ctx, projectDirectory, locked)
		if err != nil {
			return migrate.MigrationReport{}, classifyResolutionError(mapping.Source, err)
		}
		set, effectiveErr := migrate.FromPackage(mapping.From, adapter.Package{Source: mapping.Source, Root: os.DirFS(materialized.Root), Manifest: materialized.Manifest})
		cleanupErr := cleanup()
		if effectiveErr != nil || cleanupErr != nil {
			return migrate.MigrationReport{}, errors.Join(effectiveErr, cleanupErr)
		}
		acrEffective = append(acrEffective, set...)
		for _, item := range set {
			artifactID := item.ID
			if item.Kind == "hook" {
				artifactID = item.ArtifactID
			}
			for _, target := range result.Plan.NextLedger.Targets {
				for _, entry := range target.Entries {
					if entry.Source != mapping.Source {
						continue
					}
					if (item.Kind == "rule" && entry.ArtifactKind == realize.ArtifactManagedBlock) || (item.Kind != "rule" && entry.ArtifactID == artifactID) {
						acrNatives[item.EffectiveKey] = appendUniqueString(acrNatives[item.EffectiveKey], target.Path)
					}
				}
			}
		}
	}
	acrEffective = acrEffective.WithNatives(acrNatives)
	report.EffectiveDiffs = migrate.CompareEffective(tesslEffective, acrEffective)
	addCoverageNotes(&report, inventory)
	addFinalizationNotes(&report, inventory)
	addDuplicateEffectNotes(&report, inventory, result.Plan.NextLedger)
	addTransactionNotes(&report, result.Plan.TransactionNotes)
	if err := addGitignoreNotes(projectDirectory, &report); err != nil {
		return migrate.MigrationReport{}, err
	}
	report.FinalizationReady = finalizationReady(inventory, report.EffectiveDiffs, migrate.AcceptedSet{})
	if err := validateOwnershipPartition(report); err != nil {
		return migrate.MigrationReport{}, err
	}
	migrate.SortMigrationReport(&report)
	return report, nil
}

func appendUniqueString(values []string, value string) []string {
	for _, existing := range values {
		if existing == value {
			return values
		}
	}
	return append(values, value)
}

func validateOwnershipPartition(report migrate.MigrationReport) error {
	seen := make(map[string]string)
	for bucket, records := range map[string][]migrate.OwnershipRecord{
		"toolOwned": report.ToolOwned, "tesslOwned": report.TesslOwned, "unmanaged": report.Unmanaged,
	} {
		for _, record := range records {
			key := record.Path + "\x00" + record.Kind + "\x00" + record.ID + "\x00" + record.Package
			if previous, exists := seen[key]; exists && previous != bucket {
				return fmt.Errorf("ownership partition assigns %s to both %s and %s", record.Path, previous, bucket)
			}
			seen[key] = bucket
		}
	}
	return nil
}

func addTesslHostOwnership(projectDirectory string, inventory migrate.Report, tesslOwned *ownershipBucket) error {
	candidates := []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md", ".gitignore", ".claude/settings.json", ".codex/config.toml", ".cursor/hooks.json", ".gemini/settings.json", ".github/hooks/tessl.json"}
	for _, candidate := range candidates {
		content, err := os.ReadFile(filepath.Join(projectDirectory, filepath.FromSlash(candidate)))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read Tessl host %q: %w", candidate, diagnostic.OpaqueError(err))
		}
		text := string(content)
		if strings.Contains(text, "<!-- tessl-managed -->") {
			tesslOwned.add(migrate.OwnershipRecord{Path: candidate, Kind: "managed-span", ID: "tessl-managed"})
		}
		if strings.Contains(text, "# === Tessl-generated artifacts (managed by ") {
			tesslOwned.add(migrate.OwnershipRecord{Path: candidate, Kind: "managed-span", ID: "tessl-gitignore"})
		}
		if strings.Contains(text, "tessl hook run") {
			tesslOwned.add(migrate.OwnershipRecord{Path: candidate, Kind: "structured-entry", ID: "tessl-dispatcher"})
		}
		if isNativeHookHost(candidate) && pluginPathHook(content, projectDirectory, inventory) {
			tesslOwned.add(migrate.OwnershipRecord{Path: candidate, Kind: "structured-entry", ID: "tessl-plugin-path-hook"})
		}
	}
	return nil
}

func isNativeHookHost(path string) bool {
	switch path {
	case ".claude/settings.json", ".codex/config.toml", ".cursor/hooks.json", ".gemini/settings.json", ".github/hooks/tessl.json":
		return true
	default:
		return false
	}
}

func pluginPathHook(content []byte, projectDirectory string, inventory migrate.Report) bool {
	var document map[string]any
	if err := json.Unmarshal(content, &document); err != nil {
		if err := toml.Unmarshal(content, &document); err != nil {
			return false
		}
	}
	return hookTreeHasPluginScript(document["hooks"], projectDirectory, inventory)
}

func hookTreeHasPluginScript(value any, projectDirectory string, inventory migrate.Report) bool {
	switch node := value.(type) {
	case map[string]any:
		if command, ok := node["command"].(string); ok {
			if script := hookScript(command, stringArguments(node["args"])); script != "" && installedPluginScript(script, projectDirectory, inventory) {
				return true
			}
		}
		for _, child := range node {
			if hookTreeHasPluginScript(child, projectDirectory, inventory) {
				return true
			}
		}
	case []any:
		for _, child := range node {
			if hookTreeHasPluginScript(child, projectDirectory, inventory) {
				return true
			}
		}
	}
	return false
}

func hookScript(command string, args []string) string {
	trimmed := strings.TrimSpace(command)
	if trimmed == "bash" || trimmed == "sh" {
		if len(args) == 0 {
			return ""
		}
		return args[0]
	}
	for _, interpreter := range []string{"bash", "sh"} {
		if rest, found := strings.CutPrefix(trimmed, interpreter+" "); found {
			return firstCommandToken(rest)
		}
	}
	return firstCommandToken(trimmed)
}

func firstCommandToken(command string) string {
	command = strings.TrimSpace(command)
	if command == "" {
		return ""
	}
	if command[0] == '\'' || command[0] == '"' {
		quote := command[0]
		if end := strings.IndexByte(command[1:], quote); end >= 0 {
			return command[1 : end+1]
		}
		return ""
	}
	if fields := strings.Fields(command); len(fields) != 0 {
		return fields[0]
	}
	return ""
}

func stringArguments(value any) []string {
	if values, ok := value.([]string); ok {
		return append([]string(nil), values...)
	}
	items, ok := value.([]any)
	if !ok {
		return nil
	}
	result := make([]string, 0, len(items))
	for _, item := range items {
		text, ok := item.(string)
		if !ok {
			return nil
		}
		result = append(result, text)
	}
	return result
}

func installedPluginScript(script, projectDirectory string, inventory migrate.Report) bool {
	index := strings.Index(filepath.ToSlash(script), ".tessl/plugins/")
	if index < 0 {
		return false
	}
	relative := filepath.ToSlash(script)[index:]
	for _, pkg := range inventory.Packages {
		prefix := ".tessl/plugins/" + pkg.TesslIdentity + "/"
		if !strings.HasPrefix(relative, prefix) {
			continue
		}
		info, err := os.Lstat(filepath.Join(projectDirectory, filepath.FromSlash(relative)))
		return err == nil && info.Mode().IsRegular()
	}
	return false
}

func addFinalizationNotes(report *migrate.MigrationReport, inventory migrate.Report) {
	for _, record := range inventory.Ambiguous {
		report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: "ambiguous", Path: record.Path, Detail: record.Reason})
	}
	for _, record := range inventory.Unsupported {
		report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: "unsupported", Path: record.Path, Detail: record.Reason})
	}
	for _, pkg := range inventory.Packages {
		for _, artifact := range pkg.Artifacts {
			if len(artifact.Lossy) != 0 {
				report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: "lossy", Path: pkg.TesslIdentity + "/" + artifact.Kind + "/" + artifact.ID, Detail: strings.Join(artifact.Lossy, ", ")})
			}
			if artifact.Classification == "ambiguous" || artifact.Classification == "unsupported" {
				report.Notes = append(report.Notes, artifactClassificationNote(pkg.TesslIdentity, artifact))
			}
		}
	}
}

func artifactClassificationNote(packageID string, artifact migrate.ArtifactReport) migrate.CoexistenceNote {
	return migrate.CoexistenceNote{
		Code:   artifact.Classification,
		Path:   packageID + "/" + artifact.Kind + "/" + artifact.ID,
		Detail: artifact.Reason,
		Remedy: artifact.Remedy,
	}
}

// sharedSurfaceDeclared reports whether this project should own the shared
// skill surface. Migration declares it when Tessl already wrote one, so the
// links have an ACR equivalent to be retired against; acr init never does.
// A project that already declares it keeps the declaration.
//
// A surface whose own directory is a symbolic link never reaches here:
// migrate.RefuseSymlinkedSharedSurface fails the inventory first.
func sharedSurfaceDeclared(existing dependency.State, inventory migrate.Report) bool {
	if existing.Project.SharedSkills {
		return true
	}
	for _, entry := range inventory.SharedSkills {
		if entry.Disposition != migrate.SharedSkillUser {
			return true
		}
	}
	return false
}

func selectedAgents(inventory migrate.Report) []string {
	var result []string
	for _, agent := range inventory.Agents {
		if agent.Covered {
			result = append(result, agent.ID)
		}
	}
	sort.Strings(result)
	return result
}

func addCoverageNotes(report *migrate.MigrationReport, inventory migrate.Report) {
	for _, agent := range inventory.Agents {
		if !agent.Covered {
			report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: "uncovered-agent", Agent: agent.ID, Artifacts: len(agent.Evidence), Paths: append([]string(nil), agent.Evidence...)})
		}
	}
}

func addDuplicateEffectNotes(report *migrate.MigrationReport, inventory migrate.Report, ledger realize.Ledger) {
	events := make(map[string]string)
	for _, pkg := range inventory.Packages {
		for _, artifact := range pkg.Artifacts {
			if artifact.Kind == "hook" && artifact.Event != "" {
				events[artifact.Event] = "tessl hook run --event=" + artifact.Event
			}
		}
	}
	seen := make(map[string]bool)
	for _, target := range ledger.Targets {
		for _, entry := range target.Entries {
			event := eventFromSourcePath(entry.SourcePath)
			if tesslCommand, ok := events[event]; ok && !seen[event] {
				report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: "duplicate-effect", Event: event, Tessl: tesslCommand, ACR: target.Path})
				seen[event] = true
			}
		}
	}
}

func addTransactionNotes(report *migrate.MigrationReport, notes []realize.TransactionNote) {
	for _, note := range notes {
		report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: note.Code, Path: note.Path, Detail: note.Message})
	}
}

func addGitignoreNotes(projectDirectory string, report *migrate.MigrationReport) error {
	return addGitignoreNotesWith(projectDirectory, report, runGitCheckIgnore)
}

type gitCheckIgnoreRunner func(string, string) ([]byte, []byte, error)

func runGitCheckIgnore(projectDirectory, target string) ([]byte, []byte, error) {
	var stdout bytes.Buffer
	var stderr bytes.Buffer
	command := exec.Command("git", "check-ignore", "-v", "-z", "--no-index", "--stdin")
	command.Dir = projectDirectory
	command.Stdin = strings.NewReader(target + "\x00")
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func addGitignoreNotesWith(projectDirectory string, report *migrate.MigrationReport, checkIgnore gitCheckIgnoreRunner) error {
	if _, err := os.Lstat(filepath.Join(projectDirectory, ".git")); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect project Git metadata: %w", diagnostic.OpaqueError(err))
	}
	for _, target := range []string{dependency.ProjectFilename, dependency.LockFilename, ".claude/settings.json", ".codex/config.toml", ".cursor/hooks.json"} {
		stdout, stderr, err := checkIgnore(projectDirectory, target)
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
				continue
			}
			return fmt.Errorf("inspect Git ignore status for %q: %w: %s", target, diagnostic.OpaqueError(err), diagnostic.OpaqueError(errors.New(strings.TrimSpace(string(stderr)))))
		}
		// Verbose Git output also includes matches that re-include a path.
		source, line, ignores, ok := realize.ParseCheckIgnore(stdout)
		ignoredBy := strings.TrimSpace(string(stdout))
		if ok {
			if !ignores {
				continue
			}
			ignoredBy = filepath.ToSlash(source) + ":" + line
		}
		report.Notes = append(report.Notes, migrate.CoexistenceNote{Code: "gitignored_state", Path: target, IgnoredBy: ignoredBy})
	}
	return nil
}

// hasUnacceptedLossy reports a lossy artifact whose reviewed change no
// acceptance covers. An accepted one stays lossy, stays reported, and stops
// blocking.
func hasUnacceptedLossy(inventory migrate.Report, accepted migrate.AcceptedSet) bool {
	for _, pkg := range inventory.Packages {
		for _, artifact := range pkg.Artifacts {
			if len(artifact.Lossy) != 0 && !accepted.Covers(pkg.TesslIdentity, artifact.Kind, artifact.ID) {
				return true
			}
		}
	}
	return false
}

// hasUnacceptedDiff reports an effective difference no acceptance covers.
func hasUnacceptedDiff(diffs []migrate.EffectiveDiff, accepted migrate.AcceptedSet) bool {
	for _, diff := range diffs {
		if !accepted.Covers(diff.Package, diff.Kind, diff.ID) {
			return true
		}
	}
	return false
}

func hasUncovered(inventory migrate.Report) bool {
	for _, agent := range inventory.Agents {
		if !agent.Covered {
			return true
		}
	}
	return false
}

func hasAmbiguousArtifact(inventory migrate.Report) bool {
	return hasArtifactClassification(inventory, "ambiguous")
}

// hasUnsupportedArtifact reports an installed artifact ACR cannot realize. It
// is consulted independently of the effective comparison, so an unknown hook
// event is refused on its classification rather than on whichever difference
// reason its missing evidence produced.
func hasUnsupportedArtifact(inventory migrate.Report) bool {
	return hasArtifactClassification(inventory, "unsupported")
}

func hasArtifactClassification(inventory migrate.Report, classification string) bool {
	for _, pkg := range inventory.Packages {
		for _, artifact := range pkg.Artifacts {
			if artifact.Classification == classification {
				return true
			}
		}
	}
	return false
}

// finalizationReady reports whether every artifact-level gate is satisfied.
// Acceptance answers only the difference and lossy gates; project ambiguity,
// artifact ambiguity, unsupported artifacts, and uncovered agents are outside
// its reach.
func finalizationReady(inventory migrate.Report, diffs []migrate.EffectiveDiff, accepted migrate.AcceptedSet) bool {
	return !hasUnacceptedDiff(diffs, accepted) && len(inventory.Ambiguous) == 0 &&
		!hasAmbiguousArtifact(inventory) && !hasUnsupportedArtifact(inventory) &&
		!hasUnacceptedLossy(inventory, accepted) && !hasUncovered(inventory)
}

func eventFromSourcePath(sourcePath string) string {
	base := strings.TrimSuffix(filepath.Base(sourcePath), filepath.Ext(sourcePath))
	return strings.ReplaceAll(base, "_", "-")
}

// ownershipBucket retains first-seen order before the report's existing sort.
type ownershipBucket struct {
	records []migrate.OwnershipRecord
	seen    map[migrate.OwnershipRecord]struct{}
}

func (bucket *ownershipBucket) add(record migrate.OwnershipRecord) {
	if _, exists := bucket.seen[record]; exists {
		return
	}
	if bucket.seen == nil {
		bucket.seen = make(map[migrate.OwnershipRecord]struct{})
	}
	bucket.seen[record] = struct{}{}
	bucket.records = append(bucket.records, record)
}

func declarationBySource(values []dependency.Declaration, source string) (dependency.Declaration, bool) {
	for _, value := range values {
		if value.Source == source {
			return value, true
		}
	}
	return dependency.Declaration{}, false
}

func lockBySource(values []dependency.LockedDependency, source string) (dependency.LockedDependency, bool) {
	for _, value := range values {
		if value.Source == source {
			return value, true
		}
	}
	return dependency.LockedDependency{}, false
}

// declarationConflict retains the existing refusal predicate and identifies
// its first disagreement. A mapping override keeps the caller's current pin;
// dropping a declaration requires an explicit uninstall, including for vendor
// sources whose install/update commands do not support direct mutation.
func declarationConflict(projectDirectory string, existing, desired []dependency.Declaration, mappings []migrate.Mapping) error {
	for _, declaration := range existing {
		other, ok := declarationBySource(desired, declaration.Source)
		if ok && declaration.Requested == other.Requested {
			continue
		}
		message := fmt.Sprintf("agents.yaml declares %s with requested %s, but the Tessl mapping removes that source", migrate.DiagnosticToken(declaration.Source), migrate.DiagnosticToken(declaration.Requested))
		extra := ""
		remedy := fmt.Sprintf("if removing this dependency is intended, preview '%s', replacing SOURCE with the complete source value from the conflicting agents.yaml dependency. After review, remove --dry-run to uninstall, then retry the migration with the same options", cli.ProjectCommand(projectDirectory, "acr", "uninstall", "SOURCE", "--dry-run"))
		if !ok {
			for _, mapping := range mappings {
				if declaration.Source == "vendor:"+mapping.From {
					message = fmt.Sprintf("agents.yaml declares %s with requested %s, but the Tessl mapping replaces it with %s requested %s", migrate.DiagnosticToken(declaration.Source), migrate.DiagnosticToken(declaration.Requested), migrate.DiagnosticToken(mapping.Source), migrate.DiagnosticToken(mapping.Requested))
					break
				}
			}
		}
		if ok {
			message = fmt.Sprintf("agents.yaml declares %s with requested %s, but the Tessl mapping requires requested %s", migrate.DiagnosticToken(declaration.Source), migrate.DiagnosticToken(declaration.Requested), migrate.DiagnosticToken(other.Requested))
			remedy = "to adopt the mapping, edit the conflicting agents.yaml dependency: set requested to the original requested value selected by the Tessl mapping"
			if declaration.Hold != nil && other.Requested != "latest" {
				remedy += " and remove its hold"
			}
			extra = "remove only that source's dependency entry from .agents/registry.lock, then repeat the original migration with the same options"
			for _, mapping := range mappings {
				if mapping.Source == declaration.Source && strings.HasPrefix(mapping.Source, "github:") {
					remedy = "to keep the existing request, repeat the original migration with a --map value using the original Tessl package identity, the complete source from the conflicting agents.yaml dependency, and that dependency’s existing requested value"
					extra = "keep the other original migration options"
					break
				}
			}
		}
		if extra != "" {
			return recoveryError(cli.CodeProjectStateConflict, message, remedy, nil, extra)
		}
		return recoveryError(cli.CodeProjectStateConflict, message, remedy, nil)
	}
	return nil
}

// locksRetained reports whether every existing resolution survives byte for
// byte. A dropped or re-resolved lock reinstalls a package the migration was
// never asked to touch.
func locksRetained(existing, desired []dependency.LockedDependency) bool {
	for _, locked := range existing {
		other, ok := lockBySource(desired, locked.Source)
		if !ok || !reflect.DeepEqual(locked, other) {
			return false
		}
	}
	return true
}

func sortedStrings(values []string) []string {
	result := append([]string(nil), values...)
	sort.Strings(result)
	return result
}

func isNotFound(err error) bool {
	var remote *dependency.RemoteError
	return errors.As(err, &remote) && remote.StatusCode == 404
}

// releaseAvailabilityProber is the evidence surface the production GitHub
// client implements. A double without it leaves a release-lookup 404
// unclassified, which is the behaviour every existing caller already has.
type releaseAvailabilityProber interface {
	InspectReleaseAvailability(context.Context, dependency.Repository) (dependency.ReleaseAvailability, error)
	RepositoryReadable(context.Context, dependency.Repository) (bool, error)
}

// classifyReleaseFailure keeps accessibility and publication evidence until
// recovery is selected. Failed or unavailable inspection preserves the lookup
// refusal and the CLI's retry guidance without claiming release availability.
func (service *Service) classifyReleaseFailure(ctx context.Context, mapping migrate.Mapping, requested, code, message string, cause error) error {
	prober, ok := service.github.(releaseAvailabilityProber)
	if !ok || !isNotFound(cause) {
		return namedError(code, message, cause)
	}
	repository, parseErr := dependency.ParseSource(mapping.Source)
	if parseErr != nil {
		const format = "%s\nrelease availability could not be inspected: invalid source %s\nuse github:owner/repository with lowercase canonical names"
		source := migrate.DiagnosticToken(mapping.Source)
		return &Error{Code: code, Message: diagnostic.Messagef(false, format, message, source), TextMessage: diagnostic.Textf(format, message, source), Cause: errors.Join(cause, parseErr)}
	}
	var availability dependency.ReleaseAvailability
	var probeErr error
	if requested == "latest" {
		// The latest request already failed; only accessibility remains to probe.
		availability.Accessible, probeErr = prober.RepositoryReadable(ctx, repository)
	} else {
		availability, probeErr = prober.InspectReleaseAvailability(ctx, repository)
	}
	if probeErr != nil {
		return namedError(code, message+fmt.Sprintf("; release availability could not be inspected for %s: %s", migrate.DiagnosticToken(repository.String()), diagnostic.Escape(probeErr.Error())), errors.Join(cause, probeErr))
	}
	if !availability.Accessible {
		return recoveryError(code, message, "verify the repository source; if it is private, authenticate with gh auth login, then repeat the original migration with the same options", cause)
	}
	if availability.Stable {
		return recoveryError(code, message, "select an available release tag, then repeat the original migration with a --map value for this Tessl package using the same original FROM and SOURCE values and that tag", cause)
	}
	detail := ""
	if requested != "latest" {
		if !mapping.Explicit {
			detail = fmt.Sprintf("Tessl version %s (tags %s and %s)", migrate.DiagnosticToken(requested), migrate.DiagnosticToken(requested), migrate.DiagnosticToken("v"+requested))
		} else {
			detail = fmt.Sprintf("requested tag %s", migrate.DiagnosticToken(requested))
		}
	}
	return sourceNotPublished(mapping.Source, detail, cause)
}

var sourceNotPublishedRemedy = "In the producer repository, run '" + cli.ProjectCommand(".", "acr", "migrate", "tessl-plugin") + "' and publish a stable release with '" + cli.ProjectCommand(".", "acr", "publish") + "'. Then repeat the original consumer migration with its project and mapping options."

// sourceNotPublished names a readable repository that publishes no stable
// release. Drafts and prereleases are not stable releases, so a repository
// holding only those reports this too. detail, when set, names what the
// mapping asked for, so the message says what the missing release blocks.
func sourceNotPublished(source, detail string, cause error) error {
	message := migrate.DiagnosticToken(source) + " has no published stable release: the repository is readable with the credentials in use, but GitHub reports no non-draft, non-prerelease release"
	if detail != "" {
		message += ", so " + detail + " cannot resolve"
	}
	return recoveryError(cli.CodeSourceNotPublished, message, sourceNotPublishedRemedy, cause)
}

func classifyResolutionError(source string, err error) error {
	if strings.Contains(err.Error(), "agent-plugin.yaml") || strings.Contains(err.Error(), "package manifest") {
		return recoveryError(cli.CodeSourceNotAPackage, fmt.Sprintf("%s is not an ACR package: %s", migrate.DiagnosticToken(source), diagnostic.Escape(err.Error())), sourceNotPublishedRemedy, err)
	}
	return err
}

func namedError(code, message string, cause error) error {
	return &Error{Code: code, Message: message, Cause: cause}
}

func recoveryError(code, message, remedy string, cause error, extra ...string) error {
	lines := append([]string{message, remedy}, extra...)
	return &Error{Code: code, Message: strings.Join(lines, "; "), TextMessage: strings.Join(escapedLines(lines), "\n"), Cause: cause, Remedy: strings.Join(lines[1:], "; "), Actionable: true}
}

func escapedLines(lines []string) []string {
	result := make([]string, len(lines))
	for i, line := range lines {
		result[i] = diagnostic.Escape(line)
	}
	return result
}
