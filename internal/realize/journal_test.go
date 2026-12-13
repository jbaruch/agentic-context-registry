package realize

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func TestCanceledRealizationDoesNotPublishJournal(t *testing.T) {
	project := t.TempDir()
	const config = "schemaVersion: 2\nagents: [cursor]\n"
	const target = ".cursor/rules/generated.mdc"
	writeFile(t, project, "agents.yaml", config)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finalize := bindStateFinalizer(project, func(next Ledger) ([]StateFile, error) {
		cancel()
		return testAppliedStateFinalizer(next)
	})
	originalWriter := rootedJournalFileWriter
	t.Cleanup(func() { rootedJournalFileWriter = originalWriter })
	rootedJournalFileWriter = func(*os.Root, string, []byte, os.FileMode) error {
		t.Fatal("canceled realization attempted a durable write")
		return nil
	}
	_, err := NewEngine().RunStateFiles(ctx, project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, Ledger{},
		[]Intent{testIntent(target, "generated rule\n", OwnershipGenerated)}, ModeApply, finalize)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("realize = %v, want ordinary cancellation", err)
	}
	if got := readFile(t, project, "agents.yaml"); got != config {
		t.Fatalf("canceled realization changed agents.yaml: %q", got)
	}
	for _, name := range []string{target, ".agents"} {
		if _, err := os.Lstat(filepath.Join(project, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("canceled realization left %s: %v", name, err)
		}
	}
}

func TestOverlongSelectedComponentRefusedBeforeJournal(t *testing.T) {
	project := t.TempDir()
	source := "github:example/plugins#" + strings.Repeat("p", 230)
	name := "acr___example__plugins__" + strings.Repeat("p", 230) + "__artifact"
	target := ".codex/hooks/" + name + "/run.sh"
	intent := testIntent(target, "hook\n", OwnershipGenerated)
	intent.Entries[0].Source = source
	originalID := transactionID
	t.Cleanup(func() { transactionID = originalID })
	transactionID = func() (string, error) {
		t.Fatal("attempted to create a journal for an impossible destination")
		return "", nil
	}
	_, err := NewEngine().Run(project, testLedger(), []Intent{intent}, ModeApply, func(Ledger) error { return nil })
	if err == nil || !strings.Contains(err.Error(), target) || !strings.Contains(err.Error(), "255 bytes") {
		t.Fatalf("expected a component-length error for %s, got %v", target, err)
	}
	for _, path := range []string{".codex", transactionDirectory} {
		if _, err := os.Stat(filepath.Join(project, path)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("refusal left %s: %v", path, err)
		}
	}
}

func TestRecoveryKeepsPublishedOverlongTargetLiteral(t *testing.T) {
	project := t.TempDir()
	name := "acr___example__plugins__" + strings.Repeat("p", 230) + "__artifact"
	target := ".codex/hooks/" + name + "/run.sh"
	manifest := journalManifest{
		SchemaVersion: journalSchemaVersion, ID: "interrupted",
		Entries: []journalEntry{{Path: target, AfterExists: true, AfterHash: contentHash([]byte("hook\n")), AfterMode: 0o755}},
	}
	writeJournalFixture(t, project, manifest, nil)
	journal := filepath.Join(transactionDirectory, manifest.ID, journalManifestFilename)
	pending := readFile(t, project, journal)
	// The previous writer reached mkdir before it encountered the overlong name.
	writeFile(t, project, ".codex/hooks/local", "preserve\n")
	rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project)
	var conflict *RecoveryConflictError
	if rolledBack || !errors.As(err, &conflict) || readFile(t, project, journal) != pending {
		t.Fatalf("recovery did not preserve the conflicting journal: %t, %v", rolledBack, err)
	}
	// Restore the known absent parent while preserving the operator's file.
	if err := os.Rename(filepath.Join(project, ".codex/hooks"), filepath.Join(project, "saved-hooks")); err != nil {
		t.Fatal(err)
	}
	rolledBack, err = RecoverTransactionsWithStatus(t.Context(), project)
	if err != nil || !rolledBack || readFile(t, project, "saved-hooks/local") != "preserve\n" {
		t.Fatalf("recovery after restoring the before-state: %t, %v", rolledBack, err)
	}
}

