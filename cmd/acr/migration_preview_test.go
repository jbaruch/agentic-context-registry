package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestMigrationPreviewShowsSelectedAgentsAndRemovalEffects(t *testing.T) {
	binary := journeyBuiltBinary(t)
	for _, tc := range []struct {
		name, effect, label string
		tracked             bool
	}{
		{name: "delete-untracked", effect: "delete-file", label: "delete file"},
		{name: "keep-tracked", effect: "drop-ownership", label: "drop ownership (keep file unchanged)", tracked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, stateHome := verify8SeedTesslConsumer(t), t.TempDir()
			args := []string{"migrate", "tessl", "--project", root, "--vendor-unmapped", "--non-interactive"}
			run := func(extra ...string) string {
				t.Helper()
				stdout, stderr, code := hostileRunBinary(t, binary, stateHome, strings.NewReader(""), slices.Concat(args, extra)...)
				if code != 0 || stderr != "" {
					t.Fatalf("migrate %v exited %d: stdout=%q stderr=%q", extra, code, stdout, stderr)
				}
				return stdout
			}
			run("--json")
			const hook = ".cursor/hooks/legacy.sh"
			const content, mode = "#!/bin/sh\nexit 0\n", 0o750
			filename := filepath.Join(root, hook)
			if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filename, []byte(content), mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(filename, mode); err != nil {
				t.Fatal(err)
			}
			if tc.tracked {
				cmd := exec.CommandContext(t.Context(), "git", "add", "-f", "--", hook)
				cmd.Dir = root
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("track stale fixture: %v: %s", err, output)
				}
			}
			state, err := dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			ledger, err := realize.DecodeLedger(state.Lock.Realization)
			if err != nil {
				t.Fatal(err)
			}
			hash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(content)))
			ledger.Targets = append(ledger.Targets, realize.Target{
				Path: hook, Ownership: realize.OwnershipGenerated, OutputHash: hash, Mode: mode,
				Entries: []realize.Entry{{Source: "vendor:example/alpha", ArtifactID: "legacy", ArtifactKind: realize.ArtifactFile,
					SourcePath: "script.sh", Adapter: "cursor", AdapterVersion: "1", ManagedHash: hash}},
			})
			state.Lock.Realization, err = realize.EncodeLedger(ledger)
			if err != nil {
				t.Fatal(err)
			}
			if err := dependency.WriteState(root, state); err != nil {
				t.Fatal(err)
			}
			hookBefore, err := os.Stat(filename)
			if err != nil {
				t.Fatal(err)
			}

			before := snapshotProjectTree(t, root)
			text := run("--dry-run")
			if !strings.Contains(text, " Tessl packages for codex. Nothing was written.\n") || !strings.Contains(text, fmt.Sprintf("Earlier ACR output:\n  %s  %q\n", tc.label, hook)) {
				t.Fatalf("terminal preview is missing selection or planned effect:\n%s", text)
			}
			assertTreeUnchanged(t, before, root, "terminal migration preview")
			var envelope struct{ Result migrate.MigrationReport }
			if err := json.Unmarshal([]byte(run("--dry-run", "--json")), &envelope); err != nil {
				t.Fatal(err)
			}
			preview := envelope.Result
			want := migrate.MigrationOperation{Kind: "remove", Path: hook, Effect: tc.effect}
			if !preview.DryRun || preview.Wrote || !slices.Equal(preview.Project.Agents, []string{"codex"}) || !slices.Contains(preview.Plan.Operations, want) {
				t.Fatalf("JSON preview agents=%v wrote=%t plan=%+v, want %+v", preview.Project.Agents, preview.Wrote, preview.Plan, want)
			}
			assertTreeUnchanged(t, before, root, "JSON migration preview")
			if hookAfter, err := os.Stat(filename); err != nil || !os.SameFile(hookBefore, hookAfter) || !hookAfter.ModTime().Equal(hookBefore.ModTime()) {
				t.Fatalf("preview rewrote the stale hook: %v", err)
			}

			run("--json")
			state, err = dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			ledger, err = realize.DecodeLedger(state.Lock.Realization)
			if err != nil || slices.ContainsFunc(ledger.Targets, func(target realize.Target) bool { return target.Path == hook }) {
				t.Fatalf("apply did not release ownership of %s: %v", hook, err)
			}
			if info, err := os.Stat(filename); tc.tracked {
				if err != nil || info.Mode().Perm() != mode {
					t.Fatalf("apply did not keep the tracked file and mode: %v, %v", info, err)
				}
				if data, err := os.ReadFile(filename); err != nil || string(data) != content {
					t.Fatalf("apply changed tracked content: %q, %v", data, err)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("apply did not remove the untracked file: %v, %v", info, err)
			}
		})
	}
}
