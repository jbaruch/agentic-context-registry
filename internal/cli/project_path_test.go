//go:build !windows

package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSelectedProjectNeverNamesAnotherDirectory(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"A/future", "A/gone", "B/child", "B/future"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for link, target := range map[string]string{"A/link": "../B/child", "A/project": "../B/child", "B/child/leaf": "../future"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	a := filepath.Join(root, "A")

	t.Chdir(filepath.Join(a, "project"))
	_, _, err = parseInvocation(CommandSkill, []string{"setup", "--project", "leaf"})
	if err == nil || !strings.Contains(err.Error(), filepath.Join(root, "B", "future")) {
		t.Errorf("skill setup through a symlinked directory: %v", err)
	}

	t.Chdir(a)
	if got := selectedProject("link/../missing/../future"); !filepath.IsAbs(got) || filepath.Clean(got) == got {
		t.Errorf("missing parent resolves to %s", got)
	}

	t.Chdir(filepath.Join(a, "gone"))
	if err := os.Remove(filepath.Join(a, "gone")); err != nil {
		t.Fatal(err)
	}
	if got := selectedProject("../link/.."); got != "../link/.." {
		if _, err := os.Stat(got); err == nil {
			t.Errorf("deleted working directory selects %s", got)
		}
	} else if _, err := os.Getwd(); err == nil {
		t.Error("relative project kept although the working directory is known")
	}
}

func TestSkillSetupSuggestionKeepsUncleanedProject(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"A/future", "B/child"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("../B/child", filepath.Join(root, "A/link")); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Join(root, "A"))
	_, _, err = parseInvocation(CommandSkill, []string{"setup", "--project", "link/../missing/../future"})
	if err == nil || strings.Contains(err.Error(), filepath.Join(root, "A", "future")) {
		t.Errorf("suggested a directory the typed path does not open: %v", err)
	}
}
