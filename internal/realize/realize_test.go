package realize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type fakeGitInspector struct {
	state gitContext
	err   error
}

func TestPlannerRejectsReservedFilesystemAliases(t *testing.T) {
	t.Parallel()
	for _, fixture := range []struct{ reserved, alias string }{
		{".git/config", ".GIT/config"},
		{"agents.yaml", "AGENTS.YAML"},
		{".agents/registry.lock", ".AGENTS/registry.lock"},
		{"agents.yaml", "instructions.md"},
	} {
		t.Run(fixture.alias, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, fixture.reserved, "reserved bytes\n")
			if fixture.alias == "instructions.md" {
				if err := os.Link(filepath.Join(root, fixture.reserved), filepath.Join(root, fixture.alias)); err != nil {
					t.Fatal(err)
				}
			} else if _, err := os.Stat(filepath.Join(root, fixture.alias)); errors.Is(err, os.ErrNotExist) {
				t.Skip("native probe found a case-sensitive filesystem")
			} else if err != nil {
				t.Fatal(err)
			}
			planner := newPlanner(fakeGitInspector{err: errors.New("Git must not run before location validation")})
			intent := testIntent(fixture.alias, "replacement\n", OwnershipGenerated)
			ledger := testLedger(testTarget(fixture.alias, "reserved bytes\n", OwnershipGenerated))
			for _, input := range []struct {
				name     string
				current  Ledger
				intents  []Intent
				retained []Ledger
			}{
				{name: "direct intent", current: testLedger(), intents: []Intent{intent}},
				{name: "ordinary ledger", current: ledger},
				{name: "retained ledger", current: testLedger(), retained: []Ledger{ledger}},
			} {
				t.Run(input.name, func(t *testing.T) {
					_, err := planner.Plan(root, input.current, input.intents, input.retained...)
					if err == nil || !strings.Contains(err.Error(), "reserved project state") || !strings.Contains(err.Error(), fixture.alias) {
						t.Fatalf("Plan() error = %v, want named reserved-location refusal before Git inspection", err)
					}
					if got := readFile(t, root, fixture.reserved); got != "reserved bytes\n" {
						t.Fatalf("reserved state changed to %q", got)
					}
					if _, err := os.Stat(filepath.Join(root, transactionDirectory)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("planning created a transaction: %v", err)
					}
				})
			}
		})
	}
}

func setTransactionWriter(t *testing.T, writer operationWriter) {
	t.Helper()
	original := transactionWriter
	transactionWriter = writer
	t.Cleanup(func() { transactionWriter = original })
}

func setTransactionParents(t *testing.T, creator parentDirectoryCreator) {
	t.Helper()
	original := transactionParents
	transactionParents = creator
	t.Cleanup(func() { transactionParents = original })
}

func applyJournaledTestPlan(projectDirectory string, plan Plan, finalize Finalizer) (err error) {
	claim, err := claimTransactions(projectDirectory)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, claim.Close()) }()
	if _, err := recoverPendingTransaction(context.Background(), claim); err != nil {
		return err
	}
	if err := cleanStagingTransactions(claim); err != nil {
		return err
	}
	for _, operation := range plan.Operations {
		if operation.GitExclusion && operation.physicalRoot != "" {
			layout, err := requireGitLayout(context.Background(), claim.project)
			if err != nil {
				return err
			}
			if err := claim.exclusion.acquire(context.Background(), claim.project, layout, ""); err != nil {
				return err
			}
		}
	}
	return applyPlanJournaled(context.Background(), plan, Ledger{}, finalize, VendorTreeChanges{}, claim)
}

func (fake fakeGitInspector) Inspect(_ context.Context, _ *os.Root, _ []string) (gitContext, error) {
	return fake.state, fake.err
}

func TestEngineModesAndIdempotency(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	engine := newEngine(newPlanner(fakeGitInspector{}))
	intent := testIntent(".agent/rules.md", "managed\n", OwnershipGenerated)
	current := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}

	dryPlan, err := engine.Run(root, current, []Intent{intent}, ModeDryRun, nil)
	if err != nil || len(dryPlan.Operations) != 1 || dryPlan.Operations[0].Kind != OperationCreate {
		t.Fatalf("Run(dry-run) = %#v, %v", dryPlan, err)
	}
	if _, err := os.Stat(filepath.Join(root, ".agent", "rules.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry-run created target: %v", err)
	}
	if _, err := engine.Run(root, current, []Intent{intent}, ModeCheck, nil); err == nil {
		t.Fatal("Run(check) error = nil, want unapplied changes")
	} else {
		var changes *ChangesError
		if !errors.As(err, &changes) {
			t.Fatalf("Run(check) error = %T %v, want ChangesError", err, err)
		}
	}

	var persisted Ledger
	applyPlan, err := engine.Run(root, current, []Intent{intent}, ModeApply, func(ledger Ledger) error {
		persisted = ledger
		return nil
	})
	if err != nil || !applyPlan.HasChanges() {
		t.Fatalf("Run(apply) = %#v, %v", applyPlan, err)
	}
	if got := readFile(t, root, intent.Path); got != "managed\n" {
		t.Fatalf("realized content = %q", got)
	}

	second, err := engine.Run(root, persisted, []Intent{intent}, ModeCheck, nil)
	if err != nil || second.HasChanges() || len(second.Operations) != 0 {
		t.Fatalf("second realization = %#v, %v, want empty plan", second, err)
	}
}

func TestEntryOrderDoesNotCreateDrift(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	engine := newEngine(newPlanner(fakeGitInspector{}))
	intent := testIntent("generated.md", "managed\n", OwnershipGenerated)
	entryA := testEntry("github:owner/a", "alpha", "managed-a\n")
	entryB := testEntry("github:owner/b", "bravo", "managed-b\n")
	intent.Entries = []Entry{entryA, entryB}
	var persisted Ledger
	if _, err := engine.Run(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(ledger Ledger) error {
		persisted = ledger
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	intent.Entries = []Entry{entryB, entryA}
	plan, err := engine.Run(root, persisted, []Intent{intent}, ModeCheck, nil)
	if err != nil || plan.HasChanges() || len(plan.Operations) != 0 {
		t.Fatalf("reordered entries produced drift: plan = %#v, err = %v", plan, err)
	}
}

func TestChangesErrorCountsLedgerOnlyChange(t *testing.T) {
	t.Parallel()

	err := (&ChangesError{Plan: Plan{LedgerChanged: true}}).Error()
	if err != "realization has 1 unapplied change(s)" {
		t.Fatalf("ChangesError.Error() = %q", err)
	}
}

func TestChangesErrorNamesAffectedPaths(t *testing.T) {
	t.Parallel()

	// A check that only says how many changes are pending leaves the reader
	// with no way to find out which. Naming them is the whole remedy.
	one := (&ChangesError{Plan: Plan{Operations: []Operation{
		{Kind: OperationCreate, Path: ".claude/skills/acr__example__alpha__advocate/SKILL.md"},
		{Kind: OperationPreserve, Path: "CLAUDE.md"},
	}}}).Error()
	if one != "realization has 1 unapplied change(s) for .claude/skills/acr__example__alpha__advocate/SKILL.md" {
		t.Fatalf("ChangesError.Error() = %q", one)
	}

	operations := make([]Operation, 0, 7)
	for _, path := range []string{"g", "f", "e", "d", "c", "b", "a"} {
		operations = append(operations, Operation{Kind: OperationCreate, Path: path})
	}
	many := (&ChangesError{Plan: Plan{Operations: operations}}).Error()
	if many != "realization has 7 unapplied change(s) for a, b, c, d, e and 2 more" {
		t.Fatalf("ChangesError.Error() = %q", many)
	}

	// A mixed drift counts the ledger, which has no path, so the count and the
	// list it introduces have to still describe the same set.
	mixed := (&ChangesError{Plan: Plan{LedgerChanged: true, Operations: []Operation{
		{Kind: OperationCreate, Path: "b"},
		{Kind: OperationCreate, Path: "a"},
	}}}).Error()
	if mixed != "realization has 3 unapplied change(s) for a, b and the ownership ledger" {
		t.Fatalf("ChangesError.Error() = %q", mixed)
	}
}

func TestApplyRollsBackEveryFileWhenWriteFails(t *testing.T) {
	root := t.TempDir()
	planner := newPlanner(fakeGitInspector{})
	current := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}
	plan, err := planner.Plan(root, current, []Intent{
		testIntent("generated/a.txt", "a\n", OwnershipGenerated),
		testIntent("generated/b.txt", "b\n", OwnershipGenerated),
	})
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected write failure")
	writes := 0
	setTransactionWriter(t, func(projectRoot *os.Root, operation Operation) (bool, error) {
		writes++
		replaced, err := writeOperation(projectRoot, operation)
		if err != nil {
			return replaced, err
		}
		if writes == 2 {
			return true, injected
		}
		return true, nil
	})
	err = applyJournaledTestPlan(root, plan, func(Ledger) error {
		t.Fatal("finalizer called after write failure")
		return nil
	})
	if !errors.Is(err, injected) || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("applyPlanJournaled() error = %v", err)
	}
	for _, relative := range []string{"generated/a.txt", "generated/b.txt"} {
		if _, statErr := os.Stat(filepath.Join(root, filepath.FromSlash(relative))); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("rollback left %s: %v", relative, statErr)
		}
	}
	if _, statErr := os.Stat(filepath.Join(root, "generated")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("rollback left generated directory: %v", statErr)
	}
}