func TestInterruptedMigrationRecoversBeforeRetry(t *testing.T) {
	if os.Getenv("ACR_TEST_JOURNAL_CHILD") == "1" {
		transactionID = func() (string, error) { return os.Getenv("ACR_TEST_TRANSACTION_ID"), nil }
		killAfter, err := strconv.Atoi(os.Getenv("ACR_TEST_KILL_AFTER_RENAME"))
		if err != nil || killAfter < 1 {
			os.Exit(88)
		}
		renames := 0
		transactionRenameHook = func(string) {
			renames++
			if renames == killAfter {
				os.Exit(86)
			}
		}
		project := os.Getenv("ACR_TEST_PROJECT")
		_, _ = NewEngine().RunStateFiles(t.Context(), project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, Ledger{}, nil, ModeApply, bindStateFinalizer(project, testAppliedStateFinalizer))
		os.Exit(87)
	}
	project := t.TempDir()
	command := exec.Command(os.Args[0], "-test.run=^TestInterruptedMigrationRecoversBeforeRetry$")
	command.Env = append(os.Environ(),
		"ACR_TEST_JOURNAL_CHILD=1",
		"ACR_TEST_PROJECT="+project,
		"ACR_TEST_TRANSACTION_ID=tx-test-1",
		"ACR_TEST_KILL_AFTER_RENAME=2",
	)
	err := command.Run()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 86 {
		t.Fatalf("child error = %v", err)
	}
	journal := filepath.Join(project, transactionDirectory, "tx-test-1", journalManifestFilename)
	if info, err := os.Stat(journal); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("journal manifest = %v, %v", info, err)
	}
	if err := RecoverTransactions(t.Context(), project); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".agents/.acr-applied.json", ".agents/.gitignore", ".agents/registry.lock", "agents.yaml"} {
		if _, err := os.Stat(filepath.Join(project, name)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("recovery left transactional state %s: %v", name, err)
		}
	}
	if _, err := NewEngine().RunStateFiles(t.Context(), project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, Ledger{}, nil, ModeApply, bindStateFinalizer(project, testAppliedStateFinalizer)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(journal); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered journal remains: %v", err)
	}
	plan, err := NewEngine().RunStateFiles(t.Context(), project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, Ledger{}, nil, ModeDryRun, bindStateFinalizer(project, testAppliedStateFinalizer))
	if err != nil {
		t.Fatal(err)
	}
	if plan.HasChanges() {
		t.Fatalf("third plan = %#v, want empty", plan)
	}

	assertJournalBarrierOrder(t)
}

