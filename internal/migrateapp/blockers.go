package migrateapp

import (
	"fmt"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
)

// Coverage blocker codes. Each names one gate finalizationReady consults, so
// exit 4 reports which one fired instead of leaving the operator to diff two
// runs.
const (
	blockerUncoveredAgent   = "uncovered-agent"
	blockerAmbiguousPath    = "ambiguous-path"
	blockerAmbiguousArtifac = "ambiguous-artifact"
	blockerLossyArtifact    = "lossy-artifact"
	blockerEffectiveDiff    = "effective-diff"
	blockerAcceptanceStale  = "acceptance-stale"
	blockerUnsupportedArtif = "unsupported-artifact"

	// Refusals raised after planning, each naming the gate that actually fired.
	blockerPendingCoexistence = "pending-coexistence"
	blockerUntrackedState     = "untracked-finalization-state"
	blockerFinalizationFailed = "finalization-failed"
	blockerPlanFailed         = "finalization-plan-failed"
	blockerRecoveryConflict   = "finalization-recovery-conflict"
)

// coverageBlockers turns every condition finalizationReady refuses on into a
// named blocker carrying its remedy.
//
// accepted suppresses exactly the two blockers a reviewed-change acceptance
// answers, artifact by artifact: the artifact's own lossy report and its
// effective difference. Every other gate here is untouched by acceptance.
// reviewable is the offered token's coverage. CompareEffective reports at
// most one difference per artifact, so that coverage also scopes the remedy.
func coverageBlockers(projectDirectory string, inventory migrate.Report, diffs []migrate.EffectiveDiff, accepted, reviewable migrate.AcceptedSet, token string) []migrate.Blocker {
	var blockers []migrate.Blocker
	accept := "'" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize", "--accept-reviewed-changes", token) + "'"
	for _, agent := range inventory.Agents {
		if agent.Covered {
			continue
		}
		blockers = append(blockers, migrate.Blocker{
			Code: blockerUncoveredAgent, ID: agent.ID, Detail: "evidence: " + strings.Join(agent.Evidence, ", "),
			Remedy: "if you no longer use this package, remove its Tessl-generated native output outside the Tessl installation, then rerun " + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize") + "; otherwise keep Tessl installed and do not finalize",
		})
	}
	for _, record := range inventory.Ambiguous {
		blockers = append(blockers, migrate.Blocker{
			Code: blockerAmbiguousPath, Path: record.Path, Detail: record.Reason,
			Remedy: fmt.Sprintf("resolve the reported path %s by hand so ACR can prove who owns it, then re-run '%s'", migrate.DiagnosticToken(record.Path), cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize")),
		})
	}
	for _, pkg := range inventory.Packages {
		for _, artifact := range pkg.Artifacts {
			id := pkg.TesslIdentity + "/" + artifact.Kind + "/" + artifact.ID
			// An artifact ACR does not understand is refused on its own
			// evidence, never through whichever comparison reason its
			// unknown shape happened to produce. Acceptance covers a
			// reviewed change; there is no reviewed change here.
			if artifact.Classification == "unsupported" {
				blockers = append(blockers, migrate.Blocker{
					Code: blockerUnsupportedArtif, Kind: artifact.Kind, ID: id,
					Detail: "ACR has no equivalent for this artifact",
					Remedy: "keep Tessl installed and do not finalize; to finalize, remove this unsupported artifact in the source package, reinstall or update through Tessl, then rerun " + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize"),
				})
				continue
			}
			if len(artifact.Lossy) != 0 && !accepted.Covers(pkg.TesslIdentity, artifact.Kind, artifact.ID) {
				remedy := "keep Tessl installed and do not finalize; to finalize, remove this lossy artifact in the source package, reinstall or update through Tessl, then rerun " + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize")
				if reviewable.Covers(pkg.TesslIdentity, artifact.Kind, artifact.ID) {
					remedy = "to finalize without it, accept the reviewed change with " + accept + "; to keep it, keep Tessl installed"
				}
				blockers = append(blockers, migrate.Blocker{
					Code: blockerLossyArtifact, Kind: artifact.Kind, ID: id, Detail: strings.Join(artifact.Lossy, ", "), Remedy: remedy,
				})
			}
			if artifact.Classification == "ambiguous" {
				blockers = append(blockers, migrate.Blocker{
					Code: blockerAmbiguousArtifac, Kind: artifact.Kind, ID: id,
					Remedy: "resolve the reported ambiguity in the source package or its native output, reinstall or regenerate through Tessl as needed, then rerun " + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize"),
				})
			}
		}
	}
	for _, diff := range diffs {
		if accepted.Covers(diff.Package, diff.Kind, diff.ID) {
			continue
		}
		const cause = "ACR's realization differs from Tessl's for this artifact"
		remedy := "reconcile the difference before finalizing"
		if reviewable.Covers(diff.Package, diff.Kind, diff.ID) {
			remedy += ", or accept the reviewed change with " + accept
		}
		blockers = append(blockers, migrate.Blocker{
			Code: blockerEffectiveDiff, Kind: diff.Kind, ID: diff.Package + "/" + diff.Kind + "/" + diff.ID, Detail: diff.Reason,
			Remedy: cause + "; " + remedy, DisplayRemedy: cause + "\n" + remedy,
		})
	}
	return blockers
}

// staleAcceptanceBlocker refuses evidence that does not describe this project.
// offered is the bundle the run itself computed, so an empty token means the
// project has nothing to accept and any token supplied against it is stale.
func staleAcceptanceBlocker(projectDirectory string, offered migrate.Acceptance) migrate.Blocker {
	detail := "the reviewed evidence changed after this token was issued"
	remedy := "re-run '" + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize", "--dry-run") + "' to review the current changes, then pass the acceptance token it reports to --accept-reviewed-changes"
	if offered.Token == "" {
		detail = "this project has no reviewed difference to accept"
		remedy = "rerun " + cli.ProjectCommand(projectDirectory, "acr", "migrate", "tessl", "--finalize") + " without --accept-reviewed-changes; this project has no reviewed difference to accept"
	}
	return migrate.Blocker{
		Code: blockerAcceptanceStale, Detail: detail,
		Remedy: remedy,
	}
}
