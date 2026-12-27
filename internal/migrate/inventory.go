package migrate

import (
	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"strings"
)

// SourcePackageRepairRemedy directs repairs to authored content rather than
// the consumer's installed copy, shared by inventory and vendor planning.
const SourcePackageRepairRemedy = "fix the reported problem in the source package, ask its publisher if needed, reinstall or update through Tessl, then rerun migration"

// Inventory reads a Tessl consumer project and returns a dry-run report. It
// never writes files; the only filesystem handle a caller should supply is a
// read-only RootSnapshot.
func Inventory(snapshot adapter.Snapshot) (Report, error) {
	report := emptyReport()
	if err := RefuseSymlinkedSharedSurface(snapshot); err != nil {
		return Report{}, err
	}
	installs, err := LoadInstalls(snapshot)
	if err != nil {
		return Report{}, err
	}
	if err := classifyAgents(snapshot, &report); err != nil {
		return Report{}, err
	}
	var extraFiles []string
	for _, install := range installs {
		pkg, extras, err := inventoryPackage(snapshot, install, report.Agents)
		if err != nil {
			return Report{}, err
		}
		report.Packages = append(report.Packages, pkg)
		extraFiles = append(extraFiles, extras...)
	}
	markDuplicateSkills(&report)
	if err := classifyProject(snapshot, installs, extraFiles, &report); err != nil {
		return Report{}, err
	}
	sortReport(&report)
	return report, nil
}

func inventoryPackage(snapshot adapter.Snapshot, install PackageInstall, agents []AgentCoverage) (PackageReport, []string, error) {
	pkg := PackageReport{
		Name:             install.Name,
		TesslIdentity:    install.TesslIdentity,
		Version:          install.Version,
		Manifest:         install.ManifestKind,
		PackageMapping:   install.PackageMapping,
		MappingCandidate: install.MappingCandidate,
		Artifacts:        []ArtifactReport{},
	}
	rules, err := NormalizeRules(snapshot, install)
	if err != nil {
		return PackageReport{}, nil, err
	}
	skills, err := NormalizeSkills(snapshot, install)
	if err != nil {
		return PackageReport{}, nil, err
	}
	hooks, err := NormalizeHooks(snapshot, install, agents)
	if err != nil {
		return PackageReport{}, nil, err
	}
	for _, rule := range rules {
		artifact := ArtifactReport{
			ID:             rule.ID,
			Kind:           kindRule,
			Classification: classMigratable,
			Digest:         rule.Digest,
			Lossy:          rule.Lossy,
			Natives:        rule.Natives,
		}
		if len(rule.Natives) != 0 && !rule.Ambiguous {
			// Record the installed plugin's expected copy independently of
			// the native file, including Tessl's own Cursor frontmatter.
			artifact.nativeHash = HashFinalizationContent(append([]byte("---\nalwaysApply: true\n---\n\n"), rule.SourceBytes...))
		}
		if rule.Activation.Mode != "" {
			artifact.Activation = &ActivationReport{Mode: string(rule.Activation.Mode), Paths: rule.Activation.Paths}
		}
		if rule.Ambiguous {
			artifact.Classification = classAmbiguous
		}
		pkg.Artifacts = append(pkg.Artifacts, artifact)
	}
	var extras []string
	for _, skill := range skills {
		if skill.Reason == ReasonRootSkill {
			pkg.Reason = ReasonRootSkill
			pkg.Remedy = strings.ReplaceAll(rootSkillGuidance, "\n", "; ")
		}
		artifact := ArtifactReport{
			ID:             skill.ID,
			Kind:           kindSkill,
			Classification: classMigratable,
			Digest:         skill.Digest,
			Natives:        skill.Natives,
		}
		switch {
		case skill.Unsupported:
			artifact.Classification = classUnsupported
		case skill.Ambiguous:
			artifact.Classification = classAmbiguous
		}
		pkg.Artifacts = append(pkg.Artifacts, artifact)
		extras = append(extras, skill.ExtraFiles...)
	}
	for _, hook := range hooks {
		artifact := ArtifactReport{
			ID:             hook.ID,
			Kind:           kindHook,
			Classification: classMigratable,
			Event:          string(hook.Event),
			Digest:         hook.Digest,
			Natives:        hook.Natives,
		}
		switch {
		case hook.Unsupported:
			artifact.Classification = classUnsupported
			artifact.Reason = hook.Reason
			artifact.Remedy = hookUnsupportedRemedy(hook.Reason)
		case hook.Ambiguous:
			artifact.Classification = classAmbiguous
			artifact.Reason = hook.Reason
		}
		if hook.Event == manifest.HookEvent("") {
			artifact.Event = ""
		}
		pkg.Artifacts = append(pkg.Artifacts, artifact)
	}
	return pkg, extras, nil
}

// hookUnsupportedRemedy returns a brief corrective action for the given
// normalization reason on an unsupported hook artifact.
func hookUnsupportedRemedy(reason string) string {
	switch reason {
	case reasonBadEvent:
		return "update the hook event name in plugin.json to a supported value (SessionStart, SessionEnd, UserPromptSubmit, PreToolUse, PostToolUse, Stop)"
	case reasonMatcher:
		return "use matcher Bash on PreToolUse, or move the matcher restriction into the script, before migrating"
	case reasonBadGrammar:
		return "fix the hook command in plugin.json to use the ${TESSL_PLUGIN_DIR}/path form"
	case reasonHookScriptType:
		return "replace the hook script target with a regular file"
	default:
		return ""
	}
}

const rootSkillGuidance = "in the source package, move SKILL.md and its required scripts, references, and assets into a dedicated directory under skills/ and update the skill declaration\nkeep package metadata and unrelated artifacts outside that directory\nask the publisher if needed, reinstall or update through Tessl, then rerun migration\nalternatively, uninstall this package through Tessl, migrate the remaining packages, and add the skill to the project by hand"
