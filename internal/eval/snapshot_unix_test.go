//go:build darwin || linux

package eval

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestUnwritableResultsBeforeLaunch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("file permissions do not restrict root")
	}
	source := checkout(t, "a")
	commitFixture(t, source)
	dir := filepath.Join(source, "evals")
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := os.Chmod(dir, 0755); err != nil {
			t.Error(err)
		}
	}()
	bin := t.TempDir()
	write(t, bin, "claude", "#!/bin/bash\nset -euo pipefail\ntouch \"$0.launched\"\nexit 1\n")
	if code, _, diag := invoke(t, source); code != 0 {
		t.Errorf("preview: %d %s", code, diag)
	}
	input := cli.Invocation{EvalRun: true, EvalRunner: "claude-code", EvalRepeats: 3}
	_, err := runInstalled(t.Context(), input, source, "fixture", filepath.Join(bin, "claude"), prepareClaude)
	if err == nil || !strings.Contains(err.Error(), "writable") {
		t.Errorf("run: %v", err)
	}
	if _, err := os.Stat(filepath.Join(bin, "claude.launched")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected CLI launch: %v", err)
	}
}

func TestDirtyPreviewBeforeSpend(t *testing.T) {
	src := checkout(t, "a")
	commitFixture(t, src)
	added := filepath.Join(src, "new")
	write(t, src, "new/agent-plugin.yaml", "")
	if code, _, diag := invoke(t, added); code != 1 || !strings.Contains(diag, "requires committed inputs") {
		t.Fatalf("uncommitted package: %d %s", code, diag)
	}
	if code, _, diag := invoke(t, filepath.Join(src, "evals")); code != 1 || !strings.Contains(diag, "check the package path") {
		t.Fatalf("no package here: %d %s", code, diag)
	}
	if err := os.RemoveAll(added); err != nil {
		t.Fatal(err)
	}
	task := "evals/a/task.md"
	write(t, src, task, "staged only")
	cmd := exec.CommandContext(t.Context(), "git", "-C", src, "add", "--", task)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("stage fixture: %s: %v", out, err)
	}
	write(t, src, task, "Find a route.")
	check := func(path string) {
		t.Helper()
		code, _, diag := invoke(t, src)
		if code != 1 || !strings.Contains(diag, "status --short --ignored -- "+path) || !strings.Contains(diag, "acr eval "+src) || strings.Contains(diag, "github.com") {
			t.Fatalf("dirty preview: %d %s", code, diag)
		}
	}
	check("evals/a/task.md")
	cmd = exec.CommandContext(t.Context(), "git", "-C", src, "restore", "--staged", "--", task)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("restore fixture index: %s: %v", out, err)
	}
	// Git can consider line-ending conversions and mode changes clean.
	// Eval compares its selected inputs directly with the commit.
	hook := filepath.Join(src, "hooks/check.sh")
	original, err := os.ReadFile(hook)
	if err != nil {
		t.Fatal(err)
	}
	write(t, src, "hooks/check.sh", strings.ReplaceAll(string(original), "\n", "\r\n"))
	check("hooks/check.sh")
	write(t, src, "hooks/check.sh", string(original))
	if err := os.Chmod(hook, 0644); err != nil {
		t.Fatal(err)
	}
	check("hooks/check.sh")
	if err := os.Chmod(hook, 0755); err != nil {
		t.Fatal(err)
	}
	write(t, src, ".git/info/exclude", "skills/search/private.txt\n")
	write(t, src, "skills/search/private.txt", "untracked")
	check("skills/search/private.txt")
	if err := os.Remove(filepath.Join(src, "skills/search/private.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, src, ".git/info/exclude", "evals/draft/\n")
	write(t, src, "evals/draft/task.md", "draft")
	write(t, src, "evals/draft/criteria.json", rubric)
	check("evals/draft/criteria.json")
}

func TestCommittedInvalidManifest(t *testing.T) {
	source := checkout(t, "a")
	if err := os.RemoveAll(filepath.Join(source, "skills/search")); err != nil {
		t.Fatal(err)
	}
	commitFixture(t, source)
	_, _, err := previewSuite(t.Context(), cli.Invocation{}, source)
	var failure *cli.Error
	if !errors.As(err, &failure) || failure.Field != "artifacts.skills[0].path" || failure.Code != "path_not_found" {
		t.Fatalf("got %+v", err)
	}
}

func TestSnapshotKeepsLiteralGitInputs(t *testing.T) {
	source := checkout(t, "a")
	const task = "Read the literal $Format:%H$."
	write(t, source, ".gitattributes", "evals/a/task.md export-subst\n")
	write(t, source, "evals/a/task.md", task)
	write(t, source, "unrelated.txt", "unrelated repository content")
	commitFixture(t, source)
	dir := filepath.Join(t.TempDir(), "source")
	if _, err := snapshot(t.Context(), source, dir, "", true); err != nil {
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

func TestLiveSuiteBeforeProbe(t *testing.T) {
	for _, what := range []string{"ancestor", "results"} {
		t.Run(what, func(t *testing.T) {
			src := checkout(t, "a")
			body, err := os.ReadFile(filepath.Join(src, "agent-plugin.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			write(t, src, "agent-plugin.yaml", strings.Replace(string(body), "schemaVersion: 2", "schemaVersion: 5\nevals: checks/scenarios", 1))
			write(t, src, "checks/scenarios/README.md", "suite")
			if err := os.Rename(filepath.Join(src, "evals/a"), filepath.Join(src, "checks/scenarios/a")); err != nil {
				t.Fatal(err)
			}
			commitFixture(t, src)
			if code, _, diag := invoke(t, src); code != 0 {
				t.Fatal(diag)
			}
			path, target := "checks/scenarios/results.json", "README.md"
			if what == "ancestor" {
				path, target = "checks", "moved"
				if err := os.Rename(filepath.Join(src, path), filepath.Join(src, target)); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Symlink(target, filepath.Join(src, path)); err != nil {
				t.Fatal(err)
			}
			if code, _, diag := invoke(t, src); code != 1 || !strings.Contains(diag, "symlink") {
				t.Errorf("preview: %d %s", code, diag)
			}
			_, err = reviewFixture(t, src, "exit 8", "[]", ":", "treatment")
			if err == nil || !strings.Contains(err.Error(), "symlink") {
				t.Errorf("expected refusal before version probe: %v", err)
			}
		})
	}
}
