//go:build darwin || linux

package eval

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDirtyPreviewBeforeSpend(t *testing.T) {
	src := checkout(t, "a")
	commitFixture(t, src)
	task := "evals/a/task.md"
	write(t, src, task, "staged only")
	cmd := exec.CommandContext(t.Context(), "git", "-C", src, "add", "--", task)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("stage fixture: %s: %v", out, err)
	}
	write(t, src, task, "Find a route.")
	check := func() {
		t.Helper()
		code, _, diag := invoke(t, src)
		if code != 1 || !strings.Contains(diag, "Commit changes") {
			t.Fatalf("dirty preview: %d %s", code, diag)
		}
	}
	check()
	cmd = exec.CommandContext(t.Context(), "git", "-C", src, "restore", "--staged", "--", task)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restore fixture index: %s: %v", out, err)
	}
	write(t, src, ".git/info/exclude", "evals/draft/\n")
	write(t, src, "evals/draft/task.md", "draft")
	write(t, src, "evals/draft/criteria.json", rubric)
	check()
}

func TestSnapshotKeepsLiteralGitInputs(t *testing.T) {
	source := checkout(t, "a")
	const task = "Read the literal $Format:%H$."
	write(t, source, ".gitattributes", "evals/a/task.md export-subst\n")
	write(t, source, "evals/a/task.md", task)
	write(t, source, "unrelated.txt", "unrelated repository content")
	commitFixture(t, source)
	dir := filepath.Join(t.TempDir(), "source")
	if _, err := snapshot(t.Context(), source, dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "evals/a/task.md"))
	if err != nil || string(data) != task {
		t.Errorf("literal task: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "unrelated.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Error("snapshot included an unrelated file")
	}
}
