//go:build darwin || linux

package main

import (
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// packageDirectories lists the native directories ACR named after a package.
func packageDirectories(t *testing.T, project *journeyProject) []string {
	t.Helper()
	var found []string
	for _, host := range []string{".claude", ".codex"} {
		if err := filepath.WalkDir(project.path(host), func(name string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() && strings.Contains(name, "acr__example__alpha__") {
				found = append(found, strings.TrimPrefix(name, project.path("")))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(found)
	return found
}

// TestRollbackLeavesNoDirectoriesOfDroppedArtifacts is issue #522. Uninstall
// removes the directories ACR created (#97), and a rollback in between must
// not change that.
func TestRollbackLeavesNoDirectoriesOfDroppedArtifacts(t *testing.T) {
	github := newJourneyGitHub(t)
	v1 := newJourneySmallPackage(t, "example/alpha", "1.0.0")
	v2 := newJourneyPackage(t, "example/alpha", "2.0.0")
	github.SeedRelease(v1.fullName, v1.tag, v1.commit, v1.archive)
	github.SeedRelease(v2.fullName, v2.tag, v2.commit, v2.archive)
	install := func() *journeyProject {
		project := newJourneyProject(t, github)
		project.run(0, "init", "--agent", "claude-code", "--agent", "codex", "--freshness", "none", "--non-interactive")
		project.run(0, "install", v2.source, "--non-interactive")
		if len(packageDirectories(t, project)) == 0 {
			t.Fatal("the fixture package created no directories")
		}
		return project
	}

	control := install()
	control.run(0, "uninstall", v2.source)
	if left := packageDirectories(t, control); len(left) != 0 {
		t.Fatalf("control: uninstall without a rollback left %v", left)
	}

	project := install()
	project.run(0, "install", v1.source+"@"+v1.tag, "--hold", "--non-interactive")
	for _, directory := range packageDirectories(t, project) {
		if entries, err := filepath.Glob(project.path(directory) + "/*"); err != nil || len(entries) == 0 {
			t.Errorf("rollback left empty directory %s (%v)", directory, err)
		}
	}
	project.run(0, "uninstall", v1.source)
	if left := packageDirectories(t, project); len(left) != 0 {
		t.Errorf("uninstall after a rollback left %v", left)
	}
}