func assertJournalBarrierOrder(t *testing.T) {
	t.Helper()
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "agents.yaml"), []byte("schemaVersion: 2\nagents: [claude-code]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	originalHook := transactionRenameHook
	originalWriter := rootedJournalFileWriter
	originalSync := rootedJournalDirectorySync
	originalRename := rootedJournalRename
	originalID := transactionID
	t.Cleanup(func() {
		transactionRenameHook = originalHook
		rootedJournalFileWriter = originalWriter
		rootedJournalDirectorySync = originalSync
		rootedJournalRename = originalRename
		transactionID = originalID
	})

	var events []string
	relative := func(filename string) string {
		value, err := filepath.Rel(project, filename)
		if err != nil {
			t.Fatal(err)
		}
		return filepath.ToSlash(value)
	}
	transactionID = func() (string, error) { return "order-test", nil }
	transactionRenameHook = func(target string) { events = append(events, "target-rename:"+target) }
	rootedJournalDirectorySync = func(directory *os.File) error {
		if err := originalSync(directory); err != nil {
			return err
		}
		events = append(events, "sync-dir:"+relative(filepath.Clean(directory.Name())))
		return nil
	}
	rootedJournalRename = func(root *os.Root, oldPath, newPath string) error {
		if err := originalRename(root, oldPath, newPath); err != nil {
			return err
		}
		events = append(events, "journal-rename:"+relative(filepath.Join(root.Name(), oldPath))+"->"+relative(filepath.Join(root.Name(), newPath)))
		return nil
	}
	rootedJournalFileWriter = func(root *os.Root, filename string, content []byte, mode os.FileMode) error {
		if err := originalWriter(root, filename, content, mode); err != nil {
			return err
		}
		events = append(events, "write-synced-file:"+relative(filepath.Join(root.Name(), filename)))
		return nil
	}

	if _, err := NewEngine().RunStateFiles(t.Context(), project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, Ledger{}, nil, ModeApply, bindStateFinalizer(project, testStateFinalizer)); err != nil {
		t.Fatal(err)
	}
	wantPrefix := []string{
		"write-synced-file:.agents/.acr-transactions/.staging-order-test/before/000001",
		"write-synced-file:.agents/.acr-transactions/.staging-order-test/manifest.json",
		"sync-dir:.agents/.acr-transactions/.staging-order-test/before",
		"sync-dir:.agents/.acr-transactions/.staging-order-test",
		"journal-rename:.agents/.acr-transactions/.staging-order-test->.agents/.acr-transactions/order-test",
		"sync-dir:.agents/.acr-transactions",
		"target-rename:.agents/registry.lock",
	}
	if len(events) < len(wantPrefix) || !reflect.DeepEqual(events[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("journal barrier events = %#v, want prefix %#v", events, wantPrefix)
	}
}

func bindStateFinalizer(project string, finalize StateFinalizer) StateFinalizer {
	return func(ledger Ledger) ([]StateFile, error) {
		files, err := finalize(ledger)
		if err != nil {
			return nil, err
		}
		for i := range files {
			before, _, err := ReadStateFile(project, files[i].Path)
			if err != nil {
				return nil, err
			}
			files[i].BeforeExists = before.BeforeExists
			files[i].BeforeContent = before.BeforeContent
			files[i].BeforeMode = before.BeforeMode
		}
		return files, nil
	}
}

func testStateFinalizer(Ledger) ([]StateFile, error) {
	return []StateFile{
		{Path: "agents.yaml", Content: []byte("schemaVersion: 2\nagents: [codex]\n"), Mode: 0o644},
		{Path: ".agents/registry.lock", Content: []byte("schemaVersion: 2\n"), Mode: 0o644},
	}, nil
}

func testAppliedStateFinalizer(ledger Ledger) ([]StateFile, error) {
	files, err := testStateFinalizer(ledger)
	return append(files,
		StateFile{Path: ".agents/.acr-applied.json", Content: []byte("receipt after\n"), Mode: 0o644},
		StateFile{Path: ".agents/.gitignore", Content: []byte("/.acr-applied.json\n"), Mode: 0o644},
	), err
}

func TestAppliedStateRollsBackWithOutputs(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(strconv.FormatBool(existing), func(t *testing.T) {
			project := t.TempDir()
			paths := []string{"agents.yaml", ".agents/registry.lock", ".agents/.acr-applied.json", ".agents/.gitignore"}
			if existing {
				for _, name := range paths {
					writeFile(t, project, name, "before\n")
					if err := os.Chmod(filepath.Join(project, name), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			injected := errors.New("injected output write failure")
			setTransactionWriter(t, func(root *os.Root, operation Operation) (bool, error) {
				if operation.Path == ".agents/.acr-applied.json" {
					data, err := root.ReadFile(".agents/.gitignore")
					if err != nil || string(data) != "/.acr-applied.json\n" {
						t.Fatalf("receipt preceded its ignore rule: %q, %v", data, err)
					}
				}
				replaced, err := writeOperation(root, operation)
				if err == nil && operation.Path == "generated/rule.md" {
					return replaced, injected
				}
				return replaced, err
			})
			_, err := NewEngine().RunStateFiles(t.Context(), project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, Ledger{}, []Intent{
				testIntent("generated/rule.md", "managed\n", OwnershipGenerated),
			}, ModeApply, bindStateFinalizer(project, testAppliedStateFinalizer))
			if !errors.Is(err, injected) {
				t.Fatalf("apply error = %v", err)
			}
			for _, name := range append(paths, "generated/rule.md") {
				info, statErr := os.Stat(filepath.Join(project, name))
				if existing && name != "generated/rule.md" {
					if statErr != nil || info.Mode().Perm() != 0o600 || readFile(t, project, name) != "before\n" {
						t.Fatalf("rollback changed %s: %v, %v", name, info, statErr)
					}
				} else if !errors.Is(statErr, os.ErrNotExist) {
					t.Fatalf("rollback left %s: %v", name, statErr)
				}
			}
		})
	}
}

func TestRealizeRecoversPendingMigrationJournalBeforePlan(t *testing.T) {
	project := t.TempDir()
	source, target := compactJournalRule()
	writeFile(t, project, target, "before\n")
	seedInterruptedJournal(t, project, target, []byte("after\n"))

	plan, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if plan.HasChanges() {
		t.Fatalf("post-recovery plan has changes: %#v", plan)
	}
	if got := readFile(t, project, target); got != "before\n" {
		t.Fatalf("recovered target = %q", got)
	}

	before := testTarget(target, "before\n", OwnershipGenerated)
	after := testIntent(target, "after\n", OwnershipGenerated)
	before.Entries[0].Source = source
	after.Entries[0].Source = source
	plan, err = NewEngine().Run(project, testLedger(before), []Intent{after}, ModeApply, func(Ledger) error { return nil })
	if err != nil || readFile(t, project, target) != "after\n" {
		t.Fatalf("retry after rollback failed: %v", err)
	}
	plan, err = NewEngine().Run(project, plan.NextLedger, []Intent{after}, ModeDryRun, nil)
	if err != nil || plan.HasChanges() {
		t.Fatalf("retry did not converge: %#v, %v", plan, err)
	}
}

func TestRecoverApplyFailureRestoresJournaledWrites(t *testing.T) {
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "owned.md"), []byte("before\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	seedInterruptedJournal(t, project, "owned.md", []byte("after\n"))

	injected := errors.New("injected apply failure")
	journalDir := filepath.Join(project, transactionDirectory, "test-transaction")
	claim, err := claimTransactions(project)
	if err != nil {
		t.Fatal(err)
	}
	defer claim.Close()
	err = recoverApplyFailure(claim, "test-transaction", injected)
	if !errors.Is(err, injected) || !strings.Contains(err.Error(), "the transaction's recorded changes were rolled back") {
		t.Fatalf("recoverApplyFailure() error = %v", err)
	}
	if got := readFile(t, project, "owned.md"); got != "before\n" {
		t.Fatalf("recovered content = %q, want before image", got)
	}
	info, err := os.Stat(filepath.Join(project, "owned.md"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("recovered mode = %v, %v, want 0644", info.Mode().Perm(), err)
	}
	if _, err := os.Stat(journalDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovered journal remains: %v", err)
	}
}

func TestRecoverApplyFailureRequiresExactCanonicalJournal(t *testing.T) {
	const id = "test-transaction"
	for _, evidence := range []string{"missing", "staged", "missing manifest", "unreadable manifest", "wrong ID"} {
		t.Run(evidence, func(t *testing.T) {
			project := t.TempDir()
			writeFile(t, project, "owned.md", "before\n")
			seedInterruptedJournal(t, project, "owned.md", []byte("after\n"))
			parent := filepath.Join(project, transactionDirectory)
			canonical := filepath.Join(parent, id)
			manifest := filepath.Join(canonical, journalManifestFilename)
			replace := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			switch evidence {
			case "missing":
				replace(os.RemoveAll(canonical))
			case "staged":
				replace(os.Rename(canonical, filepath.Join(parent, ".staging-complete-"+id)))
			case "missing manifest":
				replace(os.Remove(manifest))
			case "wrong ID":
				encoded := readFile(t, canonical, journalManifestFilename)
				replace(os.WriteFile(manifest, []byte(strings.Replace(encoded, id, "different-transaction", 1)), 0o600))
			}
			claim, err := claimTransactions(project)
			replace(err)
			defer claim.Close()
			before := treeSnapshot(t, project)
			if evidence == "unreadable manifest" {
				replace(os.Chmod(manifest, 0))
			}
			injected := errors.New("apply interrupted")
			err = recoverApplyFailure(claim, id, injected)
			var incomplete *IncompleteRecoveryError
			if !errors.Is(err, injected) || !errors.As(err, &incomplete) || incomplete.RecoveryErr == nil ||
				incomplete.JournalDir != transactionDirectory+"/"+id {
				t.Fatalf("expected unconfirmed rollback for exact journal, got %v", err)
			}
			if strings.Contains(err.Error(), "were rolled back") || strings.Contains(err.Error(), "preserved at") || strings.Contains(err.Error(), project) {
				t.Fatalf("false recovery result or leaked path: %v", err)
			}
			if evidence == "unreadable manifest" {
				info, err := os.Stat(manifest)
				replace(err)
				if info.Mode().Perm() != 0 {
					t.Fatalf("recovery changed manifest permissions to %v", info.Mode())
				}
				replace(os.Chmod(manifest, 0o600))
			}
			if !reflect.DeepEqual(before, treeSnapshot(t, project)) {
				t.Fatal("unproven rollback changed project state")
			}
		})
	}
}

func TestJournalRetirementReportsUnconfirmedCompletionAtEachSync(t *testing.T) {
	for _, failSync := range []int{1, 2} {
		t.Run(fmt.Sprintf("sync-%d", failSync), func(t *testing.T) {
			project := t.TempDir()
			writeFile(t, project, ".agents/keep", "pre-existing project state\n")
			sync, hook := rootedJournalDirectorySync, transactionRenameHook
			t.Cleanup(func() { rootedJournalDirectorySync, transactionRenameHook = sync, hook })
			applied := false
			transactionRenameHook = func(target string) {
				if target == "new.md" {
					applied = true
				}
			}
			syncs := 0
			injected := &os.PathError{Op: "fsync", Path: filepath.Join(project, transactionDirectory), Err: syscall.EIO}
			rootedJournalDirectorySync = func(directory *os.File) error {
				if applied && filepath.Base(filepath.Clean(directory.Name())) == filepath.Base(transactionDirectory) {
					syncs++
					if syncs == failSync {
						return injected
					}
				}
				return sync(directory)
			}
			_, err := NewEngine().RunStateFiles(t.Context(), project, testLedger(), Ledger{},
				[]Intent{testIntent("new.md", "generated\n", OwnershipGenerated)}, ModeApply,
				func(Ledger) ([]StateFile, error) { return nil, nil })
			if !errors.Is(err, injected) || !strings.Contains(err.Error(), "was not confirmed") ||
				strings.Contains(err.Error(), project) || strings.Contains(err.Error(), "fsync") ||
				strings.Contains(err.Error(), "were rolled back") || strings.Contains(err.Error(), "preserved at") {
				t.Fatalf("retirement diagnostic = %v", err)
			}
			if got := readFile(t, project, "new.md"); got != "generated\n" {
				t.Fatalf("retirement failure replayed rollback: %q", got)
			}
			notes, err := inspectTransactions(project)
			if err != nil || len(notes) != 2-failSync {
				t.Fatalf("inspection after sync failure = %v, %v", notes, err)
			}
			rootedJournalDirectorySync = sync
			if err := RecoverTransactions(t.Context(), project); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, project, "new.md"); got != "generated\n" {
				t.Fatalf("retry replayed rollback of a staged or retired journal: %q", got)
			}
		})
	}
}

func TestRecoveryConflictPreservesConcurrentEdit(t *testing.T) {
	project := t.TempDir()
	_, target := compactJournalRule()
	writeFile(t, project, target, "before\n")
	seedInterruptedJournal(t, project, target, []byte("after\n"))
	writeFile(t, project, target, "operator\n")
	journal := filepath.Join(transactionDirectory, "test-transaction", journalManifestFilename)
	pending := readFile(t, project, journal)
	_, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil })
	var conflict *RecoveryConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("error = %v, want RecoveryConflictError", err)
	}
	content, readErr := os.ReadFile(filepath.Join(project, target))
	if readErr != nil || string(content) != "operator\n" {
		t.Fatalf("concurrent edit = %q, %v", content, readErr)
	}
	if got := readFile(t, project, journal); got != pending {
		t.Fatal("recovery changed the conflicting journal")
	}
}