func TestRollbackPreservesConcurrentChanges(t *testing.T) {
	root := t.TempDir()
	plan, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{
		testIntent("generated/a.txt", "a\n", OwnershipGenerated),
		testIntent("generated/b.txt", "b\n", OwnershipGenerated),
	})
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected write failure")
	writes := 0
	setTransactionWriter(t, func(projectRoot *os.Root, operation Operation) (bool, error) {
		writes++
		replaced, err := writeOperation(projectRoot, operation)
		if err != nil {
			return replaced, err
		}
		if writes == 2 {
			if err := writeFileAtomic(projectRoot, "generated/a.txt", []byte("concurrent\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return true, injected
		}
		return true, nil
	})
	err = applyJournaledTestPlan(root, plan, func(Ledger) error {
		t.Fatal("finalizer called after write failure")
		return nil
	})
	if !errors.Is(err, injected) || !strings.Contains(err.Error(), "automatic rollback was not confirmed") || !strings.Contains(err.Error(), "recovery_conflict") {
		t.Fatalf("applyPlanJournaled() error = %v", err)
	}
	if got := readFile(t, root, "generated/a.txt"); got != "concurrent\n" {
		t.Fatalf("concurrent content = %q, want preserved", got)
	}
	if got := readFile(t, root, "generated/b.txt"); got != "b\n" {
		t.Fatalf("second transaction output = %q, want preserved until conflict is resolved", got)
	}
	if _, statErr := os.Stat(filepath.Join(root, transactionDirectory)); statErr != nil {
		t.Fatalf("recovery conflict did not preserve journal: %v", statErr)
	}
}

func TestRollbackKeepsConcurrentlyCreatedEmptyParent(t *testing.T) {
	root := t.TempDir()
	plan, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{
		testIntent("external/generated.txt", "managed\n", OwnershipGenerated),
	})
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected ledger failure")
	raced := false
	setTransactionParents(t, func(projectRoot *os.Root, filename string, capture bool) ([]rootedDirectory, error) {
		return ensureParentDirectoriesWith(projectRoot, filename, capture, func(directory string, mode os.FileMode) error {
			if !raced {
				raced = true
				if err := projectRoot.Mkdir(directory, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			return projectRoot.Mkdir(directory, mode)
		})
	})
	err = applyJournaledTestPlan(root, plan, func(Ledger) error { return injected })
	if !raced || !errors.Is(err, injected) || !strings.Contains(err.Error(), "the transaction's recorded changes were rolled back") {
		t.Fatalf("applyPlanJournaled() raced = %t, error = %v", raced, err)
	}
	entries, err := os.ReadDir(filepath.Join(root, "external"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("concurrently created directory contains rollback leftovers: %#v", entries)
	}
}

func TestApplyRollsBackWhenLedgerFinalizerFails(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	filename := filepath.Join(root, "managed.txt")
	if err := os.WriteFile(filename, []byte("before\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	currentTarget := testTarget("managed.txt", "before\n", OwnershipGenerated)
	currentTarget.Mode = 0o640
	current := testLedger(currentTarget)
	intent := testIntent("managed.txt", "after\n", OwnershipGenerated)
	plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{intent})
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected ledger failure")
	err = applyJournaledTestPlan(root, plan, func(Ledger) error { return injected })
	if !errors.Is(err, injected) || !strings.Contains(err.Error(), "rolled back") {
		t.Fatalf("applyPlanJournaled() error = %v", err)
	}
	if got := readFile(t, root, "managed.txt"); got != "before\n" {
		t.Fatalf("content after rollback = %q", got)
	}
	info, err := os.Stat(filename)
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("mode after rollback = %v, %v", info.Mode().Perm(), err)
	}
}

func TestApplyCanonicalInstructionTargetIgnoresAliasRetarget(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	outside := t.TempDir()
	writeFile(t, root, "AGENTS.md", "before\n")
	writeFile(t, outside, "outside.md", "outside\n")
	alias := filepath.Join(root, "CLAUDE.md")
	if err := os.Symlink("AGENTS.md", alias); err != nil {
		t.Fatal(err)
	}
	// Adapter tests prove alias planning emits AGENTS.md. The transaction
	// receives only that canonical destination, never the alias.
	current := testLedger(testTarget("AGENTS.md", "before\n", OwnershipGenerated))
	plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{testIntent("AGENTS.md", "after\n", OwnershipGenerated)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(outside, "outside.md")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	if err := applyJournaledTestPlan(root, plan, func(Ledger) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, root, "AGENTS.md"); got != "after\n" {
		t.Fatalf("planned target = %q", got)
	}
	if got := readFile(t, outside, "outside.md"); got != "outside\n" {
		t.Fatalf("alias retarget redirected output: %q", got)
	}
	if got, err := os.Readlink(alias); err != nil || got != target {
		t.Fatalf("alias = %q, %v, want unchanged retarget", got, err)
	}
}

func TestWriteRejectsCanonicalInstructionTargetReplacement(t *testing.T) {
	for _, replacement := range []string{"target", "parent"} {
		t.Run(replacement, func(t *testing.T) {
			root := t.TempDir()
			outside := t.TempDir()
			writeFile(t, root, "docs/guide.md", "before\n")
			writeFile(t, outside, "guide.md", "outside\n")
			alias := filepath.Join(root, "CLAUDE.md")
			if err := os.Symlink("docs/guide.md", alias); err != nil {
				t.Fatal(err)
			}
			current := testLedger(testTarget("docs/guide.md", "before\n", OwnershipGenerated))
			plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{testIntent("docs/guide.md", "after\n", OwnershipGenerated)})
			if err != nil {
				t.Fatal(err)
			}
			called := false
			setTransactionWriter(t, func(projectRoot *os.Root, operation Operation) (bool, error) {
				called = true
				path, target := "docs/guide.md", filepath.Join(outside, "guide.md")
				if replacement == "parent" {
					path, target = "docs", outside
				}
				if err := projectRoot.Rename(path, path+".saved"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, filepath.Join(root, filepath.FromSlash(path))); err != nil {
					t.Fatal(err)
				}
				return writeOperation(projectRoot, operation)
			})
			finalized := false
			err = applyJournaledTestPlan(root, plan, func(Ledger) error {
				finalized = true
				return nil
			})
			if !called || err == nil || !strings.Contains(err.Error(), "symlink") || finalized {
				t.Fatalf("replacement error = %v, writer called = %t, finalized = %t", err, called, finalized)
			}
			if got := readFile(t, outside, "guide.md"); got != "outside\n" {
				t.Fatalf("replacement redirected output: %q", got)
			}
			saved := "docs/guide.md.saved"
			if replacement == "parent" {
				saved = "docs.saved/guide.md"
			}
			if got := readFile(t, root, saved); got != "before\n" {
				t.Fatalf("original target = %q", got)
			}
			if got, err := os.Readlink(alias); err != nil || got != "docs/guide.md" {
				t.Fatalf("alias = %q, %v", got, err)
			}
		})
	}
}

func TestApplyRejectsTargetChangedAfterPlanning(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "managed.txt", "before\n")
	current := testLedger(testTarget("managed.txt", "before\n", OwnershipGenerated))
	plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{testIntent("managed.txt", "after\n", OwnershipGenerated)})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, root, "managed.txt", "concurrent user edit\n")
	finalized := false
	err = applyJournaledTestPlan(root, plan, func(Ledger) error {
		finalized = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "changed after planning") || finalized {
		t.Fatalf("applyPlanJournaled() error = %v, finalized = %t", err, finalized)
	}
	if got := readFile(t, root, "managed.txt"); got != "concurrent user edit\n" {
		t.Fatalf("stale plan overwrote target = %q", got)
	}
}

func TestApplyRejectsModeChangedAfterPlanning(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "managed.txt", "before\n")
	current := testLedger(testTarget("managed.txt", "before\n", OwnershipGenerated))
	plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{testIntent("managed.txt", "after\n", OwnershipGenerated)})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "managed.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	finalized := false
	err = applyJournaledTestPlan(root, plan, func(Ledger) error {
		finalized = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "changed after planning") || finalized {
		t.Fatalf("applyPlanJournaled() error = %v, finalized = %t", err, finalized)
	}
	if got := readFile(t, root, "managed.txt"); got != "before\n" {
		t.Fatalf("mode-only stale plan changed content = %q", got)
	}
	info, err := os.Stat(filepath.Join(root, "managed.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode-only stale plan changed mode = %v", info.Mode().Perm())
	}
}

func TestWriteRejectsModeChangedAfterPreflight(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "managed.txt", "before\n")
	current := testLedger(testTarget("managed.txt", "before\n", OwnershipGenerated))
	plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{testIntent("managed.txt", "after\n", OwnershipGenerated)})
	if err != nil {
		t.Fatal(err)
	}
	finalized := false
	setTransactionWriter(t, func(projectRoot *os.Root, operation Operation) (bool, error) {
		if err := projectRoot.Chmod(operation.Path, 0o600); err != nil {
			t.Fatal(err)
		}
		return writeOperation(projectRoot, operation)
	})
	err = applyJournaledTestPlan(root, plan, func(Ledger) error {
		finalized = true
		return nil
	})
	if err == nil || !strings.Contains(err.Error(), "changed immediately before") || finalized {
		t.Fatalf("applyPlanJournaled() error = %v, finalized = %t", err, finalized)
	}
	if got := readFile(t, root, "managed.txt"); got != "before\n" {
		t.Fatalf("mode race changed content = %q", got)
	}
}

func TestPreserveRejectsModeDrift(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "managed.txt", "managed\n")
	current := testLedger(testTarget("managed.txt", "managed\n", OwnershipGenerated))
	if err := os.Chmod(filepath.Join(root, "managed.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, err := newEngine(newPlanner(fakeGitInspector{})).Run(root, current, []Intent{{
		Action: ActionPreserve,
		Path:   "managed.txt",
	}}, ModeCheck, nil)
	if err == nil || !plan.HasConflicts() {
		t.Fatalf("preserve mode drift = %#v, %v; want conflict", plan, err)
	}
}

func TestGeneratedRemovalDeletesOnlyProvenOwnedFile(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, ".agent/managed.md", "managed\n")
	writeFile(t, root, ".agent/user.md", "user\n")
	current := testLedger(testTarget(".agent/managed.md", "managed\n", OwnershipGenerated))
	engine := newEngine(newPlanner(fakeGitInspector{}))
	var persisted Ledger
	plan, err := engine.Run(root, current, nil, ModeApply, func(ledger Ledger) error {
		persisted = ledger
		return nil
	})
	if err != nil || !hasOperation(plan, OperationRemove, ".agent/managed.md") {
		t.Fatalf("removal plan = %#v, %v", plan, err)
	}
	if len(persisted.Targets) != 0 {
		t.Fatalf("persisted ownership = %#v, want empty", persisted)
	}
	if _, err := os.Stat(filepath.Join(root, ".agent", "managed.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("managed file still exists: %v", err)
	}
	if got := readFile(t, root, ".agent/user.md"); got != "user\n" {
		t.Fatalf("unmanaged sibling changed = %q", got)
	}
}

