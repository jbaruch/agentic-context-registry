package migrate

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const (
	classMigratable  = "migratable"
	classUnmapped    = "unmapped"
	classAmbiguous   = "ambiguous"
	classUnsupported = "unsupported"

	kindRule  = "rule"
	kindSkill = "skill"
	kindHook  = "hook"
)

// Report is the schemaVersion 2 Tessl inventory consumed by #2 and #8.
// SharedSkills and MCP carry per-entry evidence for the two surfaces whose
// coverage is computed rather than declared.
type Report struct {
	SchemaVersion int                `json:"schemaVersion"`
	DryRun        bool               `json:"dryRun"`
	Wrote         bool               `json:"wrote"`
	Agents        []AgentCoverage    `json:"agents"`
	Packages      []PackageReport    `json:"packages"`
	SharedSkills  []SharedSkillEntry `json:"sharedSkills"`
	MCP           []MCPEntry         `json:"mcp"`
	Preserved     []PathRecord       `json:"preserved"`
	Unmapped      []PathRecord       `json:"unmapped"`
	Ambiguous     []PathRecord       `json:"ambiguous"`
	Unsupported   []PathRecord       `json:"unsupported"`
}

// AgentCoverage records whether ACR can realize one Tessl native tree.
type AgentCoverage struct {
	ID       string   `json:"id"`
	Covered  bool     `json:"covered"`
	Evidence []string `json:"evidence"`
}

// PackageReport is one installed Tessl package and its classified artifacts.
type PackageReport struct {
	Name             string           `json:"name"`
	TesslIdentity    string           `json:"tesslIdentity"`
	Version          string           `json:"version"`
	Manifest         string           `json:"manifest"`
	PackageMapping   string           `json:"packageMapping"`
	MappingCandidate string           `json:"mappingCandidate"`
	Artifacts        []ArtifactReport `json:"artifacts"`
	Reason           string           `json:"reason,omitempty"`
	Remedy           string           `json:"remedy,omitempty"`
}

// ArtifactReport is one logical artifact independent of native filenames.
type ArtifactReport struct {
	ID             string            `json:"id"`
	Kind           string            `json:"kind"`
	Classification string            `json:"classification"`
	Activation     *ActivationReport `json:"activation,omitempty"`
	Event          string            `json:"event,omitempty"`
	Digest         string            `json:"digest,omitempty"`
	Lossy          []string          `json:"lossy,omitempty"`
	Natives        []string          `json:"natives,omitempty"`
	Reason         string            `json:"reason,omitempty"`
	Remedy         string            `json:"remedy,omitempty"`
}

// ActivationReport is the #4 rule activation after Tessl frontmatter mapping.
type ActivationReport struct {
	Mode  string   `json:"mode"`
	Paths []string `json:"paths,omitempty"`
}

// PathRecord is one project path that is not a package artifact.
type PathRecord struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// BlockerStaleReferenceScanFailed identifies a refusal before the scan could report results.
const BlockerStaleReferenceScanFailed = "stale-reference-scan-failed"

// Blocker names a finalization refusal and the remedy that clears it.
type Blocker struct {
	Code   string `json:"code"`
	Path   string `json:"path,omitempty"`
	Kind   string `json:"kind,omitempty"`
	ID     string `json:"id,omitempty"`
	Detail string `json:"detail,omitempty"`
	Remedy string `json:"remedy"`
	// DisplayDetail is composed diagnostic text with its untrusted operands
	// already bounded and quoted by the producer. Detail remains raw evidence.
	DisplayDetail string `json:"-"`
	DisplayRemedy string `json:"-"`
}

// MigrationReportSchemaVersion is the version of the coexistence and
// finalization report contract, graded apart from the inventory Report.
const MigrationReportSchemaVersion = 3

const CodeTesslNotInstalled = "tessl_not_installed"

// NoTesslInstallation reports a coexistence run that found nothing of Tessl,
// so there is nothing to migrate and nothing to finalize.
func (report MigrationReport) NoTesslInstallation() bool {
	return report.Mode == "coexistence" && len(report.Project.Agents) == 0 && len(report.Notes)+len(report.Blockers)+len(report.Packages) == 0
}

// MigrationReport is the deterministic coexistence apply/dry-run contract.
// Version 3 adds acceptance and acceptedChanges, the reviewed-change evidence
// a finalization preview issues and a finalization replays.
type MigrationReport struct {
	SchemaVersion     int                 `json:"schemaVersion"`
	DryRun            bool                `json:"dryRun"`
	Wrote             bool                `json:"wrote"`
	RolledBack        bool                `json:"rolledBack,omitempty"`
	Mode              string              `json:"mode"`
	FinalizationReady bool                `json:"finalizationReady"`
	Mappings          []Mapping           `json:"mappings"`
	Project           dependency.Project  `json:"project"`
	Lock              dependency.Lockfile `json:"lock"`
	Plan              MigrationPlan       `json:"plan"`
	ToolOwned         []OwnershipRecord   `json:"toolOwned"`
	TesslOwned        []OwnershipRecord   `json:"tesslOwned"`
	Unmanaged         []OwnershipRecord   `json:"unmanaged"`
	EffectiveDiffs    []EffectiveDiff     `json:"effectiveDiffs"`
	Notes             []CoexistenceNote   `json:"notes"`
	Vendored          []VendoredPackage   `json:"vendored"`
	Removed           []RemovalRecord     `json:"removed"`
	Retained          []RetentionRecord   `json:"retained"`
	Reanchored        []ReanchoredTarget  `json:"reanchored"`
	StaleReferences   []StaleReference    `json:"staleReferences"`
	Blockers          []Blocker           `json:"blockers"`
	AcceptedChanges   []AcceptedChange    `json:"acceptedChanges"`
	Acceptance        *Acceptance         `json:"acceptance,omitempty"`
	// AgentsSchemaFrom is the schemaVersion agents.yaml had before this run,
	// zero when the file did not exist. Text output reports a change.
	AgentsSchemaFrom int `json:"-"`
	// Packages retains the complete inventory when a package needs manual migration,
	// including when another package subsequently fails mapping or resolution.
	Packages []PackageReport `json:"packages,omitempty"`
}