func compactJournalRule() (source, target string) {
	source = "github:example/plugins#" + strings.Repeat("p", 230)
	digest := strings.TrimPrefix(contentHash([]byte(source+"\x00artifact")), "sha256:")
	return source, ".cursor/rules/acr____" + digest + ".mdc"
}

func TestRecoveryRejectsJournalPathsOutsideProject(t *testing.T) {
	requireGit(t)

	t.Run("physical root", func(t *testing.T) {
		project := t.TempDir()
		if output, err := exec.Command("git", "init", "-q", project).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v: %s", err, output)
		}
		outside := t.TempDir()
		before := []byte("attacker-controlled\n")
		manifest := journalManifest{
			SchemaVersion: journalSchemaVersion,
			ID:            "crafted",
			Entries: []journalEntry{{
				Path: gitExcludePath, BeforeExists: true, BeforeHash: contentHash(before), BeforeSize: int64(len(before)), BeforeMode: 0o600,
				BeforeImage: "before/000000", AfterExists: false, GitExclusion: true, PhysicalRoot: outside, PhysicalPath: "victim",
			}},
		}
		writeJournalFixture(t, project, manifest, before)

		_, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil })
		var conflict *RecoveryConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("error = %v, want RecoveryConflictError", err)
		}
		if _, err := os.Stat(filepath.Join(outside, "victim")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("crafted journal wrote outside project: %v", err)
		}
		if _, err := os.Stat(filepath.Join(project, transactionDirectory, "crafted", journalManifestFilename)); err != nil {
			t.Fatalf("crafted journal was not preserved: %v", err)
		}
	})

	t.Run("before image", func(t *testing.T) {
		project := t.TempDir()
		before := []byte("before\n")
		if err := os.WriteFile(filepath.Join(project, "owned.md"), before, 0o644); err != nil {
			t.Fatal(err)
		}
		manifest := journalManifest{
			SchemaVersion: journalSchemaVersion,
			ID:            "crafted",
			Entries: []journalEntry{{
				Path: "owned.md", BeforeExists: true, BeforeHash: contentHash(before), BeforeSize: int64(len(before)), BeforeMode: 0o644,
				BeforeImage: "../outside", AfterExists: true, AfterHash: contentHash(before), AfterMode: 0o644,
			}},
		}
		writeJournalFixture(t, project, manifest, nil)

		_, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil })
		var conflict *RecoveryConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("error = %v, want RecoveryConflictError", err)
		}
	})
}