func TestPlannerProtectsUnmanagedAndModifiedOutput(t *testing.T) {
	t.Parallel()

	t.Run("unmanaged", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "rules.md", "user\n")
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: 1}, []Intent{testIntent("rules.md", "managed\n", OwnershipGenerated)})
		if err != nil {
			t.Fatal(err)
		}
		assertConflict(t, plan, "unmanaged")
		if got := readFile(t, root, "rules.md"); got != "user\n" {
			t.Fatalf("unmanaged content changed = %q", got)
		}
	})

	t.Run("modified generated", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "rules.md", "user changed managed bytes\n")
		current := testLedger(testTarget("rules.md", "managed\n", OwnershipGenerated))
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{testIntent("rules.md", "managed v2\n", OwnershipGenerated)})
		if err != nil {
			t.Fatal(err)
		}
		assertConflict(t, plan, "modified")
	})

	t.Run("modified removal", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "rules.md", "modified\n")
		current := testLedger(testTarget("rules.md", "managed\n", OwnershipGenerated))
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, nil)
		if err != nil {
			t.Fatal(err)
		}
		assertConflict(t, plan, "remove modified")
	})

	t.Run("mode-modified removal", func(t *testing.T) {
		root := t.TempDir()
		writeFile(t, root, "rules.md", "managed\n")
		current := testLedger(testTarget("rules.md", "managed\n", OwnershipGenerated))
		if err := os.Chmod(filepath.Join(root, "rules.md"), 0o600); err != nil {
			t.Fatal(err)
		}
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, nil)
		if err != nil {
			t.Fatal(err)
		}
		assertConflict(t, plan, "changed mode")
	})
}

func TestPlannerPromotesAndKeepsSharedOwnershipSticky(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	currentContent := "managed v1\nuser appendix\n"
	writeFile(t, root, "AGENTS.md", currentContent)
	current := testLedger(testTarget("AGENTS.md", "managed v1\n", OwnershipGenerated))
	intent := testIntent("AGENTS.md", "managed v2\nuser appendix\n", OwnershipShared)
	intent.ObservedHash = contentHash([]byte(currentContent))
	intent.ManagedIntact = true
	intent.PreservedContent = [][]byte{[]byte("user appendix\n")}
	engine := newEngine(newPlanner(fakeGitInspector{}))
	var promoted Ledger
	plan, err := engine.Run(root, current, []Intent{intent}, ModeApply, func(ledger Ledger) error {
		promoted = ledger
		return nil
	})
	if err != nil || len(plan.Operations) != 1 || plan.Operations[0].Kind != OperationPromote {
		t.Fatalf("promotion plan = %#v, %v", plan, err)
	}
	if promoted.Targets[0].Ownership != OwnershipShared || readFile(t, root, "AGENTS.md") != "managed v2\nuser appendix\n" {
		t.Fatalf("promotion result = %#v, %q", promoted, readFile(t, root, "AGENTS.md"))
	}

	demotion := testIntent("AGENTS.md", "managed v3\n", OwnershipGenerated)
	demotion.ObservedHash = promoted.Targets[0].OutputHash
	demotion.ManagedIntact = true
	blocked, err := engine.Run(root, promoted, []Intent{demotion}, ModeDryRun, nil)
	if err == nil {
		t.Fatal("automatic demotion succeeded")
	}
	assertConflict(t, blocked, "sticky")
	demotion.ExplicitDemotion = true
	allowed, err := engine.Run(root, promoted, []Intent{demotion}, ModeDryRun, nil)
	if err != nil || len(allowed.Operations) != 1 || allowed.Operations[0].Kind != OperationDemote {
		t.Fatalf("explicit demotion = %#v, %v", allowed, err)
	}
}

func TestSharedRemovalRequiresRenderedMerge(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	content := "user\nmanaged-a\nmanaged-b\n"
	writeFile(t, root, "config.txt", content)
	target := testTarget("config.txt", content, OwnershipShared)
	target.Entries = []Entry{testEntry("github:owner/a", "a", "managed-a\n"), testEntry("github:owner/b", "b", "managed-b\n")}
	current := testLedger(target)
	planner := newPlanner(fakeGitInspector{})

	blocked, err := planner.Plan(root, current, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertConflict(t, blocked, "shared target removal")

	intent := testIntent("config.txt", "user\nmanaged-b\n", OwnershipShared)
	intent.Entries = []Entry{testEntry("github:owner/b", "b", "managed-b\n")}
	intent.ObservedHash = contentHash([]byte(content))
	intent.ManagedIntact = true
	intent.PreservedContent = [][]byte{[]byte("user\n")}
	plan, err := planner.Plan(root, current, []Intent{intent})
	if err != nil || len(plan.Operations) != 1 || plan.Operations[0].Kind != OperationMerge {
		t.Fatalf("rendered shared removal = %#v, %v", plan, err)
	}
	if len(plan.NextLedger.Targets[0].Entries) != 1 || plan.NextLedger.Targets[0].Entries[0].Source != "github:owner/b" {
		t.Fatalf("next ownership entries = %#v", plan.NextLedger.Targets[0].Entries)
	}

	remove := Intent{
		Action: ActionRemove, Path: "config.txt", Content: []byte("user\n"),
		ObservedHash: contentHash([]byte(content)), ManagedIntact: true,
		PreservedContent: [][]byte{[]byte("user\n")},
	}
	unsafe := remove
	unsafe.ObservedHash = contentHash([]byte("stale\n"))
	blocked, err = planner.Plan(root, current, []Intent{unsafe})
	if err != nil {
		t.Fatal(err)
	}
	assertConflict(t, blocked, "exact observed file")

	fabricated := remove
	fabricated.Content = []byte("fabricated preservation proof\n")
	fabricated.PreservedContent = [][]byte{[]byte("fabricated preservation proof\n")}
	blocked, err = planner.Plan(root, current, []Intent{fabricated})
	if err != nil {
		t.Fatal(err)
	}
	assertConflict(t, blocked, "shared target removal must be bound to the exact observed file")

	engine := newEngine(planner)
	var unmanaged Ledger
	plan, err = engine.Run(root, current, []Intent{remove}, ModeApply, func(ledger Ledger) error {
		unmanaged = ledger
		return nil
	})
	if err != nil || len(plan.Operations) != 1 || plan.Operations[0].Kind != OperationRemove || plan.Operations[0].remove || len(unmanaged.Targets) != 0 {
		t.Fatalf("final shared removal = %#v, ledger = %#v, err = %v", plan, unmanaged, err)
	}
	if got := readFile(t, root, "config.txt"); got != "user\n" {
		t.Fatalf("final shared removal content = %q", got)
	}
	unchanged, err := engine.Run(root, unmanaged, nil, ModeCheck, nil)
	if err != nil || unchanged.HasChanges() {
		t.Fatalf("post-removal plan = %#v, %v; want unmanaged file ignored", unchanged, err)
	}
}

func TestGitExclusionFollowsOwnershipAndTracking(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	initGit(t, root)
	const user = "# user pattern\n*.local"
	writeFile(t, root, gitExcludePath, user)
	engine := NewEngine()
	intent := testIntent(".agent/generated.md", "managed\n", OwnershipGenerated)
	var generated Ledger
	plan, err := engine.Run(root, Ledger{SchemaVersion: 1}, []Intent{intent}, ModeApply, func(ledger Ledger) error {
		generated = ledger
		return nil
	})
	if err != nil || !generated.Targets[0].Excluded || !hasOperation(plan, OperationMerge, gitExcludePath) {
		t.Fatalf("generated exclusion plan = %#v, ledger = %#v, err = %v", plan, generated, err)
	}
	exclude := readFile(t, root, gitExcludePath)
	if !strings.Contains(exclude, "# user pattern\n*.local\n") || !strings.Contains(exclude, "/.agent/generated.md") {
		t.Fatalf("exclude content = %q", exclude)
	}
	unchanged, err := engine.Run(root, generated, []Intent{intent}, ModeCheck, nil)
	if err != nil || unchanged.HasChanges() || len(unchanged.Operations) != 0 {
		t.Fatalf("unchanged excluded target = %#v, %v; want empty plan", unchanged, err)
	}

	currentContent := "managed\nuser\n"
	writeFile(t, root, intent.Path, currentContent)
	promote := testIntent(intent.Path, currentContent, OwnershipShared)
	promote.ObservedHash = contentHash([]byte(currentContent))
	promote.ManagedIntact = true
	promote.PreservedContent = [][]byte{[]byte("user\n")}
	var shared Ledger
	plan, err = engine.Run(root, generated, []Intent{promote}, ModeApply, func(ledger Ledger) error {
		shared = ledger
		return nil
	})
	if err != nil || shared.Targets[0].Excluded || !hasOperation(plan, OperationPromote, intent.Path) || !hasOperation(plan, OperationMerge, gitExcludePath) {
		t.Fatalf("promotion exclusion plan = %#v, ledger = %#v, err = %v", plan, shared, err)
	}
	exclude = readFile(t, root, gitExcludePath)
	if exclude != user {
		t.Fatalf("exclude after promotion = %q", exclude)
	}
	if _, err := os.Lstat(filepath.Join(root, gitExcludeReceiptPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("promotion left the separator receipt: %v", err)
	}
}

func TestNestedGitExclusionAndFileRollbackTogether(t *testing.T) {
	t.Parallel()
	requireGit(t)

	for _, name := range []string{"physical", "symlink"} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			worktree := filepath.Join(directory, "worktree")
			if output, err := exec.Command("git", "init", "-q", worktree).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v: %s", err, output)
			}
			writeFile(t, worktree, gitExcludePath, "user-pattern")
			root := filepath.Join(worktree, "packages", "project")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			if name == "symlink" {
				alias := filepath.Join(directory, "alias")
				if err := os.Symlink(root, alias); err != nil {
					t.Fatal(err)
				}
				root = alias
			}
			plan, err := newPlanner(commandGitInspector{}).Plan(root, Ledger{SchemaVersion: 1}, []Intent{testIntent("generated/rule.md", "managed\n", OwnershipGenerated)})
			if err != nil {
				t.Fatal(err)
			}
			if !hasOperation(plan, OperationMerge, gitExcludePath) {
				t.Fatal("plan must update the enclosing Git exclude file")
			}
			injected := errors.New("state write failed")
			err = applyJournaledTestPlan(root, plan, func(Ledger) error { return injected })
			if !errors.Is(err, injected) || !strings.Contains(err.Error(), "rolled back") {
				t.Fatalf("applyPlanJournaled() error = %v", err)
			}
			if got := readFile(t, worktree, gitExcludePath); got != "user-pattern" {
				t.Fatalf("exclude rollback = %q, want exact original", got)
			}
			if _, err := os.Stat(filepath.Join(root, "generated", "rule.md")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("generated file survived rollback: %v", err)
			}
		})
	}
}

