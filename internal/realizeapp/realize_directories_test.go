//go:build darwin || linux

package realizeapp

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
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

// TestRealizePrunesDroppedDirectoriesForEveryAdapter drops one artifact kind
// at a time, so the other kind shows that only unneeded directories go.
func TestRealizePrunesDroppedDirectoriesForEveryAdapter(t *testing.T) {
	for _, test := range []struct {
		agent, skills, hooks string
		shared               bool
	}{
		{agent: "claude-code", skills: ".claude/skills", hooks: ".claude/hooks"},
		{agent: "codex", skills: ".codex/skills", hooks: ".codex/hooks"},
		{agent: "cursor", skills: ".cursor/skills", hooks: ".cursor/hooks"},
		{agent: "antigravity", skills: realize.SharedSurfaceRoot, hooks: ".agent/hooks", shared: true},
		{agent: "grok", skills: ".grok/skills", hooks: ".grok/hooks"},
		{agent: "copilot", skills: ".github/skills", hooks: ".github/hooks"},
	} {
		for _, dropped := range []string{"skill", "hook"} {
			t.Run(test.agent+"/"+dropped, func(t *testing.T) {
				project, loader, service := sharedSkillFixture(t, []string{test.agent}, test.shared, firstSource)
				initRepository(t, project)
				pkg := loader.packages[firstSource]
				writeFixture(t, filepath.Join(pkg.root, "skills/skill0/SKILL.md"), []byte("---\nname: skill0\ndescription: Help with testing\n---\n# Skill\n"), 0o644)
				writeFixture(t, filepath.Join(pkg.root, "hooks/gate.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
				pkg.manifest.Artifacts.Hooks = []manifest.HookArtifact{{ID: "gate", Event: manifest.HookPreToolUse, Path: "hooks/gate.sh"}}
				loader.packages[firstSource] = pkg
				run := func() {
					t.Helper()
					if _, err := service.Run(t.Context(), project, nil, realize.ModeApply); err != nil {
						t.Fatal(err)
					}
				}
				run()
				skill := filepath.Join(project, test.skills, "acr__example__first__skill0")
				hook := filepath.Join(project, test.hooks, "acr__example__first__gate")
				assertNativeDirectory(t, filepath.Join(skill, "references"), true)
				assertNativeDirectory(t, hook, true)

				if dropped == "skill" {
					pkg.manifest.Artifacts.Skills = nil
				} else {
					pkg.manifest.Artifacts.Hooks = nil
				}
				loader.packages[firstSource] = pkg
				run()
				assertNativeDirectory(t, skill, dropped != "skill")
				assertNativeDirectory(t, hook, dropped != "hook")
				surfaces := []string{test.skills, test.hooks}
				for _, empty := range emptyDirectories(t, project) {
					if !slices.Contains(surfaces, empty) {
						t.Errorf("realization left empty directory %s", empty)
					}
				}
			})
		}
	}
}

func emptyDirectories(t *testing.T, project string) []string {
	t.Helper()
	var empty []string
	if err := filepath.WalkDir(project, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.IsDir() {
			return err
		}
		if entry.Name() == ".git" {
			return filepath.SkipDir
		}
		entries, err := os.ReadDir(name)
		if err == nil && len(entries) == 0 {
			relative, _ := filepath.Rel(project, name)
			empty = append(empty, filepath.ToSlash(relative))
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return empty
}

type failingCleanupLoader struct {
	*multiPackageLoader
	err error
}

func (loader failingCleanupLoader) MaterializeLocked(ctx context.Context, locked dependency.LockedDependency) (dependency.MaterializedPackage, func() error, error) {
	materialized, _, err := loader.multiPackageLoader.MaterializeLocked(ctx, locked)
	return materialized, func() error { return loader.err }, err
}

func TestFailedPackageCleanupDoesNotPruneDirectories(t *testing.T) {
	for _, command := range []string{"realize", "uninstall"} {
		t.Run(command, func(t *testing.T) {
			project, loader, app := uninstallFixture(t, []string{"claude-code"}, firstSource, secondSource)
			addDirectoryTestSkill(t, loader, firstSource)
			realizeProject(t, app, project)
			dropDirectoryTestSkill(loader, firstSource)
			injected := errors.New("injected package cleanup failure")
			app.service.loader = failingCleanupLoader{loader, injected}
			var err error
			if command == "realize" {
				_, err = app.service.Run(t.Context(), project, nil, realize.ModeApply)
			} else {
				_, err = app.service.Uninstall(t.Context(), project, firstSource, false)
			}
			if !errors.Is(err, injected) {
				t.Fatalf("%s = %v, want the injected failure", command, err)
			}
			references := filepath.Join(project, ".claude/skills/acr__example__first__review/references")
			if _, err := os.Lstat(filepath.Join(references, "guide.md")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the change was not committed before the failure: %v", err)
			}
			assertNativeDirectory(t, references, true)
		})
	}
}
