//go:build darwin || linux

package realizeapp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func dropDirectoryTestSkill(loader *multiPackageLoader, source string) {
	pkg := loader.packages[source]
	pkg.manifest.Artifacts.Skills = nil
	loader.packages[source] = pkg
}

func TestRealizePrunesDirectoriesOfDroppedSkill(t *testing.T) {
	for _, scenario := range []string{"empty", "operator file"} {
		t.Run(scenario, func(t *testing.T) {
			project, loader, app := uninstallFixture(t, []string{"claude-code"}, firstSource, secondSource)
			addDirectoryTestSkill(t, loader, firstSource)
			addDirectoryTestSkill(t, loader, secondSource)
			realizeProject(t, app, project)
			surface := filepath.Join(project, ".claude/skills")
			skill := filepath.Join(surface, "acr__example__first__review")
			references := filepath.Join(skill, "references")
			assertNativeDirectory(t, references, true)
			kept := scenario == "operator file"
			if kept {
				writeFixture(t, filepath.Join(skill, "operator.txt"), []byte("operator content\n"), 0o600)
			}
			dropDirectoryTestSkill(loader, firstSource)
			if _, err := app.service.Run(t.Context(), project, nil, realize.ModeDryRun); err != nil {
				t.Fatal(err)
			}
			assertNativeDirectory(t, references, true)
			realizeProject(t, app, project)
			assertNativeDirectory(t, references, false)
			assertNativeDirectory(t, skill, kept)
			if kept && string(readFile(t, filepath.Join(skill, "operator.txt"))) != "operator content\n" {
				t.Fatal("realization changed operator content")
			}
			assertNativeDirectory(t, filepath.Join(surface, "acr__example__second__review/references"), true)
		})
	}
}

func TestRealizePrunesOnlyUnneededDirectoriesInsideSkill(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"claude-code"}, firstSource)
	addDirectoryTestSkill(t, loader, firstSource)
	realizeProject(t, app, project)
	if err := os.RemoveAll(filepath.Join(loader.packages[firstSource].root, "skills/review/references")); err != nil {
		t.Fatal(err)
	}
	realizeProject(t, app, project)
	skill := filepath.Join(project, ".claude/skills/acr__example__first__review")
	assertNativeDirectory(t, filepath.Join(skill, "references"), false)
	readFile(t, filepath.Join(skill, "SKILL.md"))
	// The surviving parent must keep its evidence for a later uninstall.
	if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	assertNativeDirectory(t, skill, false)
}

func TestRealizePrunesDirectoriesOfDeselectedAgent(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"claude-code", "codex"}, firstSource)
	addDirectoryTestSkill(t, loader, firstSource)
	realizeProject(t, app, project)
	state, err := dependency.LoadState(project)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"claude-code"}
	if err := dependency.WriteState(project, state); err != nil {
		t.Fatal(err)
	}
	realizeProject(t, app, project)
	assertNativeDirectory(t, filepath.Join(project, ".codex/skills/acr__example__first__review"), false)
	assertNativeDirectory(t, filepath.Join(project, ".claude/skills/acr__example__first__review/references"), true)
}

func TestApplyReconciledPrunesDirectoriesOfDroppedSkill(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"claude-code"}, firstSource)
	addDirectoryTestSkill(t, loader, firstSource)
	realizeProject(t, app, project)
	dropDirectoryTestSkill(loader, firstSource)
	root, err := realize.OpenProjectRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	state, before, err := dependency.LoadRootStateFiles(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.service.ApplyReconciled(t.Context(), root, state, before); err != nil {
		t.Fatal(err)
	}
	assertNativeDirectory(t, filepath.Join(project, ".claude/skills/acr__example__first__review"), false)
}

func TestUninstallPrunesDirectoriesDroppedBySurvivingPackage(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"claude-code"}, firstSource, secondSource)
	addDirectoryTestSkill(t, loader, secondSource)
	realizeProject(t, app, project)
	dropDirectoryTestSkill(loader, secondSource)
	if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	assertNativeDirectory(t, filepath.Join(project, ".claude/skills/acr__example__second__review"), false)
}
