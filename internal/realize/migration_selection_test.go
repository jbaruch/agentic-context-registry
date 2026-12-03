package realize_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/migrateapp"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const staleCursorHook = ".cursor/hooks/legacy.sh"

func TestMigrationUsesPersistedAgentSelection(t *testing.T) {
	for _, edited := range []bool{false, true} {
		t.Run(fmt.Sprintf("edited=%t", edited), func(t *testing.T) {
			root := vendorSupersedeFixture(t, false)
			seedStaleCursorHook(t, root)
			const foreign = ".cursor/hooks/operator.sh"
			writeVendorFixture(t, root, foreign, "operator script\n", 0o755)
			if edited {
				writeVendorFixture(t, root, staleCursorHook, "operator edit\n", 0o755)
			}
			before := map[string]string{}
			for _, name := range []string{"agents.yaml", ".agents/registry.lock", ".agents/.acr-applied.json", "CLAUDE.md", staleCursorHook, foreign} {
				before[name] = readVendorContents(t, root, name)
			}
			app := migrateapp.NewApplication(mappedVendorRemote(t), "test")
			invocation := cli.Invocation{
				Command: cli.CommandMigrate, Subcommand: "tessl", ProjectDirectory: root,
				VendorUnmapped: true, NonInteractive: true, DryRun: true,
			}
			result, err := app.Execute(t.Context(), invocation)
			for name, want := range before {
				assertVendorContents(t, root, name, want)
			}
			invocation.DryRun = false
			if edited {
				assertStaleHookConflict(t, err)
				_, err = app.Execute(t.Context(), invocation)
				assertStaleHookConflict(t, err)
				for name, want := range before {
					assertVendorContents(t, root, name, want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			preview := result.Value.(migrate.MigrationReport)
			removal := migrate.MigrationOperation{Kind: string(realize.OperationRemove), Path: staleCursorHook}
			if preview.Wrote || !preview.Plan.LedgerChanged || !slices.Contains(preview.Plan.Operations, removal) {
				t.Fatalf("preview wrote=%t, ledger changed=%t, operations=%v", preview.Wrote, preview.Plan.LedgerChanged, preview.Plan.Operations)
			}
			result, err = app.Execute(t.Context(), invocation)
			if err != nil {
				t.Fatal(err)
			}
			applied := result.Value.(migrate.MigrationReport)
			state, err := dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			if !applied.Wrote || !reflect.DeepEqual(applied.Plan, preview.Plan) ||
				!slices.Equal(preview.Project.Agents, []string{"claude-code"}) || !slices.Equal(state.Project.Agents, preview.Project.Agents) ||
				!reflect.DeepEqual(state.Lock.Realization, preview.Lock.Realization) {
				t.Fatalf("preview and apply disagree on the persisted selection or changes: agents=%v, wrote=%t", state.Project.Agents, applied.Wrote)
			}
			ledger, err := realize.DecodeLedger(state.Lock.Realization)
			if err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(ledger.Targets, func(target realize.Target) bool { return target.Path == staleCursorHook }) ||
				!slices.ContainsFunc(ledger.Targets, func(target realize.Target) bool { return target.Path == "CLAUDE.md" }) {
				t.Fatal("ledger retained the stale hook or lost the active Claude output")
			}
			assertVendorPathExists(t, root, staleCursorHook, false)
			assertVendorContents(t, root, "CLAUDE.md", before["CLAUDE.md"])
			assertVendorContents(t, root, foreign, before[foreign])
		})
	}
}

func assertStaleHookConflict(t *testing.T, err error) {
	t.Helper()
	var conflict *realize.ConflictError
	if !errors.As(err, &conflict) || !slices.ContainsFunc(conflict.Operations, func(operation realize.Operation) bool {
		return operation.Path == staleCursorHook && operation.Kind == realize.OperationConflict
	}) {
		t.Fatalf("migration of edited stale output = %v, want a conflict naming %s", err, staleCursorHook)
	}
}

func TestMigrationSelectionRollsBackWithVendorCleanup(t *testing.T) {
	for _, obstructed := range []bool{false, true} {
		t.Run(fmt.Sprintf("obstructed=%t", obstructed), func(t *testing.T) {
			root := vendorSupersedeFixture(t, false)
			seedStaleCursorHook(t, root)
			const vendor = vendorRoot + "alpha"
			names := []string{"agents.yaml", ".agents/registry.lock", "CLAUDE.md", staleCursorHook}
			type fileState struct {
				content string
				mode    os.FileMode
			}
			readState := func(name string) fileState {
				t.Helper()
				info, err := os.Stat(filepath.Join(root, name))
				if err != nil {
					t.Fatal(err)
				}
				return fileState{readVendorContents(t, root, name), info.Mode()}
			}
			before := make(map[string]fileState)
			for _, name := range names {
				before[name] = readState(name)
			}
			original, err := os.Stat(filepath.Join(root, vendor))
			if err != nil {
				t.Fatal(err)
			}
			originalTree, err := realize.PlanVendorTreeRetirement(root, vendor)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(realize.FailVendorCleanupSync(func() error {
				assertVendorPathExists(t, root, staleCursorHook, false)
				assertVendorPathExists(t, root, vendor, false)
				if source := vendorLockSource(t, root); source != "github:zeta/alpha" {
					t.Fatalf("cleanup started before the new lock was published: %s", source)
				}
				if obstructed {
					// An occupied output path prevents automatic restoration.
					if err := os.Mkdir(filepath.Join(root, staleCursorHook), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				return syscall.EIO
			}))
			_, err = runMappedVendorMigration(t, root, false)
			if !errors.Is(err, syscall.EIO) {
				t.Fatalf("migration with cleanup sync failure = %v, want EIO", err)
			}
			var incomplete *realize.IncompleteRecoveryError
			if obstructed {
				if !errors.As(err, &incomplete) || !strings.Contains(err.Error(), staleCursorHook) {
					t.Fatalf("migration with blocked restoration = %v, want retained rollback for %s", err, staleCursorHook)
				}
				assertVendorPathExists(t, root, incomplete.JournalDir, true)
				if err := os.Remove(filepath.Join(root, staleCursorHook)); err != nil {
					t.Fatal(err)
				}
				if rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), root); err != nil || !rolledBack {
					t.Fatalf("recovery after clearing obstruction: rolledBack=%t, err=%v", rolledBack, err)
				}
				assertVendorPathExists(t, root, incomplete.JournalDir, false)
			} else if errors.As(err, &incomplete) {
				t.Fatalf("unobstructed rollback failed: %v", err)
			}
			for _, name := range names {
				if got := readState(name); got != before[name] {
					t.Errorf("rollback changed the bytes or mode of %s", name)
				}
			}
			if current, err := os.Stat(filepath.Join(root, vendor)); err != nil || !os.SameFile(current, original) {
				t.Fatalf("rollback did not restore the original vendor directory: %v", err)
			}
			if current, err := realize.PlanVendorTreeRetirement(root, vendor); err != nil || current != originalTree {
				t.Fatalf("rollback did not preserve the vendor tree fingerprint: %v", err)
			}
			if report, err := runMappedVendorMigration(t, root, false); err != nil || !report.Wrote {
				t.Fatalf("retry wrote=%t, err=%v", report.Wrote, err)
			}
			assertVendorPathExists(t, root, staleCursorHook, false)
			assertVendorPathExists(t, root, vendor, false)
			assertVendorContents(t, root, vendorRoot+"operator/notes.md", "User vendor content.\n")
		})
	}
}

func seedStaleCursorHook(t *testing.T, root string) {
	t.Helper()
	// A previous selection left a generated hook in the lock. A hook script
	// without its native config is not evidence of a live Tessl Cursor install.
	const content = "#!/bin/sh\r\nexit 0\r\n"
	const mode = 0o750
	writeVendorFixture(t, root, staleCursorHook, content, mode)
	if err := os.Chmod(filepath.Join(root, staleCursorHook), mode); err != nil {
		t.Fatal(err)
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
		Path: staleCursorHook, Mode: mode, Ownership: realize.OwnershipGenerated, OutputHash: hash,
		Entries: []realize.Entry{{
			Source: "vendor:zeta/alpha", ArtifactID: "legacy", ArtifactKind: realize.ArtifactFile,
			SourcePath: "script.sh", Adapter: "cursor", AdapterVersion: "1", ManagedHash: hash,
		}},
	})
	state.Lock.Realization, err = realize.EncodeLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
}
