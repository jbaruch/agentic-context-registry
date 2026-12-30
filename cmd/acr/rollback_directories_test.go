//go:build darwin || linux

package main

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// packageDirectories lists the native directories ACR named after a package.
func packageDirectories(t *testing.T, project *journeyProject) []string {
	t.Helper()
	var found []string
	for _, host := range []string{".claude", ".codex"} {
		if err := filepath.WalkDir(project.path(host), func(name string, entry fs.DirEntry, err error) error {
			if err == nil && entry.IsDir() && strings.Contains(name, "acr__example__alpha__") {
				found = append(found, strings.TrimPrefix(name, project.root+string(filepath.Separator)))
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	slices.Sort(found)
	return found
}

// The small release retains the hook. Unrecorded directories survive either operation.
func remainingPackageDirectories(t *testing.T, project *journeyProject, keepHook bool) []string {
	t.Helper()
	var receipt realize.AppliedReceipt
	if err := json.Unmarshal([]byte(readProjectFile(t, project, ".agents/.acr-applied.json")), &receipt); err != nil {
		t.Fatal(err)
	}
	recorded := make(map[string]bool)
	for _, dir := range receipt.Directories {
		recorded[dir.Path] = true
	}
	return slices.DeleteFunc(packageDirectories(t, project), func(dir string) bool {
		return recorded[dir] && !(keepHook && strings.Contains(dir, "/hooks/"))
	})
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
		if err := os.MkdirAll(project.path(".codex/skills/acr__example__alpha__advocate/references"), 0o755); err != nil {
			t.Fatal(err)
		}
		project.run(0, "install", v2.source, "--non-interactive")
		readProjectFile(t, project, ".claude/skills/acr__example__alpha__advocate/SKILL.md")
		return project
	}

	control := install()
	wantControl := remainingPackageDirectories(t, control, false)
	control.run(0, "uninstall", v2.source)
	if left := packageDirectories(t, control); !slices.Equal(left, wantControl) {
		t.Fatalf("control uninstall left %v, want %v", left, wantControl)
	}

	project := install()
	wantRollback := remainingPackageDirectories(t, project, true)
	wantUninstall := remainingPackageDirectories(t, project, false)
	project.run(0, "install", v1.source+"@"+v1.tag, "--hold", "--non-interactive")
	if left := packageDirectories(t, project); !slices.Equal(left, wantRollback) {
		t.Errorf("rollback left %v, want %v", left, wantRollback)
	}
	project.run(0, "uninstall", v1.source)
	if left := packageDirectories(t, project); !slices.Equal(left, wantUninstall) {
		t.Errorf("uninstall after rollback left %v, want %v", left, wantUninstall)
	}
}
