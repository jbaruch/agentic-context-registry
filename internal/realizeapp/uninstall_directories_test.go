//go:build darwin || linux

package realizeapp

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func addDirectoryTestSkill(t *testing.T, loader *multiPackageLoader, source string) {
	t.Helper()
	pkg := loader.packages[source]
	writeFixture(t, filepath.Join(pkg.root, "skills/review/SKILL.md"), []byte("---\nname: review\ndescription: Review changes\n---\n"), 0o644)
	writeFixture(t, filepath.Join(pkg.root, "skills/review/references/guide.md"), []byte("# Guide\n"), 0o644)
	pkg.manifest.Artifacts.Skills = []manifest.SkillArtifact{{ID: "review", Path: "skills/review"}}
	loader.packages[source] = pkg
}

func TestUninstallOwnedDirectoryLifecycle(t *testing.T) {
	for _, scenario := range []string{"owned", "already absent", "preexisting", "nonempty", "replaced", "unproven"} {
		t.Run(scenario, func(t *testing.T) {
			project, loader, app := uninstallFixture(t, []string{"claude-code"}, firstSource)
			addDirectoryTestSkill(t, loader, firstSource)
			surface := filepath.Join(project, ".claude/skills")
			skill := filepath.Join(surface, "acr__example__first__review")
			references := filepath.Join(skill, "references")
			if scenario == "preexisting" {
				if err := os.MkdirAll(skill, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			realizeProject(t, app, project)
			guide := filepath.Join(references, "guide.md")
			if _, err := os.Stat(guide); err != nil {
				t.Fatal(err)
			}
			switch scenario {
			case "already absent":
				if err := os.Remove(guide); err != nil {
					t.Fatal(err)
				}
			case "nonempty":
				writeFixture(t, filepath.Join(references, "operator.txt"), []byte("operator content\n"), 0o600)
			case "replaced":
				if err := os.Rename(references, filepath.Join(project, "saved-references")); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(references, 0o700); err != nil {
					t.Fatal(err)
				}
			case "unproven":
				if err := os.Remove(filepath.Join(project, appliedPath)); err != nil {
					t.Fatal(err)
				}
				// A converged realization must not backfill creation evidence.
				realizeProject(t, app, project)
			}
			if _, err := app.service.Uninstall(t.Context(), project, firstSource, true); err != nil {
				t.Fatal(err)
			}
			assertNativeDirectory(t, references, true)
			if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
				t.Fatal(err)
			}
			for _, file := range []string{guide, filepath.Join(skill, "SKILL.md")} {
				if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("uninstalled output %s still exists or could not be checked: %v", file, err)
				}
			}
			assertNativeDirectory(t, surface, true)
			assertNativeDirectory(t, skill, scenario != "owned" && scenario != "already absent")
			assertNativeDirectory(t, references, scenario == "nonempty" || scenario == "replaced" || scenario == "unproven")
			if scenario == "nonempty" && string(readFile(t, filepath.Join(references, "operator.txt"))) != "operator content\n" {
				t.Fatal("uninstall changed operator content")
			}
			if scenario == "preexisting" {
				info, err := os.Stat(skill)
				if err != nil || info.Mode().Perm() != 0o700 {
					t.Fatalf("preexisting directory mode changed: %v, %v", info, err)
				}
			}
		})
	}
}

func TestUninstallOwnedDirectoriesAfterSubsetRealization(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"claude-code", "codex"}, firstSource, secondSource)
	addDirectoryTestSkill(t, loader, firstSource)
	addDirectoryTestSkill(t, loader, secondSource)
	realizeProject(t, app, project)
	if _, err := app.service.Run(t.Context(), project, []string{"codex"}, realize.ModeApply); err != nil {
		t.Fatal(err)
	}
	if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{".claude", ".codex"} {
		assertNativeDirectory(t, filepath.Join(project, agent, "skills/acr__example__first__review"), false)
		assertNativeDirectory(t, filepath.Join(project, agent, "skills/acr__example__second__review"), true)
	}
	calls := loader.calls
	if _, err := app.service.Uninstall(t.Context(), project, secondSource, false); err != nil {
		t.Fatal(err)
	}
	if loader.calls != calls {
		t.Fatal("last uninstall unexpectedly loaded a package")
	}
	for _, agent := range []string{".claude", ".codex"} {
		assertNativeDirectory(t, filepath.Join(project, agent, "skills/acr__example__second__review"), false)
	}
}

func TestUninstallOwnedDirectoriesAfterCaseOnlyParentSpellingChange(t *testing.T) {
	project, loader, app := uninstallFixture(t, []string{"claude-code"}, firstSource)
	addDirectoryTestSkill(t, loader, firstSource)
	realizeProject(t, app, project)
	surface := filepath.Join(project, ".claude/skills")
	skill := filepath.Join(surface, "acr__example__first__review")
	references := filepath.Join(skill, "references")
	alternate := filepath.Join(skill, "References")
	original, err := os.Stat(references)
	if err != nil {
		t.Fatal(err)
	}
	initialAlias, err := os.Stat(alternate)
	alias := err == nil
	if alias && !os.SameFile(original, initialAlias) || err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture alias does not identify the original directory: %v", err)
	}
	const relative = ".claude/skills/acr__example__first__review"
	before := receiptDirectories(t, project)
	source := filepath.Join(loader.packages[firstSource].root, "skills/review")
	if err := os.Remove(filepath.Join(source, "references/guide.md")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(source, "references")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(source, "References/new.md"), []byte("# New guide\n"), 0o644)
	realizeProject(t, app, project)
	info, err := os.Stat(alternate)
	if err != nil || os.SameFile(original, info) != alias {
		t.Fatalf("upgraded directory identity: expected alias=%t, got %v, %v", alias, info, err)
	}
	assertNativeDirectory(t, references, alias || !before[relative+"/references"])
	after := receiptDirectories(t, project)
	if !alias && after[relative+"/references"] {
		t.Fatal("receipt retained the dropped directory")
	}
	if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	unproven := !after[relative+"/References"] && !(alias && before[relative+"/references"])
	assertNativeDirectory(t, alternate, unproven)
	assertNativeDirectory(t, skill, unproven || !before[relative] || !before[relative+"/references"])
	assertNativeDirectory(t, surface, true)
}

func assertNativeDirectory(t *testing.T, name string, exists bool) {
	t.Helper()
	info, err := os.Lstat(name)
	if exists && (err != nil || !info.IsDir()) || !exists && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("directory %s, want present=%t, got %v, %v", name, exists, info, err)
	}
}