func TestTrackedGeneratedFileIsNotExcluded(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git", "info"), 0o755); err != nil {
		t.Fatal(err)
	}
	git := fakeGitInspector{state: gitContext{enabled: true, tracked: map[string]bool{"tracked.md": true}}}
	plan, err := newPlanner(git).Plan(root, Ledger{SchemaVersion: 1}, []Intent{testIntent("tracked.md", "managed\n", OwnershipGenerated)})
	if err != nil {
		t.Fatal(err)
	}
	if plan.NextLedger.Targets[0].Excluded || hasOperation(plan, OperationMerge, gitExcludePath) {
		t.Fatalf("tracked target exclusion plan = %#v", plan)
	}
}

func TestCommandGitInspectorReadsTrackingWithoutChangingIndex(t *testing.T) {
	t.Parallel()
	requireGit(t)

	root := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	writeFile(t, root, "tracked.md", "tracked\n")
	writeFile(t, root, "untracked.md", "untracked\n")
	if output, err := exec.Command("git", "-C", root, "add", "--", "tracked.md").CombinedOutput(); err != nil {
		t.Fatalf("git add fixture: %v: %s", err, output)
	}
	indexPath := filepath.Join(root, ".git", "index")
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}

	state, err := inspectGitFixture(t, t.Context(), root, []string{"tracked.md", "untracked.md"})
	if err != nil {
		t.Fatal(err)
	}
	if !state.enabled || !state.tracked["tracked.md"] || state.tracked["untracked.md"] {
		t.Fatalf("Inspect() = %#v", state)
	}
	indexAfter, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(indexAfter, indexBefore) {
		t.Fatal("Git tracking inspection modified the index")
	}
}

func TestInspectionGitCommandBoundsBackgroundContext(t *testing.T) {
	t.Parallel()
	requireGit(t)

	root := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	synctest.Test(t, func(t *testing.T) {
		const timeout = 5 * time.Second
		want := time.Now().Add(timeout)
		// Rollback uses a background context for this exclusion lookup.
		command, ctx, cancel := newInspectionGitCommand(context.Background(), root, "rev-parse", "--git-path", "info/exclude")
		defer cancel()
		if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(want) {
			t.Fatalf("Git inspection deadline = %v (set: %t), want %v", deadline, ok, want)
		}

		<-ctx.Done()
		if _, err := command.Output(); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Git exclusion lookup after its deadline: %v, want context deadline exceeded", err)
		}
	})
}

func TestCommandGitInspectorReportsExpiredDeadline(t *testing.T) {
	t.Parallel()
	requireGit(t)

	ctx, cancel := context.WithTimeout(t.Context(), 0)
	defer cancel()
	_, err := inspectGitFixture(t, ctx, t.TempDir(), nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Inspect() error = %v, want context deadline exceeded", err)
	}
	for _, want := range []string{"git rev-parse --show-toplevel", "core.fsmonitor", "retry"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("Inspect() error %q is missing %q", err, want)
		}
	}
}

func TestCommandGitInspectorWithoutGit(t *testing.T) {
	requireGit(t)
	standalone := t.TempDir()
	worktree := t.TempDir()
	if output, err := exec.Command("git", "init", "-q", worktree).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	nested := filepath.Join(worktree, "nested")
	if err := os.Mkdir(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	if state, err := inspectGitFixture(t, t.Context(), standalone, nil); err != nil || state.enabled {
		t.Fatalf("standalone inspection without Git: %#v, %v", state, err)
	}
	if _, err := inspectGitFixture(t, t.Context(), nested, nil); !errors.Is(err, exec.ErrNotFound) || !strings.Contains(err.Error(), "install Git") {
		t.Fatalf("nested inspection without Git: %v, want a Git installation diagnostic", err)
	}
	t.Setenv("GIT_CEILING_DIRECTORIES", worktree)
	if state, err := inspectGitFixture(t, t.Context(), nested, nil); err != nil || state.enabled {
		t.Fatalf("ceiling-hidden repository without Git: %#v, %v", state, err)
	}
	t.Setenv("GIT_DIR", "")
	if _, err := inspectGitFixture(t, t.Context(), standalone, nil); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("explicit Git selection without Git: %v, want a Git installation diagnostic", err)
	}
}

func inspectGitFixture(t *testing.T, ctx context.Context, directory string, targets []string) (gitContext, error) {
	t.Helper()
	root, err := os.OpenRoot(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	return (commandGitInspector{}).Inspect(ctx, root, targets)
}

func TestGitInspectionReportsUnverifiableProjectAccess(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("chmod permission denial requires a nonprivileged process")
	}
	parent := t.TempDir()
	project := filepath.Join(parent, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := os.Chmod(parent, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(parent, 0o700); err != nil {
			t.Error(err)
		}
	})
	_, err = (commandGitInspector{}).Inspect(t.Context(), root, nil)
	if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "could not verify directory access") ||
		!strings.Contains(err.Error(), "permission denied") ||
		strings.Contains(err.Error(), parent) || strings.Contains(err.Error(), "no longer names") {
		t.Fatalf("expected path-free, unverifiable access without claiming a move, got %v", err)
	}
}

func TestGitDiscoveryUsesPrimaryIdentityWithSeparateGitMetadata(t *testing.T) {
	t.Parallel()
	requireGit(t)
	for _, separate := range []bool{false, true} {
		worktree := t.TempDir()
		gitDir := filepath.Join(worktree, ".git")
		subdir := "nested"
		if separate {
			subdir = "agents.yaml" // A Git prefix is not an adapter output path.
			gitDir = filepath.Join(t.TempDir(), "metadata")
			if output, err := exec.Command("git", "init", "-q", "--separate-git-dir", gitDir, worktree).CombinedOutput(); err != nil {
				t.Fatalf("git init --separate-git-dir: %v: %s", err, output)
			}
		} else {
			initGit(t, worktree)
		}
		writeFile(t, worktree, subdir+"/tracked.md", "tracked\n")
		if output, err := exec.Command("git", "-C", worktree, "add", "--", subdir+"/tracked.md").CombinedOutput(); err != nil {
			t.Fatalf("git add fixture: %v: %s", err, output)
		}
		alias := filepath.Join(t.TempDir(), "project-alias")
		if err := os.Symlink(filepath.Join(worktree, subdir), alias); err != nil {
			t.Fatal(err)
		}
		state, err := inspectGitFixture(t, t.Context(), alias, []string{"tracked.md"})
		info, statErr := os.Stat(gitDir)
		if statErr != nil {
			t.Fatal(statErr)
		}
		device, inode, ok := filesystemIdentity(info)
		expected := fmt.Sprintf("primary:%d:%d", device, inode)
		if err != nil || !ok || !state.enabled || state.layout.worktreeID != expected || state.layout.prefix != subdir+"/" || !state.tracked["tracked.md"] {
			t.Fatalf("Inspect(nested project alias, separate Git directory = %v) = %#v, %v, want %s and nested tracked file", separate, state, err, expected)
		}
	}
}

func TestLinkedGitWorktreeUsesResolvedExclusionPath(t *testing.T) {
	t.Parallel()
	requireGit(t)

	runGit := func(args ...string) []byte {
		t.Helper()
		output, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
		return output
	}
	repository := t.TempDir()
	runGit("init", "-q", repository)
	writeFile(t, repository, "seed.md", "seed\n")
	runGit("-C", repository, "add", "--", "seed.md")
	runGit("-C", repository, "-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "seed")

	linked := filepath.Join(t.TempDir(), "linked")
	runGit("-C", repository, "worktree", "add", "-q", "-b", "linked-review", linked)
	metadata, err := os.Lstat(filepath.Join(linked, ".git"))
	if err != nil || !metadata.Mode().IsRegular() {
		t.Fatalf("linked .git metadata = %v, %v; want regular gitfile", metadata, err)
	}

	state, err := inspectGitFixture(t, t.Context(), linked, []string{"seed.md", ".agent/generated.md"})
	if err != nil {
		t.Fatal(err)
	}
	if !state.enabled || !state.tracked["seed.md"] || state.tracked[".agent/generated.md"] || !state.layout.present() {
		t.Fatalf("Inspect(linked worktree) = %#v", state)
	}

	engine := NewEngine()
	var persisted Ledger
	plan, err := engine.Run(linked, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{
		testIntent(".agent/generated.md", "managed\n", OwnershipGenerated),
	}, ModeApply, func(ledger Ledger) error {
		persisted = ledger
		return nil
	})
	if err != nil || len(persisted.Targets) != 1 || !persisted.Targets[0].Excluded || !hasOperation(plan, OperationMerge, gitExcludePath) {
		t.Fatalf("Run(linked worktree) = %#v, ledger = %#v, err = %v", plan, persisted, err)
	}
	exclude, err := os.ReadFile(filepath.Join(state.layout.info.Path, gitExcludeName))
	if err != nil || !strings.Contains(string(exclude), "/.agent/generated.md") {
		t.Fatalf("resolved exclude content = %q, %v", exclude, err)
	}
	runGit("-C", linked, "check-ignore", "-q", "--", ".agent/generated.md")
	sharedExclude := filepath.Join(state.layout.info.Path, gitExcludeName)

	nested := filepath.Join(linked, "consumer")
	writeFile(t, nested, "tracked.md", "nested tracked file\n")
	runGit("-C", linked, "add", "--", "consumer/tracked.md")
	state, err = inspectGitFixture(t, t.Context(), nested, []string{"tracked.md"})
	if err != nil || !state.tracked["tracked.md"] || filepath.Join(state.layout.info.Path, gitExcludeName) != sharedExclude {
		t.Fatalf("Inspect(nested linked worktree) = %#v, %v, want tracked file and exclude %q", state, err, sharedExclude)
	}

	if os.Geteuid() != 0 {
		private := strings.TrimSpace(string(runGit("-C", linked, "rev-parse", "--absolute-git-dir")))
		marker := filepath.Join(private, "commondir")
		if err := os.Chmod(marker, 0); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := os.Chmod(marker, 0o644); err != nil {
				t.Error(err)
			}
		}()
		_, err := inspectGitFixture(t, t.Context(), linked, nil)
		if !errors.Is(err, os.ErrPermission) || !strings.Contains(err.Error(), "permission denied") ||
			!strings.Contains(err.Error(), "restore read and directory search permissions") || strings.Contains(err.Error(), private) {
			t.Fatalf("expected a path-free Git metadata permission failure, got %v", err)
		}
	}
}

