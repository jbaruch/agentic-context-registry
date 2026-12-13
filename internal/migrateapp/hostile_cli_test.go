package migrateapp

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func hostileSeedPlugin(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeJSON(t, root, ".tessl-plugin/plugin.json", map[string]any{
		"name":        "example/alpha",
		"version":     "1.0.0",
		"description": "alpha plugin",
		"private":     false,
		"repository":  "https://github.com/example/alpha",
		"rules":       []string{"rules/always.md"},
		"skills":      []string{"skills/review-change"},
		"hooks": map[string]any{
			"SessionStart": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "command", "command": "bash",
				"args": []string{"${TESSL_PLUGIN_DIR}/hooks/check-freshness.sh", "--fast"},
			}}}},
		},
	})
	writeFile(t, root, "rules/always.md", []byte("---\nalwaysApply: true\n---\n# Always\n"), 0o644)
	writeFile(t, root, "skills/review-change/SKILL.md", []byte("# Review\n"), 0o644)
	writeFile(t, root, "hooks/check-freshness.sh", []byte("#!/bin/sh\necho hook\n"), 0o755)
	return root
}

func hostileChmodTree(t *testing.T, root string, dirMode, fileMode os.FileMode) {
	t.Helper()
	var dirs, files []string
	err := filepath.WalkDir(root, func(name string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			dirs = append(dirs, name)
			return nil
		}
		files = append(files, name)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if err := os.Chmod(name, fileMode); err != nil {
			t.Fatal(err)
		}
	}
	for index := len(dirs) - 1; index >= 0; index-- {
		if err := os.Chmod(dirs[index], dirMode); err != nil {
			t.Fatal(err)
		}
	}
}

// --json purity on the success path: exactly one envelope on stdout, nothing on
// stderr, exit 0.
func TestHostileJSONSuccessStreamIsPure(t *testing.T) {
	t.Parallel()

	root := hostileSeedPlugin(t)
	notices := []string{"LICENSE", "LICENSE.md", "LICENSE.txt", "LICENCE", "LICENCE.md", "LICENCE.txt", "COPYING", "COPYING.md", "COPYING.txt", "UNLICENSE", "UNLICENSE.md", "UNLICENSE.txt"}
	const notice = "Original [helper](.tessl/plugins/example/alpha/skills/review-change/SKILL.md).\x00\r\n"
	for _, filename := range notices {
		writeFile(t, root, filename, []byte(notice), 0o644)
	}
	want := append([]string{manifest.Filename, "hooks/check-freshness.sh", "rules/always.md", "skills/review-change/SKILL.md"}, notices...)
	slices.Sort(want)
	app := NewApplication(nil, "test")
	for _, dryRun := range []bool{true, false} {
		args := []string{"migrate", "tessl-plugin", root, "--json"}
		if dryRun {
			args = append(args, "--dry-run")
		}
		stdout, stderr, exit := runCLI(t, app, args...)
		if exit != cli.ExitSuccess || stderr != "" || strings.Count(stdout, "\n") != 1 || !strings.HasSuffix(stdout, "\n") {
			t.Fatalf("dry-run=%t: exit=%d stdout=%q stderr=%q", dryRun, exit, stdout, stderr)
		}
		var envelope struct {
			OK      bool   `json:"ok"`
			Command string `json:"command"`
			Result  struct {
				ReportVersion            int `json:"reportVersion"`
				Wrote, DryRun            bool
				Manifest, SourceManifest string
				Package, Version         string
				PublishedFiles           []string
				Artifacts                []json.RawMessage
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(stdout), &envelope); err != nil {
			t.Fatalf("invalid JSON: %v (%q)", err, stdout)
		}
		result := envelope.Result
		if !envelope.OK || envelope.Command != "migrate" || result.ReportVersion != 1 ||
			result.Wrote == dryRun || result.DryRun != dryRun || result.Manifest != manifest.Filename ||
			result.SourceManifest != "plugin.json" || result.Package != "example/alpha" || result.Version != "1.0.0" ||
			len(result.Artifacts) != 3 || !slices.Equal(result.PublishedFiles, want) {
			t.Fatalf("dry-run=%t: result=%+v, want files %v", dryRun, result, want)
		}
		for _, filename := range notices {
			if got, err := os.ReadFile(filepath.Join(root, filename)); err != nil || string(got) != notice {
				t.Errorf("%s bytes = %q, %v; want %q", filename, got, err, notice)
			}
		}
		if dryRun {
			if _, err := os.Stat(filepath.Join(root, manifest.Filename)); !os.IsNotExist(err) {
				t.Fatalf("dry run wrote manifest: %v", err)
			}
		}
	}
	if _, files, err := manifest.LoadListed(root, nil); err != nil || !slices.Equal(files, want) {
		t.Fatalf("converted inventory = %v, %v; want %v", files, err, want)
	}
}

// Text mode never prints JSON and never writes to stderr on success.
func TestHostileTextModeStreamIsPure(t *testing.T) {
	t.Parallel()

	root := hostileSeedPlugin(t)
	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl-plugin", root)
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("exit = %d stderr = %q", exitCode, stderr)
	}
	if strings.HasPrefix(strings.TrimSpace(stdout), "{") {
		t.Fatalf("text mode emitted JSON: %q", stdout)
	}
	if !strings.Contains(stdout, "plugin.json → "+manifest.Filename) {
		t.Fatalf("text output does not name the conversion: %q", stdout)
	}

	stdout, stderr, exitCode = runCLI(t, NewApplication(nil, "test"), "migrate", "tessl-plugin", root)
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("second run exit = %d stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, "Already current") {
		t.Fatalf("second run text = %q", stdout)
	}
}

// --dry-run leaves a read-only package untouched and still succeeds.
func TestHostileDryRunOnReadOnlyTree(t *testing.T) {
	t.Parallel()

	root := hostileSeedPlugin(t)
	hostileChmodTree(t, root, 0o555, 0o555)
	t.Cleanup(func() { hostileChmodTree(t, root, 0o755, 0o644) })

	stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"), "migrate", "tessl-plugin", root, "--dry-run", "--json")
	if exitCode != cli.ExitSuccess || stderr != "" {
		t.Fatalf("exit = %d stderr = %q", exitCode, stderr)
	}
	if !strings.Contains(stdout, `"dryRun":true`) || !strings.Contains(stdout, `"wrote":false`) {
		t.Fatalf("stdout = %q", stdout)
	}
	if _, err := os.Stat(filepath.Join(root, manifest.Filename)); !os.IsNotExist(err) {
		t.Fatalf("dry-run wrote %s: %v", manifest.Filename, err)
	}
}
