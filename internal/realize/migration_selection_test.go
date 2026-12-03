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
			removal := migrate.MigrationOperation{Kind: string(realize.OperationRemove), Path: staleCursorHook, Effect: "delete-file"}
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
	for _, tc := range []struct {
		name                                                       string
		obstructed, syncFailure, replaceReceipt, checkpointFailure bool
	}{
		{name: "immediate"},
		{name: "retained-journal", obstructed: true},
		{name: "retained-durability-gate", syncFailure: true},
		{name: "retained-unrecorded-checkpoint", checkpointFailure: true},
		{name: "independent-receipt", replaceReceipt: true},
		{name: "independent-receipt-during-recovery", obstructed: true, replaceReceipt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := vendorSupersedeFixture(t, false)
			seedStaleCursorHook(t, root)
			seedReceiptBeforePull(t, root)
			app := migrateapp.NewApplication(mappedVendorRemote(t), "test")
			run := func(dryRun bool) (migrate.MigrationReport, error) {
				result, err := app.Execute(t.Context(), cli.Invocation{
					Command: cli.CommandMigrate, Subcommand: "tessl", ProjectDirectory: root,
					Mappings: []string{"zeta/alpha=github:zeta/alpha@latest"}, NonInteractive: true, DryRun: dryRun,
				})
				report, _ := result.Value.(migrate.MigrationReport)
				return report, err
			}
			removal := migrate.MigrationOperation{Kind: "remove", Path: staleCursorHook, Effect: "delete-file"}
			if report, err := run(true); err != nil || report.Wrote || !slices.Contains(report.Plan.Operations, removal) {
				t.Fatalf("preview with a pulled lock did not plan the receipt-backed removal: wrote=%t, err=%v", report.Wrote, err)
			}
			const vendor = vendorRoot + "alpha"
			const receipt = ".agents/.acr-applied.json"
			receiptPath := filepath.Join(root, receipt)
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
			var replacement os.FileInfo
			var replacedState fileState
			replaceReceipt := func() {
				t.Helper()
				// Even a byte-identical replacement has an independent generation.
				replacedState = readState(receipt)
				alternate := filepath.Join(filepath.Dir(receiptPath), "alternate-receipt")
				if err := os.WriteFile(alternate, []byte(replacedState.content), replacedState.mode.Perm()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(alternate, receiptPath); err != nil {
					t.Fatal(err)
				}
				var err error
				replacement, err = os.Stat(receiptPath)
				if err != nil {
					t.Fatal(err)
				}
			}
			original, err := os.Stat(filepath.Join(root, vendor))
			if err != nil {
				t.Fatal(err)
			}
			originalTree, err := realize.PlanVendorTreeRetirement(root, vendor)
			if err != nil {
				t.Fatal(err)
			}
			var restoreSync, restoreCheckpointWrite func()
			t.Cleanup(realize.FailVendorCleanupSync(func() error {
				assertVendorPathExists(t, root, staleCursorHook, false)
				assertVendorPathExists(t, root, vendor, false)
				if source := vendorLockSource(t, root); source != "github:zeta/alpha" {
					t.Fatalf("cleanup started before the new lock was published: %s", source)
				}
				if tc.replaceReceipt && !tc.obstructed {
					replaceReceipt()
				}
				if tc.obstructed {
					// An occupied output path prevents automatic restoration.
					if err := os.Mkdir(filepath.Join(root, staleCursorHook), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if tc.syncFailure {
					restoreSync = realize.FailRollbackParentSync("hooks")
					t.Cleanup(restoreSync)
				}
				if tc.checkpointFailure {
					restoreCheckpointWrite = realize.FailRollbackCheckpointWrite()
					t.Cleanup(restoreCheckpointWrite)
				}
				return syscall.EIO
			}))
			_, err = run(false)
			if !errors.Is(err, syscall.EIO) {
				t.Fatalf("migration with cleanup sync failure = %v, want EIO", err)
			}
			var incomplete *realize.IncompleteRecoveryError
			if tc.checkpointFailure {
				if !errors.As(err, &incomplete) || !errors.Is(incomplete.RecoveryErr, syscall.EIO) ||
					!strings.Contains(incomplete.RecoveryErr.Error(), "record restored generation") || readState(staleCursorHook) != before[staleCursorHook] {
					t.Fatalf("expected restored hook with an unrecorded generation: %v", err)
				}
				restoreCheckpointWrite()
				journal := filepath.Join(incomplete.JournalDir, "manifest.json")
				unchanged := map[string]fileState{staleCursorHook: readState(staleCursorHook), receipt: readState(receipt), journal: readState(journal)}
				for range 2 {
					rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), root)
					if rolledBack || err == nil || !strings.Contains(err.Error(), "cannot verify restored file identity") ||
						!strings.Contains(err.Error(), staleCursorHook) || !strings.Contains(err.Error(), incomplete.JournalDir) {
						t.Fatalf("recovery without a recorded generation: rolledBack=%t, err=%v", rolledBack, err)
					}
				}
				if report, err := run(true); report.Wrote || err == nil || !strings.Contains(err.Error(), "pending_transaction") {
					t.Fatalf("dry run with retained checkpoint: wrote=%t, err=%v", report.Wrote, err)
				}
				for name, state := range unchanged {
					if readState(name) != state {
						t.Errorf("recovery or dry run changed %s", name)
					}
				}
				return
			}
			if tc.obstructed || tc.syncFailure {
				if !errors.As(err, &incomplete) {
					t.Fatalf("migration with blocked restoration = %v, want retained rollback", err)
				}
				assertVendorPathExists(t, root, incomplete.JournalDir, true)
				if tc.replaceReceipt {
					replaceReceipt()
				}
				if tc.obstructed {
					if !strings.Contains(err.Error(), staleCursorHook) {
						t.Fatalf("obstructed rollback did not name %s: %v", staleCursorHook, err)
					}
					if err := os.Remove(filepath.Join(root, staleCursorHook)); err != nil {
						t.Fatal(err)
					}
				}
				if tc.syncFailure {
					if readState(staleCursorHook) != before[staleCursorHook] || !strings.Contains(err.Error(), "sync rollback directory") {
						t.Fatalf("expected restored hook with unconfirmed durability: %v", err)
					}
					if _, err := realize.RecoverTransactionsWithStatus(t.Context(), root); !errors.Is(err, syscall.EIO) {
						t.Fatalf("recovery without durable parent sync did not stay blocked: %v", err)
					}
					assertVendorPathExists(t, root, incomplete.JournalDir, true)
					restoreSync()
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
			if tc.replaceReceipt {
				if info, err := os.Stat(receiptPath); err != nil || !os.SameFile(info, replacement) || readState(receipt) != replacedState {
					t.Fatalf("rollback overwrote the independent receipt: %v", err)
				}
				_, err := run(true)
				assertStaleHookConflict(t, err)
				return
			}
			if report, err := run(true); err != nil || report.Wrote || !slices.Contains(report.Plan.Operations, removal) {
				t.Fatalf("preview after rollback did not plan the same removal: wrote=%t, err=%v", report.Wrote, err)
			}
			if report, err := run(false); err != nil || !report.Wrote {
				t.Fatalf("retry wrote=%t, err=%v", report.Wrote, err)
			}
			assertVendorPathExists(t, root, staleCursorHook, false)
			assertVendorPathExists(t, root, vendor, false)
			assertVendorContents(t, root, vendorRoot+"operator/notes.md", "User vendor content.\n")
		})
	}
}

func seedReceiptBeforePull(t *testing.T, root string) {
	t.Helper()
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	for i, target := range ledger.Targets {
		if target.Path != staleCursorHook {
			continue
		}
		project, err := os.OpenRoot(root)
		if err != nil {
			t.Fatal(err)
		}
		defer project.Close()
		receipt, err := realize.EncodeAppliedReceipt(project, realize.Ledger{Targets: []realize.Target{target}})
		if err != nil {
			t.Fatal(err)
		}
		writeVendorFixture(t, root, ".agents/.acr-applied.json", string(receipt), 0o644)
		// Simulate a pulled lock that describes newer generated bytes on the
		// same path. The checkout and its bound receipt still have the old bytes.
		hash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("#!/bin/sh\nexit 0\n")))
		ledger.Targets[i].OutputHash = hash
		ledger.Targets[i].Entries[0].ManagedHash = hash
		state.Lock.Realization, err = realize.EncodeLedger(ledger)
		if err != nil {
			t.Fatal(err)
		}
		if err := dependency.WriteState(root, state); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("missing fixture target %s", staleCursorHook)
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
