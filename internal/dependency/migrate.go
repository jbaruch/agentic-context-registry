package dependency

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// migrateState normalizes project and lock state to their content-based versions.
// internal/dependency owns both files and is their sole migrator: readers in
// other packages consume already-upgraded state and never rewrite a version.
//
// Each feature is graded: a file is stamped with the oldest version that can
// express its state, so adding a newer feature to the vocabulary never
// upgrades a project that does not use it.
//
// Version 1 -> 2 adds rollback holds, so the upgrade only stamps the version;
// the next mutating command persists it and read-only commands leave the
// on-disk files untouched. Writers repair known project stamps before validation.
// Lock and ledger stamps must already cover every recorded feature.
func migrateState(project *Project, lock *Lockfile) error {
	projectRequired, projectFeature := requiredProjectSchema(*project)
	if err := migrateSchemaVersion(ProjectFilename, &project.SchemaVersion, copilotSchemaVersion, projectRequired, projectFeature); err != nil {
		return err
	}
	project.SchemaVersion = projectSchemaFloor(*project, projectRequired)
	ledger, err := realize.DecodeLedger(lock.Realization)
	if err != nil {
		return fmt.Errorf("invalid %s realization ledger: %w", LockFilename, err)
	}
	lockRequired, lockFeature := requiredLockSchema(*lock, ledger.SchemaVersion)
	if err := migrateSchemaVersion(LockFilename, &lock.SchemaVersion, TesslLockSchemaVersion, lockRequired, lockFeature); err != nil {
		return err
	}
	if lock.Realization != nil {
		lock.Realization, err = realize.EncodeLedger(ledger)
	}
	return err
}

// projectSchemaFloor combines the independent declaration, adapter and tracking grades.
func projectSchemaFloor(project Project, required int) int {
	adapter, _ := requiredAdapterSchema(project.Agents)
	if project.TrackRealized {
		required = max(required, TrackedRealizationSchemaVersion)
	}
	return max(required, adapter)
}

// LocalSchemaError identifies a local dependency under an incompatible stamp.
type LocalSchemaError string

func (e LocalSchemaError) Error() string {
	if e == ProjectFilename {
		return fmt.Sprintf("%s needs schemaVersion %d for local dependencies", ProjectFilename, LocalSchemaVersion)
	}
	return fmt.Sprintf("In %s, set schemaVersion: %d for local dependencies.", string(e), LocalSchemaVersion)
}

func migrateSchemaVersion(filename string, version *int, maximum, required int, feature string) error {
	if err := checkSchemaVersion(filename, *version, maximum); err != nil {
		return err
	}
	if feature == "local" && *version < LocalSchemaVersion {
		return LocalSchemaError(filename)
	}
	if feature == "hold" && *version < HoldSchemaVersion {
		return diagnostic.WithAdvice(fmt.Errorf("%s records a rollback hold under schemaVersion %d, which has no holds", filename, *version), fmt.Sprintf("set schemaVersion %d in %s so an older ACR refuses the file instead of reinstalling the rejected release", HoldSchemaVersion, filename))
	}
	if feature == "sharedSkills" && *version < SharedSkillsSchemaVersion {
		return diagnostic.WithAdvice(fmt.Errorf("%s declares the shared skill surface under schemaVersion %d, which has no sharedSkills field", filename, *version), fmt.Sprintf("set schemaVersion %d in %s so an older ACR refuses the file instead of silently dropping the surface", SharedSkillsSchemaVersion, filename))
	}
	if feature == "vendor" && *version < VendorSchemaVersion {
		return diagnostic.WithAdvice(fmt.Errorf("%s records a vendored dependency under schemaVersion %d, which has no vendor sources", filename, *version), fmt.Sprintf("set schemaVersion %d in %s so an older ACR refuses the file instead of treating it as a GitHub dependency", VendorSchemaVersion, filename))
	}
	*version = required
	return nil
}

// requiredAdapterSchema returns the project version that introduced the newest
// selected adapter, and that adapter, or zero when no selection needs one.
func requiredAdapterSchema(agents []string) (int, string) {
	if slices.Contains(agents, "copilot") {
		return copilotSchemaVersion, "copilot"
	}
	if slices.Contains(agents, "grok") {
		return grokSchemaVersion, "grok"
	}
	if slices.Contains(agents, "antigravity") {
		return antigravitySchemaVersion, "antigravity"
	}
	return 0, ""
}