// MarshalJSON omits ACR state when finalization skipped planning.
func (report MigrationReport) MarshalJSON() ([]byte, error) {
	type wireReport MigrationReport
	if !report.finalizationSkipped() {
		return json.Marshal(wireReport(report))
	}
	return json.Marshal(struct {
		wireReport
		Project *dependency.Project  `json:"project,omitempty"`
		Lock    *dependency.Lockfile `json:"lock,omitempty"`
	}{wireReport: wireReport(report)})
}

func (report MigrationReport) finalizationSkipped() bool {
	return report.Mode == "finalize" && len(report.Blockers) == 1 && report.Blockers[0].Code == CodeTesslNotInstalled
}

// VendoredPackage reports one reproducible local dependency copy.
type VendoredPackage struct {
	Source      string `json:"source"`
	Destination string `json:"destination"`
	Version     string `json:"version"`
	ContentHash string `json:"contentHash"`
}

// RemovalRecord is one Tessl-owned item removed by finalization.
type RemovalRecord struct {
	Path        string `json:"path"`
	Kind        string `json:"kind"`
	ID          string `json:"id,omitempty"`
	Hash        string `json:"hash"`
	Operation   string `json:"operation"`
	Replacement string `json:"replacement,omitempty"`
}

// RetentionRecord is evidence deliberately left in place.
type RetentionRecord struct {
	Path   string `json:"path"`
	Kind   string `json:"kind,omitempty"`
	ID     string `json:"id,omitempty"`
	Reason string `json:"reason"`
}

// ReanchoredTarget records a shared ledger hash updated after a splice.
// OwnershipAfter is set only when the splice also changed the target's
// recorded ownership.
type ReanchoredTarget struct {
	Path           string `json:"path"`
	BeforeHash     string `json:"beforeHash"`
	AfterHash      string `json:"afterHash"`
	OwnershipAfter string `json:"ownershipAfter,omitempty"`
}

// StaleReference points at surviving text that names removed Tessl state.
type StaleReference struct {
	Path        string `json:"path"`
	Line        int    `json:"line"`
	Text        string `json:"text"`
	Replacement string `json:"replacement,omitempty"`
}

// MigrationPlan is the report-safe projection of the realization plan.
type MigrationPlan struct {
	Operations    []MigrationOperation `json:"operations"`
	LedgerChanged bool                 `json:"ledgerChanged"`
}

// MigrationOperation omits generated content while retaining reviewable intent.
type MigrationOperation struct {
	Kind   string `json:"kind"`
	Path   string `json:"path"`
	Effect string `json:"effect,omitempty"`
}