func writeJournalFixture(t *testing.T, project string, manifest journalManifest, before []byte) {
	t.Helper()
	journal := filepath.Join(project, transactionDirectory, manifest.ID)
	if err := os.MkdirAll(filepath.Join(journal, "before"), 0o700); err != nil {
		t.Fatal(err)
	}
	if before != nil {
		if err := os.WriteFile(filepath.Join(journal, "before", "000000"), before, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	encoded, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(journal, journalManifestFilename), append(encoded, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestClaimSetupMutationInspectsDisjointRecoveryWithoutApplyingIt(t *testing.T) {
	for _, test := range []struct {
		name, target string
		track        bool
		rooted       bool
		refuse       bool
	}{
		{name: "track with receipt ignore", target: ".agents/.gitignore", track: true, refuse: true},
		{name: "plain with receipt ignore", target: ".agents/.gitignore"},
		{name: "rooted with receipt ignore", target: ".agents/.gitignore", rooted: true, refuse: true},
		{name: "rooted with native output", target: ".cursor/rules/generated.mdc", rooted: true},
		{name: "track with native output", target: ".cursor/rules/generated.mdc", track: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			const current = "# generated locally\n"
			writeFile(t, root, test.target, current)
			writeJournalFixture(t, root, journalManifest{SchemaVersion: journalSchemaVersion, ID: "interrupted", Entries: []journalEntry{{
				Path: test.target, AfterExists: true, AfterHash: contentHash([]byte(current)), AfterMode: 0o644,
			}}}, nil)
			before := treeSnapshot(t, root)
			var release func() error
			var err error
			if test.rooted {
				project, openErr := os.OpenRoot(root)
				if openErr != nil {
					t.Fatal(openErr)
				}
				defer project.Close()
				release, err = ClaimRootSetupMutation(project)
			} else {
				_, release, err = ClaimSetupMutation(root, test.track)
			}
			if test.refuse {
				var conflict *RecoveryConflictError
				if !errors.As(err, &conflict) || conflict.ID != "interrupted" || !strings.Contains(err.Error(), test.target) {
					t.Fatalf("setup error = %v, want recovery conflict for %s", err, test.target)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				if err := release(); err != nil {
					t.Fatal(err)
				}
			}
			if after := treeSnapshot(t, root); !reflect.DeepEqual(before, after) {
				t.Fatal("checking setup admission changed the pending journal or its target")
			}
		})
	}
}

func TestClaimSetupMutationRechecksAfterClaim(t *testing.T) {
	root := t.TempDir()
	ops := defaultTransactionClaimOps()
	ops.lock = func(fd uintptr, acquire bool) error {
		if acquire {
			// Simulate another owner leaving a durable journal after preflight.
			writeJournalFixture(t, root, journalManifest{SchemaVersion: journalSchemaVersion, ID: "interrupted", Entries: []journalEntry{{
				Path: "agents.yaml", AfterExists: true, AfterHash: contentHash([]byte("agents: [cursor]\n")), AfterMode: 0o644,
			}}}, nil)
		}
		return setTransactionLock(fd, acquire)
	}
	_, release, err := claimSetupMutation(root, false, &ops)
	if release != nil {
		if err := release(); err != nil {
			t.Fatal(err)
		}
		t.Fatal("setup admitted a write over the new journal")
	}
	var conflict *RecoveryConflictError
	if !errors.As(err, &conflict) || conflict.ID != "interrupted" || !strings.Contains(err.Error(), "agents.yaml") {
		t.Fatalf("setup error = %v, want recovery conflict for the new journal", err)
	}
	if _, err := loadJournal(root, "interrupted"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, transactionLockPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("refused setup did not release its claim: %v", err)
	}
}

func TestUnsupportedJournalVersionFailsClosed(t *testing.T) {
	for _, version := range []int{0, 999} {
		version := version
		t.Run(decimal(version), func(t *testing.T) {
			project := t.TempDir()
			journal := filepath.Join(project, transactionDirectory, "old")
			if err := os.MkdirAll(journal, 0o700); err != nil {
				t.Fatal(err)
			}
			manifest := []byte(`{"schemaVersion":` + decimal(version) + `,"id":"old","entries":[]}` + "\n")
			if err := os.WriteFile(filepath.Join(journal, journalManifestFilename), manifest, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeDryRun, nil)
			var unsupported *UnsupportedJournalVersionError
			if !errors.As(err, &unsupported) {
				t.Fatalf("error = %v, want UnsupportedJournalVersionError", err)
			}
			if _, _, err := ClaimSetupMutation(project, false); !errors.As(err, &unsupported) {
				t.Fatalf("setup error = %v, want UnsupportedJournalVersionError", err)
			}
			stored, readErr := os.ReadFile(filepath.Join(journal, journalManifestFilename))
			if readErr != nil || string(stored) != string(manifest) {
				t.Fatalf("journal changed = %q, %v", stored, readErr)
			}
		})
	}
}

func TestReadOnlyCommandPendingJournalWritesNothing(t *testing.T) {
	for _, mode := range []Mode{ModeDryRun, ModeCheck} {
		project := t.TempDir()
		journal := filepath.Join(project, transactionDirectory, "pending")
		if err := os.MkdirAll(journal, 0o700); err != nil {
			t.Fatal(err)
		}
		manifest := []byte(`{"schemaVersion":1,"id":"pending","entries":[]}` + "\n")
		if err := os.WriteFile(filepath.Join(journal, journalManifestFilename), manifest, 0o600); err != nil {
			t.Fatal(err)
		}
		for _, filename := range []string{filepath.Join(project, transactionDirectory, "pending", journalManifestFilename)} {
			if err := os.Chmod(filename, 0o444); err != nil {
				t.Fatal(err)
			}
		}
		for _, directory := range []string{journal, filepath.Dir(journal), filepath.Join(project, ".agents"), project} {
			if err := os.Chmod(directory, 0o555); err != nil {
				t.Fatal(err)
			}
		}
		t.Cleanup(func() {
			for _, directory := range []string{project, filepath.Join(project, ".agents"), filepath.Dir(journal), journal} {
				_ = os.Chmod(directory, 0o755)
			}
		})
		_, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, mode, nil)
		var pending *PendingTransactionError
		if !errors.As(err, &pending) {
			t.Fatalf("%s error = %v, want PendingTransactionError", mode, err)
		}
		if _, statErr := os.Stat(filepath.Join(project, transactionLockPath)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("%s created transaction lock: %v", mode, statErr)
		}
	}
}

func TestTransactionLockUnavailableFailsClosed(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		busy bool
	}{{"enolck", syscall.ENOLCK, false}, {"eopnotsupp", syscall.EOPNOTSUPP, false}, {"busy", syscall.EWOULDBLOCK, true}} {
		t.Run(test.name, func(t *testing.T) {
			project := t.TempDir()
			ops := defaultTransactionClaimOps()
			ops.lock = func(uintptr, bool) error { return test.err }
			engine := NewEngine()
			engine.claimOps = &ops
			_, err := engine.Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil })
			if test.busy {
				var busy *TransactionBusyError
				if !errors.As(err, &busy) {
					t.Fatalf("error = %v, want TransactionBusyError", err)
				}
			} else {
				var unavailable *TransactionLockUnavailableError
				if !errors.As(err, &unavailable) {
					t.Fatalf("error = %v, want TransactionLockUnavailableError", err)
				}
			}
			// A failed claimant cannot retire its lock. A later mutator can
			// reuse it but must preserve it as pre-existing state.
			before := treeSnapshot(t, project)
			if _, ok := before[transactionLockPath]; !ok {
				t.Fatal("failed acquisition did not leave a lock to borrow")
			}
			if err := RecoverTransactions(t.Context(), project); err != nil {
				t.Fatal(err)
			}
			if after := treeSnapshot(t, project); !reflect.DeepEqual(before, after) {
				t.Fatalf("successful recovery changed claim residue: before=%v, after=%v", before, after)
			}
		})
	}
}