func checkSchemaVersion(filename string, version, maximum int) error {
	if version > maximum {
		return diagnostic.WithAdvice(fmt.Errorf("unsupported %s schemaVersion %d", filename, version), "upgrade acr to a version that supports it")
	}
	if version < MinimumSchemaVersion {
		return cli.WithCommand(fmt.Errorf("unsupported %s schemaVersion %d", filename, version), "install with a supported project file", "install")
	}
	return nil
}

func requiredProjectSchema(project Project) (int, string) {
	for _, declaration := range project.Dependencies {
		if strings.HasPrefix(declaration.Source, "tessl:") {
			return TesslProjectSchemaVersion, "a Tessl source"
		}
	}
	for _, declaration := range project.Dependencies {
		if strings.HasPrefix(declaration.Source, "skills-sh:") {
			return SkillsSHProjectSchemaVersion, "a skills-sh source"
		}
	}
	for _, declaration := range project.Dependencies {
		if strings.HasPrefix(declaration.Source, "npm:") {
			return NPMProjectSchemaVersion, "an npm source"
		}
	}
	for _, declaration := range project.Dependencies {
		if strings.Contains(declaration.Source, "#") {
			return SelectedSourceProjectSchemaVersion, "a selected plugin source"
		}
	}
	for _, declaration := range project.Dependencies {
		if declaration.Requested == RequestedLocal || declaration.Path != "" {
			return LocalSchemaVersion, "local"
		}
	}
	if project.SharedSkills {
		return SharedSkillsSchemaVersion, "sharedSkills"
	}
	for _, declaration := range project.Dependencies {
		scheme, err := SourceScheme(declaration.Source)
		if (err == nil && scheme == SchemeVendor) || declaration.Requested == "vendored" {
			return VendorSchemaVersion, "vendor"
		}
	}
	if projectRecordsHold(project) {
		return HoldSchemaVersion, "hold"
	}
	return BaselineSchemaVersion, ""
}

func requiredLockSchema(lock Lockfile, ledgerVersion int) (int, string) {
	required, feature := requiredLockRowSchema(lock.Dependencies)
	if ledgerVersion == realize.TesslLedgerSchemaVersion {
		return TesslLockSchemaVersion, "a Tessl source"
	}
	if ledgerVersion == realize.SkillsSHLedgerSchemaVersion && required < SkillsSHLockSchemaVersion {
		return SkillsSHLockSchemaVersion, "a skills-sh source"
	}
	if ledgerVersion == realize.NPMLedgerSchemaVersion && required < NPMLockSchemaVersion {
		return NPMLockSchemaVersion, "an npm source"
	}
	if ledgerVersion == realize.SelectedSourceLedgerSchemaVersion && required < SelectedSourceLockSchemaVersion {
		return SelectedSourceLockSchemaVersion, "a selected plugin source"
	}
	if lock.RealizationHash != "" {
		required = max(required, RealizationHashLockSchemaVersion)
	}
	return required, feature
}

func requiredLockRowSchema(rows []LockedDependency) (int, string) {
	for _, locked := range rows {
		if strings.HasPrefix(locked.Source, "tessl:") {
			return TesslLockSchemaVersion, "a Tessl source"
		}
	}
	for _, locked := range rows {
		if strings.HasPrefix(locked.Source, "skills-sh:") {
			return SkillsSHLockSchemaVersion, "a skills-sh source"
		}
	}
	for _, locked := range rows {
		if strings.HasPrefix(locked.Source, "npm:") {
			return NPMLockSchemaVersion, "an npm source"
		}
	}
	for _, locked := range rows {
		if strings.Contains(locked.Source, "#") {
			return SelectedSourceLockSchemaVersion, "a selected plugin source"
		}
	}
	for _, locked := range rows {
		if locked.Kind == ResolutionLocal || locked.Requested == RequestedLocal || locked.Path != "" {
			return LocalSchemaVersion, "local"
		}
	}
	for _, dependency := range rows {
		scheme, err := SourceScheme(dependency.Source)
		if (err == nil && scheme == SchemeVendor) || dependency.Requested == "vendored" || dependency.Kind == ResolutionVendor {
			return VendorSchemaVersion, "vendor"
		}
	}
	for _, row := range rows {
		if row.Hold != nil {
			return HoldSchemaVersion, "hold"
		}
	}
	return BaselineSchemaVersion, ""
}

func projectRecordsHold(project Project) bool {
	for _, declaration := range project.Dependencies {
		if declaration.Hold != nil {
			return true
		}
	}
	return false
}