func TestLinkedGitExclusionFollowsMoveButNotAdministrativeReuse(t *testing.T) {
	t.Parallel()
	requireGit(t)
	runGit := func(root string, args ...string) string {
		t.Helper()
		args = append([]string{"-C", root, "-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid", "-c", "commit.gpgsign=false"}, args...)
		output, err := exec.Command("git", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
		}
		return string(output)
	}
	repository, fixture := t.TempDir(), t.TempDir()
	runGit(repository, "init", "-q")
	runGit(repository, "commit", "-q", "--allow-empty", "-m", "seed")
	linked := filepath.Join(fixture, "linked")
	runGit(repository, "worktree", "add", "-q", "--detach", linked)
	gitDir := runGit(linked, "rev-parse", "--absolute-git-dir")

	empty := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}
	engine := NewEngine()
	intent := testIntent("generated.md", "managed\n", OwnershipGenerated)
	var applied Ledger
	if _, err := engine.Run(linked, empty, []Intent{intent}, ModeApply, func(next Ledger) error {
		applied = next
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	original := readFile(t, repository, gitExcludePath)
	alias, moved := filepath.Join(fixture, "alias"), filepath.Join(fixture, "moved")
	if err := os.Symlink(linked, alias); err != nil {
		t.Fatal(err)
	}
	if plan, err := engine.Run(alias, applied, []Intent{intent}, ModeCheck, nil); err != nil || plan.HasChanges() {
		t.Fatalf("alias planned an exclusion change: %+v, %v", plan, err)
	}
	runGit(repository, "worktree", "move", linked, moved)
	if plan, err := engine.Run(moved, applied, []Intent{intent}, ModeCheck, nil); err != nil || plan.HasChanges() {
		t.Fatalf("moved worktree planned an exclusion change: %+v, %v", plan, err)
	}
	if err := os.Remove(filepath.Join(moved, intent.Path)); err != nil {
		t.Fatal(err)
	}
	runGit(repository, "worktree", "remove", moved)
	runGit(repository, "worktree", "add", "-q", "--detach", linked)
	if got := runGit(linked, "rev-parse", "--absolute-git-dir"); got != gitDir {
		t.Fatalf("worktree did not reuse the administrative path: %q versus %q", got, gitDir)
	}
	if plan, err := engine.Run(linked, empty, nil, ModeApply, nil); err != nil || plan.HasChanges() {
		t.Fatalf("replacement worktree planned to clean old exclusions: %+v, %v", plan, err)
	}
	if got := readFile(t, repository, gitExcludePath); got != original {
		t.Fatalf("replacement worktree changed old exclusions: %q", got)
	}
}

func TestGitExcludeBlockRoundTripPreservesMissingTrailingNewline(t *testing.T) {
	t.Parallel()

	original := []byte("user-pattern")
	state := gitContext{layout: gitLayout{worktreeID: "worktree"}}
	withBlock, separator, _, err := state.rewriteExclude(original, []string{"generated/rule.md"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	restored, _, _, err := state.rewriteExclude(withBlock, nil, separator)
	if err != nil {
		t.Fatal(err)
	}
	if string(restored) != string(original) {
		t.Fatalf("exclude round trip = %q, want %q", restored, original)
	}
	// User bytes appended later must still start on their own line.
	const suffix = "# added after realization\r\nuser-suffix"
	restored, _, _, err = state.rewriteExclude(append(withBlock, suffix...), nil, 0)
	if want := string(original) + "\n" + suffix; err != nil || string(restored) != want {
		t.Fatalf("exclude with a user suffix = %q, %v, want %q", restored, err, want)
	}
}

func TestGitExcludeNestedScopesPreserveAdjacentBlocks(t *testing.T) {
	t.Parallel()
	original := []byte("user-pattern")
	content := original
	var separator int
	for _, rewrite := range []struct {
		prefix  string
		targets []string
	}{
		{prefix: "consumer/", targets: []string{"rule.md"}},
		{prefix: "consumer/nested/", targets: []string{"rule.md"}},
		{targets: []string{"rule.md"}},
		{prefix: "consumer/"},
		{prefix: "consumer/nested/"},
		{},
	} {
		before := content
		var err error
		state := gitContext{layout: gitLayout{worktreeID: "worktree", prefix: rewrite.prefix}}
		content, separator, _, err = state.rewriteExclude(content, rewrite.targets, separator)
		if err != nil {
			t.Fatalf("rewrite for %q: %v", rewrite.prefix, err)
		}
		if rewrite.prefix == "consumer/" && len(rewrite.targets) == 0 {
			scope := "[" + contentHash([]byte(state.layout.worktreeID+"\x00"+state.layout.prefix)) + "]"
			_, end, err := gitExcludeBlock(before, []byte(worktreeExcludeBegin+scope), []byte(worktreeExcludeEnd+scope))
			if err != nil || end <= 0 || end == len(before) || !bytes.HasSuffix(content, before[end:]) {
				t.Fatalf("removing the first block changed the surviving blocks: %q, %v", content, err)
			}
		}
	}
	if string(content) != string(original) {
		t.Fatalf("exclude round trip = %q, want %q", content, original)
	}
}

func TestGitExcludePreservesUnprovenSeparators(t *testing.T) {
	t.Parallel()
	state := gitContext{layout: gitLayout{worktreeID: "worktree"}}
	original := []byte("user-pattern")
	withBlock, _, _, err := state.rewriteExclude(original, []string{"rule.md"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	prefix, block, found := bytes.Cut(withBlock, []byte(worktreeExcludeBegin))
	if !found {
		t.Fatal("missing managed block")
	}
	const oldMarker = "# ACR WORKTREE OUTPUTS v1 ADDED SEPARATOR\n"
	begin, body, found := bytes.Cut(block, []byte("\n"))
	if !found {
		t.Fatal("missing managed block body")
	}
	for _, tt := range []struct{ name, prefix, block string }{
		{"changed prefix", "new-pattern\r\n" + string(prefix), worktreeExcludeBegin + string(block)},
		{"old joined flag", "user-pattern\n" + oldMarker, worktreeExcludeBegin + string(begin) + "\n" + oldMarker + string(body)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, _, _, err := state.rewriteExclude([]byte(tt.prefix+tt.block), nil, 0)
			if err != nil || string(got) != tt.prefix {
				t.Fatalf("remove block = %q, %v, want %q", got, err, tt.prefix)
			}
		})
	}
}

func TestGitExcludeRejectsAmbiguousMarkerText(t *testing.T) {
	t.Parallel()

	content := []byte("user-# BEGIN ACR GENERATED OUTPUTS\n# END ACR GENERATED OUTPUTS\n")
	if _, _, _, err := (gitContext{}).rewriteExclude(content, []string{"generated/rule.md"}, 0); err == nil || !strings.Contains(err.Error(), "complete lines") {
		t.Fatalf("rewriteExclude() error = %v, want ambiguous-marker rejection", err)
	}
}

func TestGitExcludePreservesOwnerlessLegacyBlocks(t *testing.T) {
	t.Parallel()
	legacy := "# ACR ADDED SEPARATOR\n" +
		"# BEGIN ACR GENERATED OUTPUTS\r\n/root.md\r\n# END ACR GENERATED OUTPUTS\r\n" +
		"# BEGIN ACR PROJECT OUTPUTS [consumer%2F]\n/consumer/rule.md\n# END ACR PROJECT OUTPUTS [consumer%2F]"
	for _, test := range []struct {
		prefix string
		output string
	}{{"", "root.md"}, {"consumer/", "rule.md"}} {
		state := gitContext{layout: gitLayout{worktreeID: "worktree", prefix: test.prefix}}
		original := []byte("user-bytes\n" + legacy)
		withBlock, separator, note, err := state.rewriteExclude(original, []string{test.output}, 0)
		if err != nil || note == nil || note.Code != "ambiguous_legacy_git_exclusion" ||
			!bytes.HasPrefix(withBlock, original) || !bytes.Contains(withBlock[len(original):], []byte("/"+test.prefix+test.output+"\n")) {
			t.Fatalf("new scope %q: %q, %+v, %v", test.prefix, withBlock, note, err)
		}
		unchanged, _, note, err := state.rewriteExclude(withBlock, []string{test.output}, separator)
		if err != nil || note == nil || !bytes.Equal(unchanged, withBlock) {
			t.Fatalf("repeated update for scope %q: %q, %+v, %v", test.prefix, unchanged, note, err)
		}
		restored, _, note, err := state.rewriteExclude(withBlock, nil, separator)
		if err != nil || note == nil || !bytes.Equal(restored, original) {
			t.Fatalf("empty update for scope %q: %q, %+v, %v", test.prefix, restored, note, err)
		}
	}
}

func TestCommittedSharedFileKeepsSharedClassification(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	content := "user\nmanaged\n"
	writeFile(t, root, "AGENTS.md", content)
	target := testTarget("AGENTS.md", content, OwnershipShared)
	current := testLedger(target)
	intent := testIntent("AGENTS.md", content, OwnershipShared)
	intent.ObservedHash = target.OutputHash
	intent.ManagedIntact = true
	intent.PreservedContent = [][]byte{[]byte("user\n")}
	git := fakeGitInspector{state: gitContext{enabled: true, tracked: map[string]bool{"AGENTS.md": true}}}
	plan, err := newPlanner(git).Plan(root, current, []Intent{intent})
	if err != nil || plan.HasChanges() || plan.NextLedger.Targets[0].Ownership != OwnershipShared {
		t.Fatalf("clone shared plan = %#v, %v", plan, err)
	}
}

func TestExplicitPreserveOperation(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeFile(t, root, "kept.txt", "managed\n")
	current := testLedger(testTarget("kept.txt", "managed\n", OwnershipGenerated))
	plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{{Action: ActionPreserve, Path: "kept.txt"}})
	if err != nil || len(plan.Operations) != 1 || plan.Operations[0].Kind != OperationPreserve || plan.HasChanges() {
		t.Fatalf("preserve plan = %#v, %v", plan, err)
	}
}

func TestLedgerEncodingAndValidation(t *testing.T) {
	t.Parallel()

	absent, err := DecodeLedger(nil)
	if err != nil || absent.SchemaVersion != BaselineLedgerSchemaVersion || len(absent.Targets) != 0 {
		t.Fatalf("DecodeLedger(nil) = %#v, %v", absent, err)
	}
	if _, err := DecodeLedger(map[string]any{}); err == nil || !strings.Contains(err.Error(), "schemaVersion") {
		t.Fatalf("DecodeLedger(empty object) error = %v, want required schemaVersion rejection", err)
	}

	ledger := testLedger(testTarget(".agent/rules.md", "managed\n", OwnershipGenerated))
	encoded, err := EncodeLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeLedger(encoded)
	if err != nil || !reflect.DeepEqual(decoded, ledger) {
		t.Fatalf("DecodeLedger() = %#v, %v, want %#v", decoded, err, ledger)
	}
	invalid := ledger
	invalid.Targets = append([]Target(nil), ledger.Targets...)
	invalid.Targets[0].Path = "../outside"
	if err := ValidateLedger(invalid); err == nil || !strings.Contains(err.Error(), "project-relative") {
		t.Fatalf("ValidateLedger() error = %v, want path rejection", err)
	}
}

func TestLedgerAcceptsVendorSource(t *testing.T) {
	t.Parallel()

	ledger := testLedger(testTarget("AGENTS.md", "managed\n", OwnershipShared))
	ledger.Targets[0].Entries[0].Source = "vendor:example/orphan"
	if err := ValidateLedger(ledger); err != nil {
		t.Fatalf("ValidateLedger() rejected vendor source: %v", err)
	}
}

func TestLedgerNPMNameLimit(t *testing.T) {
	t.Parallel()
	ledger := testLedger(testTarget(".codex/skills/demo/SKILL.md", "notes", OwnershipGenerated))
	entry := &ledger.Targets[0].Entries[0]
	ledger.SchemaVersion = NPMLedgerSchemaVersion
	entry.Source = "npm:acme/" + strings.Repeat("a", 208)
	if err := ValidateLedger(ledger); err != nil {
		t.Fatalf("maximum-length npm source: %v", err)
	}
	entry.Source += "a"
	if err := ValidateLedger(ledger); err == nil {
		t.Fatal("ledger accepted a name longer than npm can publish")
	}
}

func TestPlannerRejectsSymlinkedTargetParent(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, ".agent")); err != nil {
		t.Fatalf("create symlink on supported platform: %v", err)
	}
	_, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: 1}, []Intent{testIntent(".agent/rules.md", "managed\n", OwnershipGenerated)})
	if err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("Plan() error = %v, want symlink rejection", err)
	}
}

