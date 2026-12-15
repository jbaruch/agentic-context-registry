package main

import (
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

func TestCLIAgentPluginsJourney(t *testing.T) {
	const fullName = "example/portable"
	const document = `{"$schema":"https://agent-plugins.org/schemas/1.0.0/plugin.schema.json","name":"portable.skills","repository":"metadata.example"}`
	const skill = "---\nname: guide\ndescription: Review the guide.\n---\nRead references/guide.md.\n"
	const companion = "A companion document.\n"

	github := newJourneyGitHub(t)
	release := func(version, plugin, guide string, extra ...journeyFile) *journeyPackage {
		files := []journeyFile{
			{path: "plugin.json", body: plugin},
			{path: "skills/guide/SKILL.md", body: skill},
			{path: "skills/guide/references/guide.md", body: guide},
			{path: "skills/group/nested/SKILL.md", body: skill},
		}
		pkg := newJourneyPackageFrom(t, fullName, version, append(files, extra...))
		github.SeedRelease(fullName, pkg.tag, pkg.commit, pkg.archive)
		return pkg
	}

	first := release("1.0.0", strings.TrimSuffix(document, "}")+`,"futureField":true}`, companion)
	project := newGitJourneyProject(t)
	project.github = github
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "install", fullName, "--non-interactive")
	locked := loadJourneyState(t, project).Lock.Dependencies[0]
	if locked.Source != first.source || locked.Kind != dependency.ResolutionRelease || locked.ReleaseID <= 0 ||
		locked.Tag != first.tag || locked.Commit != first.commit || locked.PackageVersion != first.version {
		t.Fatalf("release lock = %+v", locked)
	}
	native := nativeSkillDirectory(".codex", fullName, "guide")
	assertProjectFile(t, project, native+"/SKILL.md", skill, 0o644)
	assertProjectFile(t, project, native+"/references/guide.md", companion, 0o644)
	assertProjectAbsent(t, project, nativeSkillDirectory(".codex", fullName, "nested"))

	const revised = "An updated companion document.\n"
	second := release("2.0.0", strings.TrimSuffix(document, "}")+`,"version":"2.0.0"}`, revised)
	project.run(0, "update")
	project.run(0, "realize", "--track")
	assertProjectFile(t, project, native+"/references/guide.md", revised, 0o644)
	updated := loadJourneyState(t, project).Lock.Dependencies[0]
	if updated.Tag != second.tag || updated.Commit != second.commit || updated.ContentHash == locked.ContentHash {
		t.Fatalf("updated lock = %+v, previous lock = %+v", updated, locked)
	}
	runDocsGit(t, project.root, "add", "-f", "--", dependency.ProjectFilename, dependency.LockFilename, native)
	runDocsGit(t, project.root, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "-qm", "Track portable skill")
	project.run(0, "verify")

	pinned := newJourneyProject(t, github)
	pinned.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	pinned.run(0, "install", fullName+"@"+first.commit[:7], "--non-interactive")
	if commit := loadJourneyState(t, pinned).Lock.Dependencies[0]; commit.Kind != dependency.ResolutionCommit ||
		commit.Commit != first.commit || commit.PackageVersion != "0.0.0+"+first.commit || commit.ContentHash != locked.ContentHash {
		t.Fatalf("commit lock = %+v", commit)
	}

	before := project.snapshot()
	release("3.0.0", strings.TrimSuffix(document, "}")+`,"version":"2.0.0","futureField":true}`, companion)
	mismatch := project.runSubprocess(1, "update", "--json")
	message, _ := journeyError(t, mismatch.stderr)["message"].(string)
	if !strings.Contains(message, "does not match package version") || !strings.Contains(message, "matching plugin.json metadata") {
		t.Fatalf("release mismatch = %s", mismatch.stderr)
	}
	result, _ := journeyEnvelope(t, mismatch.stderr)["result"].(map[string]any)
	notices, _ := result["notices"].([]any)
	if len(notices) != 1 {
		t.Fatalf("want one warning in the error envelope, got %v", result)
	}
	notice, _ := notices[0].(map[string]any)
	detail, _ := notice["message"].(string)
	if notice["code"] != "agent_plugin_warning" || !strings.Contains(detail, "futureField") {
		t.Fatalf("unexpected plugin warning: %v", notice)
	}
	project.assertUnchanged(before, "update to a mismatched release")
	release("4.0.0", document, companion, journeyFile{path: "mcp.json", body: "{}"})
	refused := project.run(1, "update", "--json")
	failure := journeyError(t, refused.stderr)
	if failure["code"] != "dependency_operation_failed" ||
		!strings.Contains(failure["message"].(string), "mcp.json bundles MCP") {
		t.Fatalf("MCP refusal = %#v", failure)
	}
	project.assertUnchanged(before, "update to a release bundling MCP")
}