// OwnershipRecord identifies one path or owned entry on the migration surface.
type OwnershipRecord struct {
	Path    string `json:"path"`
	Kind    string `json:"kind,omitempty"`
	ID      string `json:"id,omitempty"`
	Package string `json:"package,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// CoexistenceNote is one non-fatal condition that can still block deletion.
type CoexistenceNote struct {
	Code      string   `json:"code"`
	Event     string   `json:"event,omitempty"`
	Path      string   `json:"path,omitempty"`
	IgnoredBy string   `json:"ignoredBy,omitempty"`
	Agent     string   `json:"agent,omitempty"`
	Artifacts int      `json:"artifacts,omitempty"`
	Tessl     string   `json:"tessl,omitempty"`
	ACR       string   `json:"acr,omitempty"`
	Detail    string   `json:"detail,omitempty"`
	Remedy    string   `json:"remedy,omitempty"`
	Paths     []string `json:"paths,omitempty"`
	// OwnRule marks an ignore rule inside a block ACR wrote itself.
	OwnRule bool `json:"-"`
}

// finalizationState names what the run actually did.
//
// A refused or rolled-back apply removes nothing, so reading "applied" from
// the dry-run flag alone told an operator the opposite of what happened. The
// completed mode is the only thing that reports "applied"; anything else that
// carries a blocker or is not ready is a refusal.
func finalizationState(report MigrationReport) string {
	switch {
	case report.Mode == "finalized":
		return "applied"
	case !report.FinalizationReady || len(report.Blockers) != 0:
		return "refused"
	case report.DryRun:
		return "dry-run"
	default:
		return "incomplete"
	}
}

// DiagnosticToken renders untrusted data for display, never as a value to copy.
func DiagnosticToken(value string) string {
	return cli.DiagnosticToken(value)
}

// RecoveryMessage describes a rollback that completed before migration planning.
func (report MigrationReport) RecoveryMessage() string {
	if report.RolledBack {
		return "Rolled back the interrupted transaction.\n"
	}
	return ""
}

// coexistenceNotice renders the reports that carry no migration to describe.
func coexistenceNotice(report MigrationReport) (string, bool) {
	if report.finalizationSkipped() && report.Blockers[0].Path == "" {
		blocker := report.Blockers[0]
		advice := diagnostic.WithAdvice(errors.New(blocker.Detail), blocker.Remedy)
		return report.RecoveryMessage() + fmt.Sprintf("Tessl finalization skipped, nothing to finalize (%s).\n%s", blocker.Code, diagnostic.AdviceText(advice)), true
	}
	if report.Mode == "coexistence" && len(report.Notes) == 1 && report.Notes[0].Code == CodeTesslNotInstalled {
		if report.RolledBack {
			return report.RecoveryMessage() + "Found tessl.json but the .tessl installation is missing. Restore the Tessl installation and retry.\n", true
		}
		return "Found tessl.json but the .tessl installation is missing. Nothing was written.\nTo migrate this project, restore the Tessl installation and retry.\n", true
	}
	if report.NoTesslInstallation() {
		return report.RecoveryMessage() + "No Tessl installation found in this project. Nothing to migrate or write.\n", true
	}
	return "", false
}

// FormatMigrated renders a successful, non-preview coexistence run: what was
// migrated, what was written, and what needs attention. The full ownership
// inventory stays in the JSON report and in the finalization preview.
func FormatMigrated(report MigrationReport) string {
	if text, ok := coexistenceNotice(report); ok {
		return text
	}
	migrated := len(report.Mappings)
	var builder strings.Builder
	builder.WriteString(report.RecoveryMessage())
	if report.Wrote {
		fmt.Fprintf(&builder, "Migrated %d of %d Tessl packages. Tessl files are untouched.\n", migrated, max(migrated, len(report.Packages)))
		if from := report.AgentsSchemaFrom; from != 0 && from != report.Project.SchemaVersion {
			fmt.Fprintf(&builder, "agents.yaml schemaVersion changed from %d to %d.\n", from, report.Project.SchemaVersion)
		}
	} else {
		fmt.Fprintf(&builder, "Already migrated %d of %d Tessl packages. No files changed.\n", migrated, max(migrated, len(report.Packages)))
	}
	for _, vendored := range report.Vendored {
		fmt.Fprintf(&builder, "Local copy: %s.\n", DiagnosticToken(vendored.Destination))
	}
	builder.WriteString(FormatCoexistenceNotes(WithoutOwnIgnore(report.Notes), report.Wrote))
	return builder.String()
}

// WithoutOwnIgnore drops notices about ACR's own lock policy and Git
// exclude block: they report decisions ACR made, not surprises.
func WithoutOwnIgnore(notes []CoexistenceNote) []CoexistenceNote {
	return slices.DeleteFunc(slices.Clone(notes), func(note CoexistenceNote) bool {
		return note.Code == "git-exclusion" || note.Code == "gitignored_state" && (note.OwnRule || strings.HasPrefix(note.IgnoredBy, ".agents/.gitignore:"))
	})
}

// FormatChangeSummary renders a successful coexistence preview, removal
// preview or finalization as what will change or changed. It reports false
// for runs that need the full text report, such as reviewed-change
// acceptance. The inventory stays in the JSON report.
func FormatChangeSummary(report MigrationReport) (string, bool) {
	if _, notice := coexistenceNotice(report); notice || len(report.Blockers) != 0 || len(report.AcceptedChanges) != 0 || report.Acceptance != nil {
		return "", false
	}
	var builder strings.Builder
	builder.WriteString(report.RecoveryMessage())
	notes := WithoutOwnIgnore(report.Notes)
	switch {
	case report.Mode == "coexistence" && report.DryRun && len(report.Mappings) != 0:
		agents := ""
		if len(report.Project.Agents) != 0 {
			agents = " for " + andList(report.Project.Agents)
		}
		fmt.Fprintf(&builder, "Would migrate %d of %d Tessl packages%s. Nothing was written.\n", len(report.Mappings), max(len(report.Mappings), len(report.Packages)), agents)
		if names := report.writtenNames(); len(names) != 0 {
			builder.WriteString("Would write " + andList(names) + ".\n")
		}
		writeRetiredOutput(&builder, report.Plan.Operations)
		for _, vendored := range report.Vendored {
			fmt.Fprintf(&builder, "Would copy %s to %s.\n", DiagnosticToken(vendored.Source), DiagnosticToken(vendored.Destination))
		}
		if !report.FinalizationReady {
			builder.WriteString("Tessl cannot be removed yet. The migration prints how to see why.\n")
		}
	case report.Mode == "finalize" && report.DryRun && report.FinalizationReady:
		text, places := removalSummary(report.Removed)
		fmt.Fprintf(&builder, "Preview only. Would remove %s. Nothing was written or removed.\n%s", text, places)
		writeKeptAndStale(&builder, report, "Would keep")
	case report.Mode == "finalized":
		text, places := removalSummary(report.Removed)
		fmt.Fprintf(&builder, "Removed %s.\n%s", text, places)
		writeKeptAndStale(&builder, report, "Kept")
		// The Tessl side of each duplicate hook is gone.
		notes = slices.DeleteFunc(notes, func(note CoexistenceNote) bool { return note.Code == "duplicate-effect" })
	default:
		return "", false
	}
	writeDeclaredMappings(&builder, report.Mappings)
	builder.WriteString(FormatCoexistenceNotes(notes, report.Wrote))
	return builder.String(), true
}

// removalSummary counts removals and says where they are, naming each path
// up to its first Tessl-named segment. More than four places come back as
// their own lines.
func removalSummary(removed []RemovalRecord) (string, string) {
	unit := "file"
	var places []string
	for _, record := range removed {
		if record.Operation != "delete" {
			unit = "item"
		}
		segments := strings.Split(record.Path, "/")
		place := record.Path
		for index, segment := range segments[:len(segments)-1] {
			if strings.Contains(strings.ToLower(segment), "tessl") {
				place = strings.Join(segments[:index+1], "/") + "/"
				break
			}
		}
		if place = diagnostic.Escape(place); !slices.Contains(places, place) {
			places = append(places, place)
		}
	}
	if len(removed) != 1 {
		unit += "s"
	}
	text := fmt.Sprintf("%d Tessl %s", len(removed), unit)
	slices.Sort(places)
	if len(places) > 4 {
		return text, "  " + strings.Join(places, "\n  ") + "\n"
	}
	if len(places) != 0 {
		text += " from " + andList(places)
	}
	return text, ""
}

// writeKeptAndStale lists Tessl output finalization leaves in place and
// tracked lines that still name removed Tessl state.
func writeKeptAndStale(builder *strings.Builder, report MigrationReport, kept string) {
	if len(report.Retained) != 0 {
		fmt.Fprintf(builder, "%s in place:\n", kept)
		writeRetained(builder, report.Retained)
	}
	if len(report.StaleReferences) != 0 {
		builder.WriteString("These tracked lines still name Tessl:\n")
		for _, item := range report.StaleReferences {
			fmt.Fprintf(builder, "  %s:%d  %s\n", DiagnosticToken(item.Path), item.Line, DiagnosticToken(item.Text))
		}
	}
}

func operationLabel(operation MigrationOperation) string {
	switch operation.Effect {
	case "delete-file":
		return "delete file"
	case "drop-ownership":
		return "drop ownership (keep file unchanged)"
	case "remove-managed-content":
		return "remove managed content (keep file)"
	}
	return operation.Kind
}

// writeRetiredOutput names earlier ACR output the plan removes or releases.
func writeRetiredOutput(builder *strings.Builder, operations []MigrationOperation) {
	heading := "Earlier ACR output:\n"
	for _, operation := range operations {
		if operation.Kind == "remove" {
			builder.WriteString(heading)
			heading = ""
			fmt.Fprintf(builder, "  %s  %s\n", operationLabel(operation), DiagnosticToken(operation.Path))
		}
	}
}

// writeRetained lists each file once, numbering several entries in one file.
func writeRetained(builder *strings.Builder, retained []RetentionRecord) {
	retainedByPath := make(map[string][]RetentionRecord)
	for _, item := range retained {
		retainedByPath[item.Path] = append(retainedByPath[item.Path], item)
	}
	for _, item := range retained {
		entries := retainedByPath[item.Path]
		delete(retainedByPath, item.Path)
		switch len(entries) {
		case 0:
			continue
		case 1:
			fmt.Fprintf(builder, "  %s  %s\n", DiagnosticToken(item.Path), item.Reason)
		default:
			fmt.Fprintf(builder, "  %s\n", DiagnosticToken(item.Path))
			for index, entry := range entries {
				fmt.Fprintf(builder, "    [%d] ", index+1)
				if entry.Kind != "" {
					fmt.Fprintf(builder, "%s ", entry.Kind)
				}
				if entry.ID != "" {
					fmt.Fprintf(builder, "%s  ", DiagnosticToken(entry.ID))
				}
				fmt.Fprintln(builder, entry.Reason)
			}
		}
	}
}

func writeDeclaredMappings(builder *strings.Builder, mappings []Mapping) {
	for _, mapping := range mappings {
		if mapping.Origin == MappingOriginDeclared {
			origin := "declared in agents.yaml"
			if mapping.LocalPath != "" {
				origin += ", path " + DiagnosticToken(mapping.LocalPath)
			}
			fmt.Fprintf(builder, "Mapped %s → %s (%s)\n", DiagnosticToken(mapping.From), DiagnosticToken(mapping.Source), origin)
		}
	}
}

func andList(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// WrittenSummary names what a run wrote in one short line.
func (report MigrationReport) WrittenSummary() string {
	if names := report.writtenNames(); len(names) != 0 {
		return "Wrote " + andList(names) + "."
	}
	return ""
}

func (report MigrationReport) writtenNames() []string {
	var project, lock, others bool
	for _, op := range report.Plan.Operations {
		switch {
		case op.Kind == "preserve" || op.Kind == "remove":
		case op.Path == dependency.ProjectFilename:
			project = true
		case op.Path == dependency.LockFilename:
			lock = true
		default:
			others = true
		}
	}
	var named []string
	if project {
		named = append(named, dependency.ProjectFilename)
	}
	if lock {
		named = append(named, dependency.LockFilename)
	}
	if others {
		named = append(named, "generated files")
	}
	return named
}

// FormatCoexistenceText renders ownership, diffs, and safety notes.
func FormatCoexistenceText(report MigrationReport) string {
	if text, ok := coexistenceNotice(report); ok {
		return text
	}
	var builder strings.Builder
	builder.WriteString(report.RecoveryMessage())
	if report.Mode == "coexistence" && report.FinalizationReady && !report.Wrote && !report.DryRun {
		fmt.Fprintf(&builder, "Already migrated for %s. No files changed.\n", strings.Join(report.Project.Agents, ", "))
		builder.WriteString(FormatCoexistenceNotes(report.Notes, report.Wrote))
		return builder.String()
	}
	state := "applied"
	if len(report.Packages) != 0 && !report.Wrote {
		state = "incomplete"
	}
	if report.DryRun {
		state = "dry-run"
	}
	finalization := "ready"
	blocked := len(report.Blockers)
	if blocked == 0 {
		blocked = len(report.EffectiveDiffs)
		for _, note := range report.Notes {
			if note.Code == "uncovered-agent" || note.Code == "ambiguous" || note.Code == "unsupported" || note.Code == "lossy" {
				blocked++
			}
		}
	}
	if !report.FinalizationReady {
		finalization = fmt.Sprintf("blocked (%d)", blocked)
	}
	finalizeMode := report.Mode == "finalize" || report.Mode == "finalized"
	removalPreview := finalizeMode && report.DryRun && report.FinalizationReady
	scanFailed := finalizeMode && slices.ContainsFunc(report.Blockers, func(blocker Blocker) bool {
		return blocker.Code == BlockerStaleReferenceScanFailed
	})
	switch {
	case scanFailed:
		builder.WriteString("Tessl finalization refused. Stale-reference scan did not complete. No finalization edits were applied.\n")
	case removalPreview:
		unit := "files"
		if slices.ContainsFunc(report.Removed, func(r RemovalRecord) bool { return r.Operation != "delete" }) {
			unit = "items"
		}
		fmt.Fprintf(&builder, "Preview only. Would remove %d Tessl %s. Nothing was written or removed.\n", len(report.Removed), unit)
	case finalizeMode:
		fmt.Fprintf(&builder, "Tessl finalization %s.\nRemoved: %d\nRetained: %d\n", finalizationState(report), len(report.Removed), len(report.Retained))
	default:
		fmt.Fprintf(&builder, "Coexistence %s. Finalization: %s\n", state, finalization)
	}
	writeDeclaredMappings(&builder, report.Mappings)
	if report.DryRun && !removalPreview && len(report.Project.Agents) != 0 {
		builder.WriteString("\nSelected agents\n")
		for _, agent := range report.Project.Agents {
			fmt.Fprintf(&builder, "  %s\n", DiagnosticToken(agent))
		}
		builder.WriteString("\nPlanned realization effects\n")
		if len(report.Plan.Operations) == 0 {
			builder.WriteString("  (none)\n")
		}
		for _, operation := range report.Plan.Operations {
			fmt.Fprintf(&builder, "  %s  %s\n", operationLabel(operation), DiagnosticToken(operation.Path))
		}
	}
	if len(report.Packages) != 0 {
		builder.WriteString("\nPackage inventory\n")
		for _, pkg := range report.Packages {
			fmt.Fprintf(&builder, "  %s (%s, %s)\n", DiagnosticToken(pkg.TesslIdentity), DiagnosticToken(pkg.Version), DiagnosticToken(pkg.Manifest))
			if pkg.Reason != "" {
				fmt.Fprintf(&builder, "    manual migration: %s\n", pkg.Reason)
			}
			for _, artifact := range pkg.Artifacts {
				fmt.Fprintf(&builder, "    %s %s  %s\n", artifact.Kind, DiagnosticToken(artifact.ID), artifact.Classification)
			}
		}
	}
	if !removalPreview && len(report.Vendored) != 0 {
		builder.WriteString("\nVendored packages\n")
		for _, item := range report.Vendored {
			fmt.Fprintf(&builder, "  %s  %s  %s\n", DiagnosticToken(item.Source), DiagnosticToken(item.Destination), item.ContentHash)
		}
	}
	if finalizeMode && !scanFailed {
		if report.DryRun {
			builder.WriteString("\nPlanned removals\n")
		} else {
			builder.WriteString("\nRemoved items\n")
		}
		for _, item := range report.Removed {
			fmt.Fprintf(&builder, "  %s  %s  %s\n", item.Operation, DiagnosticToken(item.Path), item.Hash)
			if item.Replacement != "" {
				fmt.Fprintf(&builder, "    replacement: %s\n", DiagnosticToken(item.Replacement))
			}
		}
	}
	if finalizeMode && (!removalPreview || len(report.Retained) != 0) {
		builder.WriteString("\nRetained Tessl output\n")
		if len(report.Retained) == 0 {
			builder.WriteString("  (none)\n")
		}
		writeRetained(&builder, report.Retained)
	}
	if finalizeMode && !scanFailed && (!removalPreview || len(report.StaleReferences) != 0) {
		builder.WriteString("\nStale tracked references\n")
		if len(report.StaleReferences) == 0 {
			builder.WriteString("  (none)\n")
		}
		for _, item := range report.StaleReferences {
			fmt.Fprintf(&builder, "  %s:%d  %s\n", DiagnosticToken(item.Path), item.Line, DiagnosticToken(item.Text))
			if item.Replacement != "" {
				fmt.Fprintf(&builder, "    replacement: %s\n", DiagnosticToken(item.Replacement))
			}
		}
		builder.WriteString("  The scan only covers Git-tracked files in this repository.\n")
	}
	if finalizeMode && (!removalPreview || len(report.AcceptedChanges) != 0 || report.Acceptance != nil) {
		writeAcceptanceSections(&builder, report)
	}
	if len(report.Blockers) != 0 {
		builder.WriteString("\nFinalization blockers\n")
		for _, blocker := range report.Blockers {
			subject := blocker.Path
			if subject == "" {
				subject = blocker.ID
			}
			if subject != "" {
				subject = DiagnosticToken(subject)
			}
			fmt.Fprintf(&builder, "  %s  %s\n", blocker.Code, subject)
			detail := blocker.DisplayDetail
			if detail == "" && blocker.Detail != "" {
				detail = DiagnosticToken(blocker.Detail)
			}
			if detail != "" {
				fmt.Fprintf(&builder, "    detail: %s\n", detail)
			}
			remedy := blocker.DisplayRemedy
			if remedy == "" {
				remedy = manualRemedy(blocker.Code, blocker.Remedy)
			}
			fmt.Fprintf(&builder, "    remedy: %s\n", remedy)
		}
	}
	if removalPreview && len(report.EffectiveDiffs) == 0 {
		builder.WriteString(FormatCoexistenceNotes(report.Notes, report.Wrote))
		return builder.String()
	}
	writeOwnershipSection(&builder, "Tool-owned", report.ToolOwned)
	writeOwnershipSection(&builder, "Tessl-owned (frozen)", report.TesslOwned)
	writeOwnershipSection(&builder, "Unmanaged (preserved)", report.Unmanaged)
	builder.WriteString("\nEffective differences\n")
	if len(report.EffectiveDiffs) == 0 {
		builder.WriteString("  (none)\n")
	}
	for _, diff := range report.EffectiveDiffs {
		fmt.Fprintf(&builder, "  %s %s %s  %s\n", DiagnosticToken(diff.Package), diff.Kind, DiagnosticToken(diff.ID), diff.Reason)
	}
	builder.WriteString(FormatCoexistenceNotes(report.Notes, report.Wrote))
	return builder.String()
}

// FormatCoexistenceNotes describes planned or completed migration work.
func FormatCoexistenceNotes(notes []CoexistenceNote, wrote bool) string {
	var builder strings.Builder
	for _, note := range notes {
		if note.Code == "local-lock-recovery" {
			verb := "Would rebuild"
			if wrote {
				verb = "Rebuilt"
			}
			fmt.Fprintf(&builder, "%s .agents/registry.lock from %s.\n", verb, DiagnosticToken(note.Path))
			continue
		}
		if note.Code == "duplicate-effect" {
			fmt.Fprintf(&builder, "WARNING duplicate-effect %s: %s + %s\n", note.Event, note.Tessl, DiagnosticToken(note.ACR))
			continue
		}
		var evidence []string
		if note.Path != "" {
			evidence = append(evidence, DiagnosticToken(note.Path))
		}
		if note.Agent != "" {
			evidence = append(evidence, "agent="+DiagnosticToken(note.Agent), fmt.Sprintf("artifacts=%d", note.Artifacts))
		}
		if note.IgnoredBy != "" {
			evidence = append(evidence, "ignored by "+DiagnosticToken(note.IgnoredBy))
		}
		if note.Detail != "" {
			evidence = append(evidence, DiagnosticToken(note.Detail))
		}
		if len(note.Paths) != 0 {
			paths := make([]string, len(note.Paths))
			for index, path := range note.Paths {
				paths[index] = DiagnosticToken(path)
			}
			evidence = append(evidence, "paths="+strings.Join(paths, ","))
		}
		fmt.Fprintf(&builder, "NOTE %s: %s\n", note.Code, strings.Join(evidence, "\n    "))
		if note.Remedy != "" {
			fmt.Fprintf(&builder, "    remedy: %s\n", diagnostic.Escape(note.Remedy))
		}
	}
	return builder.String()
}

// writeAcceptanceSections reports what an operator accepted and what remains
// reviewable. An accepted change is printed as an accepted difference, never
// folded into the equivalent artifacts: it also stays in the effective
// differences below.
func writeAcceptanceSections(builder *strings.Builder, report MigrationReport) {
	builder.WriteString("\nAccepted reviewed changes\n")
	if len(report.AcceptedChanges) == 0 {
		builder.WriteString("  (none)\n")
	}
	for _, change := range report.AcceptedChanges {
		fmt.Fprintf(builder, "  %s %s %s  %s\n", DiagnosticToken(change.Package), change.Kind, DiagnosticToken(change.ID), change.Reason)
		if change.Detail != "" {
			fmt.Fprintf(builder, "    detail: %s\n", DiagnosticToken(change.Detail))
		}
	}
	if report.Acceptance == nil {
		return
	}
	builder.WriteString("\nReviewable changes\n")
	fmt.Fprintf(builder, "  token: %s\n", report.Acceptance.Token)
	for _, change := range report.Acceptance.Changes {
		fmt.Fprintf(builder, "  %s %s %s  %s\n", DiagnosticToken(change.Package), change.Kind, DiagnosticToken(change.ID), change.Reason)
	}
	if len(report.AcceptedChanges) == 0 {
		builder.WriteString("  Review each change, then rerun with --accept-reviewed-changes <token> to accept them.\n")
	}
	builder.WriteString("  The token accepts only the listed changes. Blockers outside that acceptance still prevent finalization.\n")
}

func writeOwnershipSection(builder *strings.Builder, title string, records []OwnershipRecord) {
	fmt.Fprintf(builder, "\n%s\n", title)
	if len(records) == 0 {
		builder.WriteString("  (none)\n")
		return
	}
	for _, record := range records {
		idSuffix := ""
		if record.ID != "" {
			idSuffix = " " + DiagnosticToken(record.ID)
		}
		fmt.Fprintf(builder, "  %s  %s%s\n", DiagnosticToken(record.Path), record.Kind, idSuffix)
	}
}

// SortMigrationReport canonicalizes every order-bearing report field.
func SortMigrationReport(report *MigrationReport) {
	sort.Slice(report.Vendored, func(i, j int) bool { return report.Vendored[i].Source < report.Vendored[j].Source })
	sort.Slice(report.Removed, func(i, j int) bool {
		return report.Removed[i].Path+"\x00"+report.Removed[i].Kind+"\x00"+report.Removed[i].ID < report.Removed[j].Path+"\x00"+report.Removed[j].Kind+"\x00"+report.Removed[j].ID
	})
	sort.Slice(report.Retained, func(i, j int) bool {
		return report.Retained[i].Path+"\x00"+report.Retained[i].Kind+"\x00"+report.Retained[i].ID < report.Retained[j].Path+"\x00"+report.Retained[j].Kind+"\x00"+report.Retained[j].ID
	})
	sort.Slice(report.Reanchored, func(i, j int) bool { return report.Reanchored[i].Path < report.Reanchored[j].Path })
	sort.Slice(report.Blockers, func(i, j int) bool {
		left := report.Blockers[i].Code + "\x00" + report.Blockers[i].Path + "\x00" + report.Blockers[i].ID
		right := report.Blockers[j].Code + "\x00" + report.Blockers[j].Path + "\x00" + report.Blockers[j].ID
		return left < right
	})
	sort.Slice(report.StaleReferences, func(i, j int) bool {
		if report.StaleReferences[i].Path != report.StaleReferences[j].Path {
			return report.StaleReferences[i].Path < report.StaleReferences[j].Path
		}
		return report.StaleReferences[i].Line < report.StaleReferences[j].Line
	})
	sort.Slice(report.Mappings, func(i, j int) bool { return report.Mappings[i].From < report.Mappings[j].From })
	sortOwnership(report.ToolOwned)
	sortOwnership(report.TesslOwned)
	sortOwnership(report.Unmanaged)
	sort.Slice(report.EffectiveDiffs, func(i, j int) bool {
		return effectiveKeyLess(report.EffectiveDiffs[i].EffectiveKey, report.EffectiveDiffs[j].EffectiveKey)
	})
	sort.Slice(report.AcceptedChanges, func(i, j int) bool {
		return acceptedChangeOrder(report.AcceptedChanges[i]) < acceptedChangeOrder(report.AcceptedChanges[j])
	})
	sort.Slice(report.Notes, func(i, j int) bool {
		left := report.Notes[i].Code + "\x00" + report.Notes[i].Event + "\x00" + report.Notes[i].Path + "\x00" + report.Notes[i].Agent
		right := report.Notes[j].Code + "\x00" + report.Notes[j].Event + "\x00" + report.Notes[j].Path + "\x00" + report.Notes[j].Agent
		return left < right
	})
	for index := range report.Notes {
		sort.Strings(report.Notes[index].Paths)
	}
}

func sortOwnership(records []OwnershipRecord) {
	sort.Slice(records, func(i, j int) bool {
		left := records[i].Path + "\x00" + records[i].Kind + "\x00" + records[i].ID
		right := records[j].Path + "\x00" + records[j].Kind + "\x00" + records[j].ID
		return left < right
	})
}

func emptyReport() Report {
	return Report{
		SchemaVersion: 2,
		DryRun:        true,
		Wrote:         false,
		Agents:        []AgentCoverage{},
		Packages:      []PackageReport{},
		SharedSkills:  []SharedSkillEntry{},
		MCP:           []MCPEntry{},
		Preserved:     []PathRecord{},
		Unmapped:      []PathRecord{},
		Ambiguous:     []PathRecord{},
		Unsupported:   []PathRecord{},
	}
}

func sortReport(report *Report) {
	sort.Slice(report.Agents, func(left, right int) bool { return report.Agents[left].ID < report.Agents[right].ID })
	for index := range report.Agents {
		sort.Strings(report.Agents[index].Evidence)
	}
	sort.Slice(report.Packages, func(left, right int) bool { return report.Packages[left].Name < report.Packages[right].Name })
	for index := range report.Packages {
		artifacts := report.Packages[index].Artifacts
		sort.Slice(artifacts, func(left, right int) bool {
			if artifacts[left].Kind != artifacts[right].Kind {
				return artifacts[left].Kind < artifacts[right].Kind
			}
			return artifacts[left].ID < artifacts[right].ID
		})
		for artifact := range artifacts {
			sort.Strings(artifacts[artifact].Natives)
			sort.Strings(artifacts[artifact].Lossy)
		}
		report.Packages[index].Artifacts = artifacts
	}
	sort.Slice(report.SharedSkills, func(left, right int) bool { return report.SharedSkills[left].Path < report.SharedSkills[right].Path })
	sort.Slice(report.MCP, func(left, right int) bool {
		if report.MCP[left].Path != report.MCP[right].Path {
			return report.MCP[left].Path < report.MCP[right].Path
		}
		return report.MCP[left].Key < report.MCP[right].Key
	})
	sortPathRecords(report.Preserved)
	sortPathRecords(report.Unmapped)
	sortPathRecords(report.Ambiguous)
	sortPathRecords(report.Unsupported)
}

func sortPathRecords(records []PathRecord) {
	sort.Slice(records, func(left, right int) bool {
		if records[left].Path != records[right].Path {
			return records[left].Path < records[right].Path
		}
		return records[left].Reason < records[right].Reason
	})
}

// FormatText renders the inventory grouped by package and classification.
func FormatText(report Report) string {
	var builder strings.Builder
	builder.WriteString("Tessl inventory (dry-run, no files written)\n")
	builder.WriteString("\nAgents\n")
	if len(report.Agents) == 0 {
		builder.WriteString("  (none)\n")
	}
	for _, agent := range report.Agents {
		coverage := "uncovered"
		if agent.Covered {
			coverage = "covered"
		}
		fmt.Fprintf(&builder, "  %-12s %-10s %s\n", agent.ID, coverage, strings.Join(agent.Evidence, ", "))
	}
	for _, pkg := range report.Packages {
		fmt.Fprintf(&builder, "\nPackage %s (%s, %s", pkg.Name, pkg.Manifest, pkg.PackageMapping)
		if pkg.MappingCandidate != "" {
			fmt.Fprintf(&builder, " → %s", pkg.MappingCandidate)
		}
		builder.WriteString(")\n")
		if pkg.Reason != "" {
			fmt.Fprintf(&builder, "  manual migration: %s\n  remedy: %s\n", pkg.Reason, manualRemedy(pkg.Reason, pkg.Remedy))
		}
		groups := map[string][]ArtifactReport{}
		for _, artifact := range pkg.Artifacts {
			groups[artifact.Classification] = append(groups[artifact.Classification], artifact)
		}
		for _, class := range []string{classMigratable, classAmbiguous, classUnsupported} {
			fmt.Fprintf(&builder, "  %s\n", class)
			artifacts := groups[class]
			if len(artifacts) == 0 {
				builder.WriteString("    (none)\n")
				continue
			}
			for _, artifact := range artifacts {
				line := artifact.Kind + " " + artifact.ID
				if artifact.Event != "" {
					line += " " + artifact.Event
				}
				if artifact.Activation != nil {
					line += " " + artifact.Activation.Mode
				}
				if artifact.Digest != "" {
					line += " " + artifact.Digest
				}
				if artifact.Reason != "" {
					line += " reason=" + artifact.Reason
				}
				fmt.Fprintf(&builder, "    %s\n", line)
				if artifact.Remedy != "" {
					fmt.Fprintf(&builder, "      remedy: %s\n", artifact.Remedy)
				}
			}
		}
	}
	writeSharedSkillSection(&builder, report.SharedSkills)
	writeMCPSection(&builder, report.MCP)
	writePathSection(&builder, "Preserved", report.Preserved)
	writePathSection(&builder, "Unmapped", report.Unmapped)
	writePathSection(&builder, "Ambiguous", report.Ambiguous)
	writePathSection(&builder, "Unsupported", report.Unsupported)
	return builder.String()
}

func writeSharedSkillSection(builder *strings.Builder, entries []SharedSkillEntry) {
	builder.WriteString("\nShared skills\n")
	if len(entries) == 0 {
		builder.WriteString("  (none)\n")
		return
	}
	for _, entry := range entries {
		fmt.Fprintf(builder, "  %s  %s  %s  %s\n", entry.Path, entry.Kind, entry.Disposition, entry.Reason)
	}
}

// writeMCPSection prints identifiers, field names and a digest. It never
// prints a command, an argument or an environment value: an MCP server entry
// can carry a credential, and this text reaches stdout and CI logs.
func writeMCPSection(builder *strings.Builder, entries []MCPEntry) {
	builder.WriteString("\nMCP servers\n")
	if len(entries) == 0 {
		builder.WriteString("  (none)\n")
		return
	}
	for _, entry := range entries {
		line := "  " + entry.Path
		if entry.Key != "" {
			line += "  " + entry.Container + "." + entry.Key
		}
		line += "  " + entry.Disposition + "  " + entry.Reason
		if len(entry.Fields) != 0 {
			line += "  fields=" + strings.Join(entry.Fields, ",")
		}
		if entry.Digest != "" {
			line += "  " + entry.Digest
		}
		builder.WriteString(line + "\n")
	}
}

func writePathSection(builder *strings.Builder, title string, records []PathRecord) {
	fmt.Fprintf(builder, "\n%s\n", title)
	if len(records) == 0 {
		builder.WriteString("  (none)\n")
		return
	}
	for _, record := range records {
		fmt.Fprintf(builder, "  %s  %s\n", record.Path, record.Reason)
	}
}

func appendUnique(records []PathRecord, record PathRecord) []PathRecord {
	for _, existing := range records {
		if existing.Path == record.Path && existing.Reason == record.Reason {
			return records
		}
	}
	return append(records, record)
}

func manualRemedy(code, remedy string) string {
	if code == ReasonRootSkill {
		return rootSkillGuidance
	}
	return diagnostic.Escape(remedy)
}