func TestPlannerRejectsWholeFileSharedReplaceWithEmptyPreservedContent(t *testing.T) {
	t.Parallel()

	t.Run("unowned existing target", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		content := "user\nunmanaged content\n"
		writeFile(t, root, "AGENTS.md", content)
		intent := testIntent("AGENTS.md", "entirely new managed bytes\n", OwnershipShared)
		intent.ObservedHash = contentHash([]byte(content))
		intent.ManagedIntact = true
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent})
		if err != nil {
			t.Fatal(err)
		}
		assertConflict(t, plan, "shared merge")
		if got := readFile(t, root, "AGENTS.md"); got != content {
			t.Fatalf("unmanaged content changed = %q", got)
		}
	})

	t.Run("previously shared target", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		content := "managed v1\nuser appendix\n"
		writeFile(t, root, "AGENTS.md", content)
		current := testLedger(testTarget("AGENTS.md", content, OwnershipShared))
		intent := testIntent("AGENTS.md", "managed v2 entirely replaces the file\n", OwnershipShared)
		intent.ObservedHash = contentHash([]byte(content))
		intent.ManagedIntact = true
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{intent})
		if err != nil {
			t.Fatal(err)
		}
		assertConflict(t, plan, "shared merge")
		if got := readFile(t, root, "AGENTS.md"); got != content {
			t.Fatalf("shared content changed = %q", got)
		}

		// F6 (reviewer): a Plan-only conflict does not by itself prove
		// Engine.Run(ModeApply) refuses the write; exercise apply directly,
		// with the ledger finalizer never called and the tree byte-identical
		// before and after the attempt.
		beforeTree := treeSnapshot(t, root)
		finalized := false
		applyPlan, applyErr := newEngine(newPlanner(fakeGitInspector{})).Run(root, current, []Intent{intent}, ModeApply, func(Ledger) error {
			finalized = true
			return nil
		})
		var conflict *ConflictError
		if !errors.As(applyErr, &conflict) || finalized {
			t.Fatalf("Run(apply) = %#v, %v, finalized = %t; want a ConflictError with the finalizer never called", applyPlan, applyErr, finalized)
		}
		if got := treeSnapshot(t, root); !reflect.DeepEqual(got, beforeTree) {
			t.Fatalf("tree after apply attempt = %#v, want %#v", got, beforeTree)
		}
	})

	t.Run("promotion from generated", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		content := "managed\nuser appendix\n"
		writeFile(t, root, "AGENTS.md", content)
		current := testLedger(testTarget("AGENTS.md", "managed\n", OwnershipGenerated))
		intent := testIntent("AGENTS.md", "an entirely different body\n", OwnershipShared)
		intent.ObservedHash = contentHash([]byte(content))
		intent.ManagedIntact = true
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, current, []Intent{intent})
		if err != nil {
			t.Fatal(err)
		}
		assertConflict(t, plan, "promoted through a hash-bound merge")
		if got := readFile(t, root, "AGENTS.md"); got != content {
			t.Fatalf("promoted content changed = %q", got)
		}
	})

	t.Run("empty fragment does not count as preserved", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		content := "user\nmanaged\n"
		writeFile(t, root, "AGENTS.md", content)
		intent := testIntent("AGENTS.md", "managed only, no user content\n", OwnershipShared)
		intent.ObservedHash = contentHash([]byte(content))
		intent.ManagedIntact = true
		intent.PreservedContent = [][]byte{{}, nil}
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent})
		if err != nil {
			t.Fatal(err)
		}
		assertConflict(t, plan, "shared merge")
	})

	t.Run("genuine merge with a real preserved fragment is accepted", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		content := "user appendix\n"
		writeFile(t, root, "AGENTS.md", content)
		intent := testIntent("AGENTS.md", "managed\nuser appendix\n", OwnershipShared)
		intent.ObservedHash = contentHash([]byte(content))
		intent.ManagedIntact = true
		intent.PreservedContent = [][]byte{[]byte("user appendix\n")}
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent})
		if err != nil || plan.HasConflicts() {
			t.Fatalf("genuine merge plan = %#v, %v, want no conflict", plan, err)
		}
	})
}

func TestPlannerRejectsFabricatedPreservedFragment(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	observed := "user-authored content\n"
	fabricated := []byte("fabricated preservation proof\n")
	writeFile(t, root, "AGENTS.md", observed)
	intent := Intent{
		Action: ActionEnsure, Path: "AGENTS.md",
		Content: []byte("managed replacement\n" + string(fabricated)), Mode: 0o644, Ownership: OwnershipShared,
		Entries:      []Entry{testEntry("github:owner/plugin", "artifact", "managed replacement\n")},
		ObservedHash: contentHash([]byte(observed)), ManagedIntact: true,
		PreservedContent: [][]byte{fabricated},
	}
	finalized := false

	plan, err := newEngine(newPlanner(fakeGitInspector{})).Run(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error {
		finalized = true
		return nil
	})

	var conflict *ConflictError
	if !errors.As(err, &conflict) || finalized {
		t.Fatalf("Run(apply) = %#v, %v, finalized = %t; want a conflict without finalizing", plan, err, finalized)
	}
	assertConflict(t, plan, "existing unmanaged target requires a shared merge bound to its observed hash and preserved unmanaged content")
	if got := readFile(t, root, "AGENTS.md"); got != observed {
		t.Fatalf("fabricated preservation proof replaced observed content with %q", got)
	}
}

func TestPlannerRejectsReservedAdapterTargets(t *testing.T) {
	t.Parallel()

	for _, targetPath := range []string{"agents.yaml", ".agents", ".agents/registry.lock", ".git", ".git/config"} {
		t.Run(targetPath, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			intent := testIntent(targetPath, "generated\n", OwnershipGenerated)
			_, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent})
			if err == nil || !strings.Contains(err.Error(), "reserved project state path") {
				t.Fatalf("Plan() error = %v, want reserved-path rejection", err)
			}
		})
	}
}