func TestEngineRunReturnsClaimCloseError(t *testing.T) {
	injected := errors.New("injected unlock failure")
	ops := defaultTransactionClaimOps()
	ops.lock = func(_ uintptr, acquire bool) error {
		if !acquire {
			return injected
		}
		return nil
	}
	project := t.TempDir()
	engine := NewEngine()
	engine.claimOps = &ops
	_, err := engine.Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil })
	if !errors.Is(err, injected) {
		t.Fatalf("Run() error = %v, want claim close failure", err)
	}
}

func TestRecoveryConflictErrorNamesJournalAndSafeEndStates(t *testing.T) {
	t.Parallel()
	message := (&RecoveryConflictError{ID: "pending-123", Detail: "owned.md has unexpected content"}).Error()
	for _, want := range []string{".agents/.acr-transactions/pending-123", "journal before-state", "journal after-state"} {
		if !strings.Contains(message, want) {
			t.Fatalf("RecoveryConflictError.Error() = %q, want %q", message, want)
		}
	}
}

func TestConcurrentRecoveryIsSerializedByJournalClaim(t *testing.T) {
	project := t.TempDir()
	holder, err := claimTransactions(project)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(filepath.Join(project, transactionLockPath))
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil })
	var busy *TransactionBusyError
	if !errors.As(err, &busy) {
		t.Fatalf("contender error = %v, want TransactionBusyError", err)
	}
	after, err := os.ReadFile(filepath.Join(project, transactionLockPath))
	if err != nil || string(after) != string(before) {
		t.Fatalf("contender changed claim = %q, %v", after, err)
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestPartialBeforeImageIsNeverRestored(t *testing.T) {
	for _, test := range []struct {
		name    string
		corrupt func(*testing.T, string)
	}{
		{
			name: "truncated before-image",
			corrupt: func(t *testing.T, project string) {
				beforeImage := filepath.Join(project, transactionDirectory, "test-transaction", "before", "000000")
				if err := os.WriteFile(beforeImage, []byte("truncated"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "missing canonical manifest",
			corrupt: func(t *testing.T, project string) {
				manifest := filepath.Join(project, transactionDirectory, "test-transaction", journalManifestFilename)
				if err := os.Remove(manifest); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := t.TempDir()
			if err := os.WriteFile(filepath.Join(project, "owned.md"), []byte("before\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			seedInterruptedJournal(t, project, "owned.md", []byte("after\n"))
			test.corrupt(t, project)
			_, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil })
			var conflict *RecoveryConflictError
			if !errors.As(err, &conflict) {
				t.Fatalf("error = %v, want RecoveryConflictError", err)
			}
			content, readErr := os.ReadFile(filepath.Join(project, "owned.md"))
			if readErr != nil || string(content) != "after\n" {
				t.Fatalf("target changed = %q, %v", content, readErr)
			}
		})
	}
}

func TestStaleTransactionStagingIsNonBlocking(t *testing.T) {
	project := t.TempDir()
	staging := filepath.Join(project, transactionDirectory, ".staging-old")
	if err := os.MkdirAll(staging, 0o700); err != nil {
		t.Fatal(err)
	}
	plan, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeDryRun, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.TransactionNotes) != 1 || plan.TransactionNotes[0].Code != "stale_transaction_staging" {
		t.Fatalf("notes = %#v", plan.TransactionNotes)
	}
	if _, err := os.Stat(staging); err != nil {
		t.Fatalf("dry-run removed staging: %v", err)
	}
	if _, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, nil, ModeApply, func(Ledger) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("apply retained staging: %v", err)
	}
}

func seedInterruptedJournal(t *testing.T, project, target string, after []byte) {
	t.Helper()
	claim, err := claimTransactions(project)
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := snapshotFile(root, target)
	if err != nil {
		t.Fatal(err)
	}
	originalID := transactionID
	transactionID = func() (string, error) { return "test-transaction", nil }
	operation := Operation{Kind: OperationUpdate, Path: target, BeforeHash: snapshot.hash, AfterHash: contentHash(after), Mode: 0o644, content: after, beforeExists: true, beforeMode: 0o644}
	_, err = createJournal(t.Context(), claim, []preparedOperation{{operation: operation, root: root, path: target, snapshot: snapshot}}, VendorTreeChanges{}, nil)
	transactionID = originalID
	if err != nil {
		t.Fatal(err)
	}
	if _, err := writeOperation(root, operation); err != nil {
		t.Fatal(err)
	}
	if err := root.Close(); err != nil {
		t.Fatal(err)
	}
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
}

func decimal(value int) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 4)
	for value > 0 {
		digits = append(digits, byte('0'+value%10))
		value /= 10
	}
	for left, right := 0, len(digits)-1; left < right; left, right = left+1, right-1 {
		digits[left], digits[right] = digits[right], digits[left]
	}
	return string(digits)
}
