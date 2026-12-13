package realize

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestRemoveChangedGeneratedTargetRetainsUnmanagedContent(t *testing.T) {
	t.Parallel()

	for _, fixture := range []struct {
		name   string
		proven bool
	}{
		{"preserved fragment", true},
		{"missing proof", false},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			root := t.TempDir()
			initGit(t, root)
			writeFile(t, root, gitExcludePath, "# user pattern\n*.local\n")
			engine := NewEngine()
			create := testIntent(".agent/generated.md", "managed\n", OwnershipGenerated)
			var generated Ledger
			if _, err := engine.Run(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{create}, ModeApply, func(ledger Ledger) error {
				generated = ledger
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			currentContent := "managed\nuser notes\n"
			unmanaged := "user notes\n"
			writeFile(t, root, create.Path, currentContent)
			remove := Intent{
				Action:           ActionRemove,
				Path:             create.Path,
				Content:          []byte(unmanaged),
				Ownership:        OwnershipShared,
				ObservedHash:     contentHash([]byte(currentContent)),
				ManagedIntact:    true,
				PreservedContent: [][]byte{[]byte(unmanaged)},
			}

			if !fixture.proven {
				remove.PreservedContent = nil
			}
			var persisted *Ledger
			plan, err := engine.Run(root, generated, []Intent{remove}, ModeApply, func(ledger Ledger) error {
				persisted = &ledger
				return nil
			})
			if !fixture.proven {
				var conflict *ConflictError
				if !errors.As(err, &conflict) || !plan.HasConflicts() || persisted != nil {
					t.Fatalf("unproven removal = %#v, ledger = %#v, err = %v; want conflict", plan, persisted, err)
				}
				if got := readFile(t, root, create.Path); got != currentContent {
					t.Fatalf("unproven removal changed content to %q", got)
				}
				return
			}
			var removal Operation
			for _, operation := range plan.Operations {
				if operation.Kind == OperationRemove && operation.Path == create.Path {
					removal = operation
				}
			}
			if err != nil || removal.Kind != OperationRemove || removal.remove || removal.AfterHash != contentHash([]byte(unmanaged)) || !hasOperation(plan, OperationMerge, gitExcludePath) || persisted == nil || len(persisted.Targets) != 0 {
				t.Fatalf("apply changed generated-only removal = %#v, ledger = %#v, err = %v", plan, persisted, err)
			}
			if got := readFile(t, root, create.Path); got != unmanaged {
				t.Fatalf("retained content = %q, want unmanaged bytes only", got)
			}
			exclude := readFile(t, root, gitExcludePath)
			if strings.Contains(exclude, "/.agent/generated.md") || !strings.Contains(exclude, "*.local") {
				t.Fatalf("exclude after generated-only removal = %q", exclude)
			}
		})
	}
}

func TestTrackedGeneratedTargetIsNeverDeletedByRemoval(t *testing.T) {
	t.Parallel()
	for _, fixture := range []struct {
		name     string
		rendered bool
	}{
		{"omitted target releases ownership", false},
		{"rendered removal requires proof", true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			root := t.TempDir()
			const path, content = "tracked.md", "generated\n"
			writeFile(t, root, path, content)
			current := testLedger(testTarget(path, content, OwnershipGenerated))
			git := fakeGitInspector{state: gitContext{enabled: true, tracked: map[string]bool{path: true}}}
			var intents []Intent
			if fixture.rendered {
				intents = []Intent{{
					Action: ActionRemove, Path: path, Content: []byte("fabricated\n"), Ownership: OwnershipUnmanaged,
					ObservedHash: contentHash([]byte(content)), ManagedIntact: true,
				}}
			}
			var persisted *Ledger
			plan, err := newEngine(newPlanner(git)).Run(root, current, intents, ModeApply, func(ledger Ledger) error {
				persisted = &ledger
				return nil
			})
			if fixture.rendered {
				var conflict *ConflictError
				if !errors.As(err, &conflict) || !plan.HasConflicts() || persisted != nil {
					t.Fatalf("unproven removal = %#v, ledger = %#v, err = %v; want conflict", plan, persisted, err)
				}
			} else if err != nil || persisted == nil || len(persisted.Targets) != 0 ||
				!hasOperation(plan, OperationRemove, path) || plan.Operations[0].remove {
				t.Fatalf("omitted target removal = %#v, ledger = %#v, err = %v", plan, persisted, err)
			}
			if got := readFile(t, root, path); got != content {
				t.Fatalf("tracked file content = %q, want %q", got, content)
			}
		})
	}
}

func TestPromotionRemovesExclusionInSameTransaction(t *testing.T) {
	t.Parallel()
	requireGit(t)

	for _, name := range []string{"promotion and rollback", "nested alias rollback"} {
		t.Run(name, func(t *testing.T) {
			if name == "nested alias rollback" {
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
				{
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
				return
			}
			root := t.TempDir()
			if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v: %s", err, output)
			}
			writeFile(t, root, gitExcludePath, "# user pattern\n*.local\n")
			git := commandGitInspector{}
			engine := newEngine(newPlanner(git))
			create := testIntent(".agent/generated.md", "managed v1\n", OwnershipGenerated)
			var generated Ledger
			if _, err := engine.Run(root, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{create}, ModeApply, func(ledger Ledger) error {
				generated = ledger
				return nil
			}); err != nil {
				t.Fatal(err)
			}

			currentContent := "managed v1\nuser appendix\n"
			writeFile(t, root, create.Path, currentContent)
			promote := testIntent(create.Path, "managed v2\nuser appendix\n", OwnershipShared)
			promote.ObservedHash = contentHash([]byte(currentContent))
			promote.ManagedIntact = true
			promote.PreservedContent = [][]byte{[]byte("user appendix\n")}

			plan, err := newPlanner(git).Plan(root, generated, []Intent{promote})
			if err != nil {
				t.Fatal(err)
			}
			injected := errors.New("injected ledger failure")
			err = applyJournaledTestPlan(root, plan, func(Ledger) error { return injected })
			if !errors.Is(err, injected) || !strings.Contains(err.Error(), "rolled back") {
				t.Fatalf("promote rollback error = %v", err)
			}
			if got := readFile(t, root, create.Path); got != currentContent {
				t.Fatalf("file after failed finalizer = %q, want rolled back", got)
			}
			exclude := readFile(t, root, gitExcludePath)
			if !strings.Contains(exclude, "/.agent/generated.md") || !strings.Contains(exclude, "*.local") {
				t.Fatalf("exclude after failed finalizer = %q, want generated exclusion restored", exclude)
			}

			var shared Ledger
			plan, err = engine.Run(root, generated, []Intent{promote}, ModeApply, func(ledger Ledger) error {
				shared = ledger
				return nil
			})
			if err != nil || len(shared.Targets) != 1 || shared.Targets[0].Ownership != OwnershipShared || shared.Targets[0].Excluded || !hasOperation(plan, OperationPromote, create.Path) || !hasOperation(plan, OperationMerge, gitExcludePath) {
				t.Fatalf("promotion plan = %#v, ledger = %#v, err = %v", plan, shared, err)
			}
			if got := readFile(t, root, create.Path); got != "managed v2\nuser appendix\n" {
				t.Fatalf("promoted content = %q", got)
			}
			exclude = readFile(t, root, gitExcludePath)
			if strings.Contains(exclude, "/.agent/generated.md") || !strings.Contains(exclude, "*.local") {
				t.Fatalf("exclude after promotion = %q", exclude)
			}
		})
	}
}