// TestAdapterVersionBumpEmitsReviewablePlanWithoutWrites is the tester's
// acceptance test (internal/realize/adapter_boundary_test.go in the
// verification patch), kept verbatim: it is stricter than the developer's
// own TestCoordinatorAdapterVersionBumpProducesReviewablePlanWithoutWrites
// because it also asserts the reviewable plan JSON never leaks the rendered
// file body and that agents.yaml/.agents/registry.lock stay byte-identical
// through dry-run, check, and apply.
func TestAdapterVersionBumpEmitsReviewablePlanWithoutWrites(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	body := "distinctive-managed-body-v1\n"
	path := ".agent/rules.md"
	engine := newEngine(newPlanner(fakeGitInspector{}))
	intent := testIntent(path, body, OwnershipGenerated)
	var current Ledger
	if _, err := engine.Run(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(ledger Ledger) error {
		current = ledger
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if current.Targets[0].Entries[0].AdapterVersion != "1.0.0" {
		t.Fatalf("seed adapterVersion = %q, want 1.0.0", current.Targets[0].Entries[0].AdapterVersion)
	}
	writeFile(t, root, "agents.yaml", "schemaVersion: 1\n")
	writeFile(t, root, ".agents/registry.lock", "schemaVersion: 1\n")
	before := treeSnapshot(t, root)

	bumped := testIntent(path, body, OwnershipGenerated)
	bumped.Entries[0].AdapterVersion = "1.1.0"
	rejectWrites := func(Ledger) error {
		t.Fatal("dry-run or check called the ledger finalizer")
		return nil
	}

	dryPlan, err := engine.Run(root, current, []Intent{bumped}, ModeDryRun, rejectWrites)
	if err != nil || !dryPlan.HasChanges() {
		t.Fatalf("Run(dry-run) = %#v, %v; want non-empty plan", dryPlan, err)
	}
	assertReviewablePlan(t, dryPlan, body)
	if got := treeSnapshot(t, root); !reflect.DeepEqual(got, before) {
		t.Fatalf("dry-run wrote files: got %#v, want %#v", got, before)
	}

	checkPlan, err := engine.Run(root, current, []Intent{bumped}, ModeCheck, rejectWrites)
	var changes *ChangesError
	if !errors.As(err, &changes) || !checkPlan.HasChanges() {
		t.Fatalf("Run(check) = %#v, %v; want ChangesError for unapplied version bump", checkPlan, err)
	}
	assertReviewablePlan(t, checkPlan, body)
	if got := treeSnapshot(t, root); !reflect.DeepEqual(got, before) {
		t.Fatalf("check wrote files: got %#v, want %#v", got, before)
	}

	var applied Ledger
	applyPlan, err := engine.Run(root, current, []Intent{bumped}, ModeApply, func(ledger Ledger) error {
		applied = ledger
		return nil
	})
	if err != nil || !applyPlan.HasChanges() {
		t.Fatalf("Run(apply) = %#v, %v", applyPlan, err)
	}
	if got := readFile(t, root, path); got != body {
		t.Fatalf("apply changed rendered file = %q", got)
	}
	if got := readFile(t, root, "agents.yaml"); got != "schemaVersion: 1\n" {
		t.Fatalf("apply changed agents.yaml = %q", got)
	}
	if got := readFile(t, root, ".agents/registry.lock"); got != "schemaVersion: 1\n" {
		t.Fatalf("apply changed lockfile outside the finalizer = %q", got)
	}
	if len(applied.Targets) != 1 || applied.Targets[0].Entries[0].AdapterVersion != "1.1.0" {
		t.Fatalf("applied ledger = %#v, want adapterVersion 1.1.0", applied)
	}
	if applied.Targets[0].OutputHash != current.Targets[0].OutputHash {
		t.Fatalf("apply changed output hash = %q, want %q", applied.Targets[0].OutputHash, current.Targets[0].OutputHash)
	}
}

func assertReviewablePlan(t *testing.T, plan Plan, body string) {
	t.Helper()
	encoded, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), strings.TrimSuffix(body, "\n")) {
		t.Fatalf("reviewable plan JSON leaked file body: %s", encoded)
	}
	if !strings.Contains(string(encoded), `"path"`) || !strings.Contains(string(encoded), `"kind"`) {
		t.Fatalf("reviewable plan JSON missing path/kind: %s", encoded)
	}
}

func treeSnapshot(t *testing.T, root string) map[string]treeEntry {
	t.Helper()
	return treeSnapshotWithMetadataOnlyFile(t, root, "")
}

func treeSnapshotWithMetadataOnlyFile(t *testing.T, root, metadataOnlyPath string) map[string]treeEntry {
	t.Helper()
	snapshot := map[string]treeEntry{}
	err := filepath.WalkDir(root, func(filename string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		value := treeEntry{mode: info.Mode()}
		switch {
		case entry.Type()&os.ModeSymlink != 0:
			value.content, err = os.Readlink(filename)
		case info.Mode().IsRegular() && relative != metadataOnlyPath:
			var data []byte
			data, err = os.ReadFile(filename)
			value.content = string(data)
		}
		snapshot[relative] = value
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

type treeEntry struct {
	content string
	mode    os.FileMode
}

func testIntent(targetPath, content string, ownership Ownership) Intent {
	return Intent{
		Path: targetPath, Content: []byte(content), Mode: 0o644, Ownership: ownership,
		Entries: []Entry{testEntry("github:owner/plugin", "artifact", content)},
	}
}

func testEntry(source, id, managed string) Entry {
	return Entry{
		Source: source, ArtifactID: id, ArtifactKind: ArtifactFile, SourcePath: "rules/source.md",
		Adapter: "test", AdapterVersion: "1.0.0", ManagedHash: contentHash([]byte(managed)),
	}
}

func testTarget(targetPath, content string, ownership Ownership) Target {
	return Target{
		Path: targetPath, Mode: 0o644, Ownership: ownership, OutputHash: contentHash([]byte(content)),
		Entries: []Entry{testEntry("github:owner/plugin", "artifact", content)},
	}
}

func testLedger(targets ...Target) Ledger {
	return canonicalLedger(Ledger{SchemaVersion: CurrentLedgerSchemaVersion, Targets: targets})
}

func writeFile(t *testing.T, root, relative, content string) {
	t.Helper()
	filename := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, root, relative string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(relative)))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func assertConflict(t *testing.T, plan Plan, want string) {
	t.Helper()
	if !plan.HasConflicts() {
		t.Fatalf("plan has no conflict: %#v", plan)
	}
	for _, operation := range plan.Operations {
		if operation.Kind == OperationConflict && strings.Contains(operation.Reason, want) {
			return
		}
	}
	t.Fatalf("conflicts = %#v, want reason containing %q", plan.Operations, want)
}

func hasOperation(plan Plan, kind OperationKind, targetPath string) bool {
	for _, operation := range plan.Operations {
		if operation.Kind == kind && operation.Path == targetPath {
			return true
		}
	}
	return false
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("Git is required for realization integration tests; install Git and ensure it is on PATH: %v", err)
	}
}

func TestWholeFileRemovalRequiresConsistentManagedHash(t *testing.T) {
	for _, scenario := range []struct {
		name                    string
		tracked, matchesManaged bool
	}{
		{name: "untracked output matches"},
		{name: "tracked output matches", tracked: true},
		{name: "untracked managed matches", matchesManaged: true},
		{name: "tracked managed matches", tracked: true, matchesManaged: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			root := t.TempDir()
			writeFile(t, root, ".agent/managed.md", "managed\n")
			target := testTarget(".agent/managed.md", "managed\n", OwnershipGenerated)
			otherHash := contentHash([]byte("different recorded content\n"))
			if scenario.matchesManaged {
				target.OutputHash = otherHash
			} else {
				target.Entries[0].ManagedHash = otherHash
			}
			current := testLedger(target)
			engine := newEngine(newPlanner(fakeGitInspector{state: gitContext{tracked: map[string]bool{target.Path: scenario.tracked}}}))
			finalized := false
			plan, err := engine.Run(root, current, nil, ModeApply, func(Ledger) error { finalized = true; return nil })
			var conflict *ConflictError
			if !errors.As(err, &conflict) || finalized || !reflect.DeepEqual(plan.NextLedger, current) {
				t.Fatalf("inconsistent ownership removal = %#v, %v, finalized=%t", plan, err, finalized)
			}
			for _, want := range []string{target.Path, target.Entries[0].ManagedHash, target.OutputHash, "review the file"} {
				if !strings.Contains(err.Error(), want) {
					t.Fatalf("refusal %v lacks %q", err, want)
				}
			}
			if got := readFile(t, root, target.Path); got != "managed\n" {
				t.Fatalf("retained bytes = %q", got)
			}
		})
	}
}

