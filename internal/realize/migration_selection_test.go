//go:build !windows

package realize_test

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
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
			seedStaleCursorHook(t, root, staleCursorHook, "legacy")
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
	const secondHook = ".cursor/hooks/second.sh"
	const caseAlias = ".cursor/hooks/Legacy.sh"
	for _, tc := range []struct {
		name, alias                                                             string
		obstructed, syncFailure, replaceReceipt, checkpointFailure, brokenAlias bool
		checkpointsBeforeFailure                                                int
	}{
		{name: "immediate"},
		{name: "retained-journal", obstructed: true},
		{name: "retained-durability-gate", syncFailure: true},
		{name: "retained-unrecorded-checkpoint", checkpointFailure: true},
		{name: "partial-checkpoint-with-independent-receipt", checkpointFailure: true, checkpointsBeforeFailure: 1, replaceReceipt: true},
		{name: "independent-receipt", replaceReceipt: true},
		{name: "independent-receipt-during-recovery", obstructed: true, replaceReceipt: true},
		{name: "case-only-lock-path", alias: caseAlias},
		{name: "case-only-lock-path-during-recovery", alias: caseAlias, syncFailure: true},
		{name: "diverged-filesystem-alias", alias: ".cursor/hooks/related.sh", brokenAlias: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := vendorSupersedeFixture(t, false)
			seedStaleCursorHook(t, root, staleCursorHook, "legacy")
			hook := staleCursorHook
			if tc.alias != "" {
				hook = tc.alias
				aliasPath := filepath.Join(root, hook)
				originalPath := filepath.Join(root, staleCursorHook)
				if tc.brokenAlias {
					if err := os.Link(originalPath, aliasPath); err != nil {
						t.Fatal(err)
					}
				}
				original, err := os.Stat(originalPath)
				if err != nil {
					t.Fatal(err)
				}
				alias, err := os.Stat(aliasPath)
				if hook == caseAlias && errors.Is(err, os.ErrNotExist) {
					t.Skip("native probe found a case-sensitive filesystem")
				}
				if err != nil || !os.SameFile(original, alias) {
					t.Fatalf("fixture paths do not name the same file: %v", err)
				}
			}
			lockPaths := map[string]string{staleCursorHook: hook}
			hooks := []string{hook}
			if tc.checkpointsBeforeFailure != 0 {
				seedStaleCursorHook(t, root, secondHook, "second")
				lockPaths[secondHook] = secondHook
				hooks = append(hooks, secondHook)
			}
			seedReceiptBeforePull(t, root, lockPaths)
			app := migrateapp.NewApplication(mappedVendorRemote(t), "test")
			run := func(dryRun bool) (migrate.MigrationReport, error) {
				result, err := app.Execute(t.Context(), cli.Invocation{
					Command: cli.CommandMigrate, Subcommand: "tessl", ProjectDirectory: root,
					Mappings: []string{"zeta/alpha=github:zeta/alpha@latest"}, NonInteractive: true, DryRun: dryRun,
				})
				report, _ := result.Value.(migrate.MigrationReport)
				return report, err
			}
			assertPreview := func() {
				t.Helper()
				report, err := run(true)
				if err != nil || report.Wrote {
					t.Fatalf("preview with a pulled lock: wrote=%t, err=%v", report.Wrote, err)
				}
				for _, name := range hooks {
					removal := migrate.MigrationOperation{Kind: "remove", Path: name, Effect: "delete-file"}
					if !slices.Contains(report.Plan.Operations, removal) {
						t.Fatalf("preview did not plan the receipt-backed removal of %s", name)
					}
				}
			}
			assertPreview()
			const vendor = vendorRoot + "alpha"
			const receipt = ".agents/.acr-applied.json"
			receiptPath := filepath.Join(root, receipt)
			names := append([]string{"agents.yaml", ".agents/registry.lock", "CLAUDE.md"}, hooks...)
			if hook != staleCursorHook {
				names = append(names, staleCursorHook)
			}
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
				if tc.checkpointFailure {
					replacedState.content += "\n"
				}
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
				for _, name := range hooks {
					assertVendorPathExists(t, root, name, false)
				}
				assertVendorPathExists(t, root, vendor, false)
				if source := vendorLockSource(t, root); source != "github:zeta/alpha" {
					t.Fatalf("cleanup started before the new lock was published: %s", source)
				}
				if tc.replaceReceipt && !tc.obstructed && !tc.checkpointFailure {
					replaceReceipt()
				}
				if tc.obstructed {
					// An occupied output path prevents automatic restoration.
					if err := os.Mkdir(filepath.Join(root, hook), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				if tc.syncFailure {
					restoreSync = realize.FailRollbackParentSync("hooks")
					t.Cleanup(restoreSync)
				}
				if tc.checkpointFailure {
					restoreCheckpointWrite = realize.FailRollbackCheckpointWrite(tc.checkpointsBeforeFailure)
					t.Cleanup(restoreCheckpointWrite)
				}
				return syscall.EIO
			}))
			_, err = run(false)
			if !errors.Is(err, syscall.EIO) {
				t.Fatalf("migration with cleanup sync failure = %v, want EIO", err)
			}
			var incomplete *realize.IncompleteRecoveryError
			if tc.checkpointFailure || tc.brokenAlias {
				if !errors.As(err, &incomplete) {
					t.Fatalf("expected pending rollback: %v", err)
				}
				unproven := hooks[len(hooks)-1]
				diagnostic := "cannot verify restored receipt path"
				if tc.checkpointFailure {
					diagnostic = "cannot verify restored file identity"
					if !errors.Is(incomplete.RecoveryErr, syscall.EIO) || !strings.Contains(incomplete.RecoveryErr.Error(), "record restored generation") ||
						!strings.Contains(incomplete.RecoveryErr.Error(), unproven) {
						t.Fatalf("expected unrecorded generation for %s: %v", unproven, err)
					}
					restoreCheckpointWrite()
				}
				if tc.replaceReceipt {
					replaceReceipt()
				}
				journal := filepath.Join(incomplete.JournalDir, "manifest.json")
				unchanged := map[string]fileState{receipt: readState(receipt), journal: readState(journal)}
				for _, name := range append(slices.Clone(hooks), staleCursorHook) {
					unchanged[name] = readState(name)
					if unchanged[name] != before[name] {
						t.Fatalf("rollback did not restore the bytes and mode of %s", name)
					}
				}
				for range 2 {
					rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), root)
					if rolledBack || err == nil || !strings.Contains(err.Error(), diagnostic) ||
						!strings.Contains(err.Error(), unproven) || !strings.Contains(err.Error(), incomplete.JournalDir) {
						t.Fatalf("recovery without verified evidence: rolledBack=%t, err=%v", rolledBack, err)
					}
				}
				if tc.replaceReceipt {
					if info, err := os.Stat(receiptPath); err != nil || !os.SameFile(info, replacement) {
						t.Fatalf("recovery replaced the edited receipt: %v", err)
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
					if !strings.Contains(err.Error(), hook) {
						t.Fatalf("obstructed rollback did not name %s: %v", hook, err)
					}
					if err := os.Remove(filepath.Join(root, hook)); err != nil {
						t.Fatal(err)
					}
				}
				if tc.syncFailure {
					if readState(hook) != before[hook] || !strings.Contains(err.Error(), "sync rollback directory") {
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
			if tc.alias != "" {
				ledger, err := realize.DecodeAppliedReceipt([]byte(readVendorContents(t, root, receipt)))
				if err != nil || len(ledger.Targets) != 1 || ledger.Targets[0].Path != staleCursorHook {
					t.Fatalf("rollback did not keep the original receipt path: targets=%v, err=%v", ledger.Targets, err)
				}
			}
			assertPreview()
			if report, err := run(false); err != nil || !report.Wrote {
				t.Fatalf("retry wrote=%t, err=%v", report.Wrote, err)
			}
			assertVendorPathExists(t, root, hook, false)
			assertVendorPathExists(t, root, vendor, false)
			assertVendorContents(t, root, vendorRoot+"operator/notes.md", "User vendor content.\n")
		})
	}
}