func TestRemovalDiagnosticNamesComparedHash(t *testing.T) {
	for _, scenario := range []struct {
		name, label string
		kind        ArtifactKind
		entries     int
	}{
		{name: "whole file", label: "managedHash", kind: ArtifactFile, entries: 1},
		{name: "managed block", label: "outputHash", kind: ArtifactManagedBlock, entries: 1},
		{name: "multiple blocks", label: "outputHash", kind: ArtifactManagedBlock, entries: 2},
	} {
		for _, change := range []string{"mode", "content"} {
			t.Run(scenario.name+"/"+change, func(t *testing.T) {
				root := t.TempDir()
				const content = "<!-- managed block -->\nmanaged\n<!-- end -->\n"
				target := testTarget(".agent/$(id) managed.md", content, OwnershipGenerated)
				target.Entries[0].ArtifactKind = scenario.kind
				if scenario.kind != ArtifactFile {
					target.Entries[0].ManagedHash = contentHash([]byte("managed\n"))
				}
				if scenario.entries == 2 {
					entry := testEntry("github:owner/second", "other", "other\n")
					entry.ArtifactKind = scenario.kind
					target.Entries = append(target.Entries, entry)
				}
				observed := content
				if change == "content" {
					observed = "edited\n"
				}
				writeFile(t, root, target.Path, observed)
				if change == "mode" {
					if err := os.Chmod(filepath.Join(root, target.Path), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				current := testLedger(target)
				plan, err := newEngine(newPlanner(fakeGitInspector{})).Run(root, current, nil, ModeApply, nil)
				var conflict *ConflictError
				if !errors.As(err, &conflict) || !reflect.DeepEqual(plan.NextLedger, current) {
					t.Fatalf("modified removal = %#v, %v", plan, err)
				}
				for _, want := range []string{target.Path, "recorded " + scenario.label + " " + target.OutputHash, "delete the file yourself", "retry"} {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("refusal %v lacks %q", err, want)
					}
				}
				if scenario.label == "outputHash" && strings.Contains(err.Error(), "managedHash") {
					t.Fatalf("whole-target comparison names managedHash: %v", err)
				}
				if change == "mode" {
					if !strings.Contains(err.Error(), "mode changed from 0644 to 0600") ||
						!strings.Contains(err.Error(), "restore the recorded mode") || strings.Contains(err.Error(), "no longer matches") {
						t.Fatalf("mode-only guidance = %v", err)
					}
				} else if !strings.Contains(err.Error(), "no longer matches") || !strings.Contains(err.Error(), "restore the recorded content") {
					t.Fatalf("modified-content guidance = %v", err)
				}
				if strings.Contains(err.Error(), "chmod") {
					t.Fatalf("refusal contains a shell command: %v", err)
				}
				encoded, marshalErr := json.Marshal(plan)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				var decoded Plan
				if err := json.Unmarshal(encoded, &decoded); err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(decoded.Operations, plan.Operations) {
					t.Fatalf("JSON changed conflict diagnostics: %s", encoded)
				}
				if got := readFile(t, root, target.Path); got != observed {
					t.Fatalf("refusal changed bytes: %q", got)
				}
			})
		}
	}
}

func TestSkillRemovalPreservesBytecodeAcrossRollback(t *testing.T) {
	for _, prefix := range []string{".claude/skills", ".codex/skills", ".cursor/skills", ".agents/skills"} {
		t.Run(prefix, func(t *testing.T) {
			project := t.TempDir()
			skill := prefix + "/acr__example__policy__release"
			intents := []Intent{
				testIntent(skill+"/SKILL.md", "# Skill\n", OwnershipGenerated),
				testIntent(skill+"/lib/helper.py", "value = 1\n", OwnershipGenerated),
			}
			intents[1].Mode = 0o755
			if prefix == SharedSurfaceRoot {
				for index := range intents {
					intents[index].Owner = OwnerCoordinator
				}
			}
			engine := newEngine(newPlanner(fakeGitInspector{}))
			persist := func(Ledger) error { return nil }
			initial, err := engine.Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, intents, ModeApply, persist)
			if err != nil {
				t.Fatal(err)
			}
			caches := []string{skill + "/lib/__pycache__/helper.pyc", skill + "/__pycache__/skill.pyc"}
			for _, cache := range caches {
				writeFile(t, project, cache, "runtime bytecode\n")
				if err := os.Chmod(filepath.Join(project, filepath.FromSlash(cache)), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			assertCaches := func() {
				t.Helper()
				for _, cache := range caches {
					if got := readFile(t, project, cache); got != "runtime bytecode\n" {
						t.Fatalf("cache %s = %q", cache, got)
					}
					info, err := os.Stat(filepath.Join(project, filepath.FromSlash(cache)))
					if err != nil || info.Mode().Perm() != 0o600 {
						t.Fatalf("cache %s mode: info = %v, err = %v", cache, info, err)
					}
				}
			}
			failedFinalize := errors.New("injected ledger failure")
			finalized := false
			_, err = engine.Run(project, initial.NextLedger, nil, ModeApply, func(Ledger) error {
				finalized = true
				for _, intent := range intents {
					if _, err := os.Lstat(filepath.Join(project, filepath.FromSlash(intent.Path))); !os.IsNotExist(err) {
						t.Fatalf("managed file %s before finalization = %v, want absent", intent.Path, err)
					}
				}
				assertCaches()
				return failedFinalize
			})
			if !finalized || !errors.Is(err, failedFinalize) || !strings.Contains(err.Error(), "the transaction's recorded changes were rolled back") {
				t.Fatalf("removal rollback = %v, finalized = %t", err, finalized)
			}
			for _, intent := range intents {
				if got := readFile(t, project, intent.Path); got != string(intent.Content) {
					t.Fatalf("restored %s = %q, want %q", intent.Path, got, intent.Content)
				}
				info, err := os.Stat(filepath.Join(project, filepath.FromSlash(intent.Path)))
				if err != nil || info.Mode().Perm() != os.FileMode(intent.Mode).Perm() {
					t.Fatalf("restored mode %s: info = %v, err = %v", intent.Path, info, err)
				}
			}
			assertCaches()
			if _, err := engine.Run(project, initial.NextLedger, intents, ModeCheck, nil); err != nil {
				t.Fatalf("check after rollback: %v", err)
			}
			removed, err := engine.Run(project, initial.NextLedger, nil, ModeApply, persist)
			if err != nil {
				t.Fatalf("retry removal: %v", err)
			}
			if len(removed.NextLedger.Targets) != 0 {
				t.Fatalf("retry retained ownership: %#v", removed.NextLedger.Targets)
			}
			for _, intent := range intents {
				if _, err := os.Lstat(filepath.Join(project, filepath.FromSlash(intent.Path))); !os.IsNotExist(err) {
					t.Fatalf("managed file %s after retry = %v, want absent", intent.Path, err)
				}
			}
			assertCaches()
			if _, err := engine.Run(project, removed.NextLedger, nil, ModeCheck, nil); err != nil {
				t.Fatalf("check after removal: %v", err)
			}
		})
	}
}

func TestSkillRemovalUsesPlannedGitState(t *testing.T) {
	project := t.TempDir()
	skill := ".claude/skills/acr__example__policy__release"
	intent := testIntent(skill+"/SKILL.md", "# Skill\n", OwnershipGenerated)
	engine := newEngine(newPlanner(fakeGitInspector{}))
	initial, err := engine.Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	cache := skill + "/__pycache__/runtime.pyc"
	writeFile(t, project, cache, "untracked bytecode\n")
	writeFile(t, project, ".git", "not a valid gitfile\n")
	bin := t.TempDir()
	writeFile(t, bin, "git", "#!/bin/sh\nprintf 'unexpected git invocation\\n' > \"$ACR_GIT_INVOCATION\"\nexit 73\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	invocation := filepath.Join(t.TempDir(), "git-invoked")
	t.Setenv("ACR_GIT_INVOCATION", invocation)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	finalized := false
	removed, err := engine.Run(project, initial.NextLedger, nil, ModeApply, func(Ledger) error {
		finalized = true
		if _, err := os.Lstat(filepath.Join(project, filepath.FromSlash(intent.Path))); !os.IsNotExist(err) {
			t.Fatalf("managed file before finalization = %v, want absent", err)
		}
		if got := readFile(t, project, cache); got != "untracked bytecode\n" {
			t.Fatalf("cache at finalization = %q", got)
		}
		return nil
	})
	if err != nil || !finalized {
		t.Fatalf("removal = %v, finalized = %t", err, finalized)
	}
	if _, err := os.Lstat(invocation); !os.IsNotExist(err) {
		t.Fatalf("apply-time Git invocation = %v, want absent", err)
	}
	if len(removed.NextLedger.Targets) != 0 {
		t.Fatalf("retained ownership: %#v", removed.NextLedger.Targets)
	}
	if got := readFile(t, project, cache); got != "untracked bytecode\n" {
		t.Fatalf("cache after removal = %q", got)
	}
}

// A checkout that lost its ledger still has the generated files ACR wrote. A
// file already holding the rendered bytes is owned again without a write.
func TestPlannerAdoptsUnownedOutputAlreadyHoldingRenderedBytes(t *testing.T) {
	t.Parallel()
	adopt := func(t *testing.T, mode os.FileMode, intent Intent) Plan {
		t.Helper()
		root := t.TempDir()
		writeFile(t, root, "rules.md", "managed\n")
		if err := os.Chmod(filepath.Join(root, "rules.md"), mode); err != nil {
			t.Fatal(err)
		}
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: 1}, []Intent{intent})
		if err != nil {
			t.Fatal(err)
		}
		if plan.HasConflicts() || !plan.LedgerChanged || len(plan.NextLedger.Targets) != 1 ||
			plan.NextLedger.Targets[0].Path != "rules.md" || plan.NextLedger.Targets[0].Ownership != OwnershipGenerated {
			t.Fatalf("plan = %#v, want rules.md adopted as generated-only", plan)
		}
		return plan
	}

	t.Run("whole file", func(t *testing.T) {
		t.Parallel()
		if plan := adopt(t, 0o644, testIntent("rules.md", "managed\n", OwnershipGenerated)); len(plan.Operations) != 0 {
			t.Fatalf("operations = %#v, want none", plan.Operations)
		}
	})

	t.Run("shared intent without preserved content still conflicts", func(t *testing.T) {
		t.Parallel()
		root := t.TempDir()
		writeFile(t, root, "rules.md", "managed\n")
		intent := testIntent("rules.md", "managed\n", OwnershipShared)
		intent.ManagedIntact, intent.ObservedHash = true, contentHash([]byte("managed\n"))
		plan, err := newPlanner(fakeGitInspector{}).Plan(root, Ledger{SchemaVersion: 1}, []Intent{intent})
		if err != nil {
			t.Fatal(err)
		}
		assertConflict(t, plan, "existing unmanaged target requires a shared merge")
	})

	t.Run("mode is restored", func(t *testing.T) {
		t.Parallel()
		plan := adopt(t, 0o600, testIntent("rules.md", "managed\n", OwnershipGenerated))
		if len(plan.Operations) != 1 || plan.Operations[0].Kind != OperationUpdate || plan.Operations[0].Mode != 0o644 {
			t.Fatalf("operations = %#v, want one mode update", plan.Operations)
		}
	})
}