func TestMigrationRollbackKeepsTrackedReceiptTarget(t *testing.T) {
	for _, test := range []struct {
		name    string
		replace bool
	}{
		{name: "unchanged"},
		{name: "same-bytes replacement", replace: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			const receipt = ".agents/.acr-applied.json"
			root := vendorSupersedeFixture(t, false)
			seedTrackedReceiptTarget(t, root)
			app := migrateapp.NewApplication(mappedVendorRemote(t), "test")
			run := func(dryRun bool) (migrate.MigrationReport, error) {
				result, err := app.Execute(t.Context(), cli.Invocation{
					Command: cli.CommandMigrate, Subcommand: "tessl", ProjectDirectory: root, DryRun: dryRun,
					Mappings: []string{"zeta/alpha=github:zeta/alpha@latest"}, NonInteractive: true,
				})
				report, _ := result.Value.(migrate.MigrationReport)
				return report, err
			}
			target := filepath.Join(root, staleCursorHook)
			stat := func() os.FileInfo {
				t.Helper()
				info, err := os.Stat(target)
				if err != nil {
					t.Fatal(err)
				}
				return info
			}
			before := stat()
			content := readVendorContents(t, root, staleCursorHook)
			lock := readVendorContents(t, root, ".agents/registry.lock")
			assertTarget := func(want os.FileInfo) {
				t.Helper()
				got := stat()
				if !os.SameFile(want, got) || got.Mode() != want.Mode() || !got.ModTime().Equal(want.ModTime()) {
					t.Fatal("migration rewrote the retained target")
				}
				assertVendorContents(t, root, staleCursorHook, content)
			}
			assertPreview := func() {
				t.Helper()
				report, err := run(true)
				drop := migrate.MigrationOperation{Kind: "remove", Path: staleCursorHook, Effect: "drop-ownership"}
				if err != nil || report.Wrote || !slices.Contains(report.Plan.Operations, drop) {
					t.Fatalf("preview did not plan ownership-only removal: %+v, %v", report.Plan, err)
				}
			}
			assertPreview()
			var forwardReceipt string
			restore := realize.FailVendorCleanupSync(func() error {
				assertTarget(before)
				forwardReceipt = readVendorContents(t, root, receipt)
				if test.replace {
					replacement := filepath.Join(root, "replacement.sh")
					if err := os.WriteFile(replacement, []byte(content), before.Mode().Perm()); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(replacement, before.Mode().Perm()); err != nil {
						t.Fatal(err)
					}
					if err := os.Rename(replacement, target); err != nil {
						t.Fatal(err)
					}
					before = stat()
				}
				return syscall.EIO
			})
			t.Cleanup(restore)
			_, err := run(false)
			restore()
			if !errors.Is(err, syscall.EIO) {
				t.Fatalf("migration error = %v, want EIO", err)
			}
			assertTarget(before)
			assertVendorContents(t, root, ".agents/registry.lock", lock)
			assertVendorPathExists(t, root, vendorRoot+"alpha", true)
			var incomplete *realize.IncompleteRecoveryError
			if test.replace {
				if !errors.As(err, &incomplete) {
					t.Fatalf("rollback accepted a replacement generation: %v", err)
				}
				rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), root)
				if rolledBack || err == nil || !strings.Contains(err.Error(), staleCursorHook) {
					t.Fatalf("recovery accepted a replacement generation: rolledBack=%t, err=%v", rolledBack, err)
				}
				assertVendorPathExists(t, root, incomplete.JournalDir, true)
				assertVendorContents(t, root, receipt, forwardReceipt)
				assertTarget(before)
				return
			}
			if errors.As(err, &incomplete) {
				t.Fatalf("rollback did not complete: %v", err)
			}
			assertPreview()
			if report, err := run(false); err != nil || !report.Wrote {
				t.Fatalf("retry wrote=%t, err=%v", report.Wrote, err)
			}
			assertTarget(before)
			assertVendorPathExists(t, root, vendorRoot+"alpha", false)
		})
	}
}

func seedTrackedReceiptTarget(t *testing.T, root string) {
	t.Helper()
	seedStaleCursorHook(t, root, staleCursorHook, "legacy")
	for _, args := range [][]string{{"init", "-q"}, {"add", "-f", "--", staleCursorHook}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	seedReceiptBeforePull(t, root, map[string]string{staleCursorHook: staleCursorHook})
}

func seedReceiptBeforePull(t *testing.T, root string, lockPaths map[string]string) {
	t.Helper()
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	var previous realize.Ledger
	for i, target := range ledger.Targets {
		lockPath, ok := lockPaths[target.Path]
		if !ok {
			continue
		}
		target.Entries = slices.Clone(target.Entries)
		previous.Targets = append(previous.Targets, target)
		// The pulled lock describes newer bytes, possibly with another spelling.
		hash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("#!/bin/sh\nexit 0\n")))
		ledger.Targets[i].Path = lockPath
		ledger.Targets[i].OutputHash = hash
		ledger.Targets[i].Entries[0].ManagedHash = hash
	}
	if len(previous.Targets) != len(lockPaths) {
		t.Fatalf("expected %d receipt-backed fixture targets, found %d", len(lockPaths), len(previous.Targets))
	}
	project, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	receipt, err := realize.EncodeAppliedReceipt(project, previous)
	if err != nil {
		t.Fatal(err)
	}
	writeVendorFixture(t, root, ".agents/.acr-applied.json", string(receipt), 0o644)
	state.Lock.Realization, err = realize.EncodeLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
}

func seedStaleCursorHook(t *testing.T, root, hook, artifact string) {
	t.Helper()
	// A previous selection left a generated hook in the lock. A hook script
	// without its native config is not evidence of a live Tessl Cursor install.
	const content = "#!/bin/sh\r\nexit 0\r\n"
	const mode = 0o750
	writeVendorFixture(t, root, hook, content, mode)
	if err := os.Chmod(filepath.Join(root, hook), mode); err != nil {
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
		Path: hook, Mode: mode, Ownership: realize.OwnershipGenerated, OutputHash: hash,
		Entries: []realize.Entry{{
			Source: "vendor:zeta/alpha", ArtifactID: artifact, ArtifactKind: realize.ArtifactFile,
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
