package realize

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func initGit(t *testing.T, root string) {
	t.Helper()
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
}

func TestGitExclusionFencePublicationVersions(t *testing.T) {
	for _, test := range []struct {
		name       string
		journal    int
		fence      int
		cleanup    bool
		sharedEdit bool
	}{
		{name: "ordinary exclusion", journal: exclusionJournalSchemaVersion, fence: 2, sharedEdit: true},
		{name: "exclusion with vendor cleanup", journal: vendorCleanupJournalSchemaVersion, fence: 3, cleanup: true, sharedEdit: true},
		{name: "vendor cleanup without shared edit", journal: vendorCleanupJournalSchemaVersion, cleanup: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			initGit(t, directory)
			project, err := os.OpenRoot(directory)
			if err != nil {
				t.Fatal(err)
			}
			defer project.Close()
			layout, err := discoverGitLayout(t.Context(), project)
			if err != nil {
				t.Fatal(err)
			}
			var claim gitExclusionClaim
			if err := claim.lock(t.Context(), project, layout); err != nil {
				t.Fatal(err)
			}
			defer claim.close()
			before, err := snapshotFile(claim.root, gitExcludeName)
			if err != nil {
				t.Fatal(err)
			}
			manifest := journalManifest{SchemaVersion: test.journal, ID: "journal"}
			if test.sharedEdit {
				manifest.Entries = append(manifest.Entries, journalEntry{
					GitExclusion: true, PhysicalRoot: claim.root.Name(), PhysicalPath: gitExcludeName,
					BeforeExists: before.exists, BeforeHash: before.hash, BeforeSize: int64(len(before.content)), BeforeMode: uint32(before.mode),
					ExclusionEdit: &gitExclusionJournalEdit{BeforeGeneration: before.generation},
				})
			}
			if test.cleanup {
				manifest.Entries = append(manifest.Entries, journalEntry{Operation: vendorCleanup})
			}
			if err := claim.publishJournal(t.Context(), manifest, project); err != nil {
				t.Fatal(err)
			}
			fence, snapshot, err := readGitExclusionFence(claim.root)
			if err != nil || snapshot.exists != test.sharedEdit || fence.SchemaVersion != test.fence {
				t.Fatalf("read fence: version %d, exists %t, error %v; want version %d, exists %t", fence.SchemaVersion, snapshot.exists, err, test.fence, test.sharedEdit)
			}
			if snapshot.exists && (fence.Journal != manifest.ID || !reflect.DeepEqual(fence.Exclude, fenceImage(before))) {
				t.Fatal("fence lost the journal ID or the shared before-image")
			}
		})
	}
}

func TestGitExclusionFenceUnknownVersionRemainsIntact(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	record := []byte(`{"schema_version":99}`)
	if err := root.WriteFile(gitExclusionJournal, record, 0o600); err != nil {
		t.Fatal(err)
	}
	_, snapshot, err := readGitExclusionFence(root)
	if err == nil || !strings.Contains(err.Error(), "unsupported Git recovery record schema_version 99") || !snapshot.exists {
		t.Fatalf("read unknown fence: exists %t, error %v", snapshot.exists, err)
	}
	if got, err := root.ReadFile(gitExclusionJournal); err != nil || !bytes.Equal(got, record) {
		t.Fatalf("unknown fence changed: %q, %v", got, err)
	}
}

func TestPendingFenceJournalClassifiesLiveNames(t *testing.T) {
	const id = "journal"
	for _, test := range []struct {
		name    string
		names   []string
		want    string
		invalid bool
	}{
		{name: "absent"},
		{name: "rollback", names: []string{id}, want: id},
		{name: "committed cleanup", names: []string{committedVendorPrefix + id}, want: committedVendorPrefix + id},
		{name: "retired", names: []string{".staging-complete-" + id, exclusionRetirementPrefix + id}},
		{name: "conflicting phases", names: []string{id, committedVendorPrefix + id}, invalid: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			for _, name := range test.names {
				if err := root.MkdirAll(filepath.Join(transactionDirectory, name), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			got, err := pendingFenceJournal(root, id)
			if got != test.want || (err != nil) != test.invalid {
				t.Fatalf("pending fence journal = %q, %v; want %q (invalid: %t)", got, err, test.want, test.invalid)
			}
		})
	}
}

const beforeExclusionGeneration = "before-generation-is-journaled"

func exitAtExclusionBoundary(boundary string) {
	if boundary == beforeExclusionGeneration {
		write := rootedJournalFileWriter
		rootedJournalFileWriter = func(root *os.Root, filename string, content []byte, mode os.FileMode) error {
			if filepath.Base(filename) == journalManifestFilename && bytes.Contains(content, []byte(`"afterGeneration"`)) {
				os.Exit(85)
			}
			return write(root, filename, content, mode)
		}
	}
	transactionRenameHook = func(path string) {
		if path == boundary {
			os.Exit(85)
		}
	}
}

func requireExclusionCrash(t *testing.T, env, project string) {
	t.Helper()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command := exec.CommandContext(t.Context(), binary, "-test.run=^"+strings.ReplaceAll(t.Name(), "/", "$/^")+"$")
	command.Env = append(command.Environ(), env+"="+project)
	output, err := command.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 85 {
		t.Fatalf("interrupted realize = %v: %s", err, output)
	}
}

func TestGitExclusionCrashBlocksSiblingUntilRecovery(t *testing.T) {
	for _, boundary := range []string{beforeExclusionGeneration, gitExcludePath, gitExcludeReceiptPath} {
		t.Run(filepath.Base(boundary), func(t *testing.T) {
			t.Run("same worktree", func(t *testing.T) { testGitExclusionCrashRecovery(t, "", boundary) })
			t.Run("Git moved linked worktree", func(t *testing.T) { testGitExclusionCrashRecovery(t, "git", boundary) })
			if boundary == gitExcludePath {
				t.Run("renamed linked checkout", func(t *testing.T) { testGitExclusionCrashRecovery(t, "filesystem", boundary) })
			}
		})
	}
}

func TestPrimaryGitExclusionRecoveryRequiresOriginalLocation(t *testing.T) {
	for _, boundary := range []string{"receipt capture", "journal retirement"} {
		t.Run(boundary, func(t *testing.T) {
			const target = "generated.md"
			const applied = ".agents/.acr-applied.json"
			const fence = ".git/info/" + gitExclusionJournal
			parent := t.TempDir()
			project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
			initGit(t, project)
			writeFile(t, project, gitExcludePath, "keep-*.local") // No final newline, so apply creates a separator receipt.
			if err := os.Chmod(filepath.Join(project, gitExcludePath), 0o640); err != nil {
				t.Fatal(err)
			}
			writeFile(t, project, applied, "prior applied evidence\n")
			beforeExclude := exclusionRecoveryState(t, filepath.Join(project, gitExcludePath))
			beforeApplied := exclusionRecoveryState(t, filepath.Join(project, applied))
			intent := testIntent(target, "generated rule\n", OwnershipGenerated)
			empty := testLedger()
			intents := []Intent{intent}

			moveOwner := func() {
				if err := os.Rename(project, moved); err != nil {
					t.Fatal(err)
				}
				writeFile(t, project, "unrelated.md", "keep this replacement\n")
			}
			originalHook := transactionRenameHook
			t.Cleanup(func() { transactionRenameHook = originalHook })
			if boundary == "journal retirement" {
				transactionRenameHook = func(name string) {
					if name == applied {
						moveOwner()
					}
				}
			}
			finalize := func(capture func()) StateFinalizer {
				return func(Ledger) ([]StateFile, error) {
					return []StateFile{{
						Path: applied, Mode: uint32(beforeApplied.mode.Perm()), BeforeExists: true,
						BeforeMode: uint32(beforeApplied.mode.Perm()), BeforeContent: []byte(beforeApplied.content),
						AfterApply: func(*os.Root) ([]byte, error) {
							if capture != nil {
								capture()
							}
							return []byte("new applied evidence\n"), nil
						},
					}}, nil
				}
			}
			var capture func()
			if boundary == "receipt capture" {
				capture = moveOwner
			}
			_, err := NewEngine().RunStateFiles(t.Context(), project, empty, Ledger{}, intents, ModeApply, finalize(capture))
			assertGuidance := func(err error) {
				t.Helper()
				for _, want := range []string{
					"acr check --project PATH", "only to diagnose", "Preserve any journal and recovery record",
					"Return the same checkout and its Git metadata to the original location without overwriting a replacement",
					"retry the interrupted mutating command there", "run 'acr check' afterward",
					"preserve both trees and the records",
				} {
					if err == nil || !strings.Contains(err.Error(), want) {
						t.Fatalf("diagnostic %v lacks %q", err, want)
					}
				}
				physicalParent, statErr := filepath.EvalSymlinks(parent)
				if statErr != nil {
					t.Fatal(statErr)
				}
				if strings.Contains(err.Error(), parent) || strings.Contains(err.Error(), physicalParent) {
					t.Fatalf("diagnostic exposed host path: %v", err)
				}
			}
			assertGuidance(err)
			if !errors.Is(err, errTransactionClaimChanged) || !strings.Contains(err.Error(), "was not confirmed") || strings.Contains(err.Error(), "were rolled back") {
				t.Fatalf("expected an interrupted transaction without confirmed rollback or completion, got %v", err)
			}
			transactionRenameHook = originalHook

			movedBefore, replacementBefore := treeSnapshot(t, moved), treeSnapshot(t, project)
			_, err = NewEngine().Run(moved, empty, intents, ModeCheck, nil)
			var pending *PendingTransactionError
			if !errors.As(err, &pending) {
				t.Fatalf("read-only check at moved owner = %v, want pending_transaction", err)
			}
			for _, name := range []string{filepath.Join(transactionDirectory, pending.ID, journalManifestFilename), fence, gitExcludePath, gitExcludeReceiptPath, applied, target} {
				if entry, ok := movedBefore[name]; !ok || !entry.mode.IsRegular() {
					t.Fatalf("moved fixture lost %s before retry", name)
				}
			}
			if movedBefore[gitExcludePath].content == beforeExclude.content {
				t.Fatal("fixture did not reach the exclusion write")
			}
			if wantNew := boundary == "journal retirement"; (movedBefore[applied].content != beforeApplied.content) != wantNew {
				t.Fatalf("unexpected applied receipt at %s: %q", boundary, movedBefore[applied].content)
			}
			_, err = NewEngine().RunStateFiles(t.Context(), moved, empty, Ledger{}, intents, ModeApply, finalize(nil))
			var busy *TransactionBusyError
			if !errors.As(err, &busy) || !strings.Contains(err.Error(), "pending recovery record blocks changes to Git exclusion metadata") {
				t.Fatalf("mutating retry at moved owner = %v, want persistent transaction_busy", err)
			}
			assertGuidance(err)
			if !reflect.DeepEqual(movedBefore, treeSnapshot(t, moved)) || !reflect.DeepEqual(replacementBefore, treeSnapshot(t, project)) {
				t.Fatal("refused retry changed the moved owner or replacement")
			}

			preserved := filepath.Join(parent, "preserved-replacement")
			if err := os.Rename(project, preserved); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(moved, project); err != nil {
				t.Fatal(err)
			}
			plan, err := NewEngine().RunStateFiles(t.Context(), project, empty, Ledger{}, intents, ModeApply, func(ledger Ledger) ([]StateFile, error) {
				for name, want := range map[string]exclusionRecoveryFixtureState{gitExcludePath: beforeExclude, applied: beforeApplied} {
					got := exclusionRecoveryState(t, filepath.Join(project, name))
					if !got.exists || got.mode != want.mode || got.content != want.content {
						t.Fatalf("retry did not restore the %s before-image before planning state", name)
					}
				}
				for _, name := range []string{filepath.Join(transactionDirectory, pending.ID), fence, gitExcludeReceiptPath, target} {
					if _, err := os.Lstat(filepath.Join(project, name)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("retry did not recover %s before new writes: %v", name, err)
					}
				}
				return finalize(nil)(ledger)
			})
			if err != nil {
				t.Fatalf("retry at original location: %v", err)
			}
			if _, err := NewEngine().Run(project, plan.NextLedger, intents, ModeCheck, nil); err != nil {
				t.Fatalf("check after retry at original location: %v", err)
			}
			if !reflect.DeepEqual(replacementBefore, treeSnapshot(t, preserved)) {
				t.Fatal("original-location recovery changed the replacement")
			}
		})
	}
}

func testGitExclusionCrashRecovery(t *testing.T, move, boundary string) {
	t.Helper()
	const childProject = "ACR_TEST_INTERRUPTED_EXCLUSION_PROJECT"
	const target = ".cursor/rules/generated.mdc"
	const vendorPath = ".agents/vendor/example/alpha"
	const vendorContent = "vendor package\n"
	const userPattern = "keep-*.local"
	intent := testIntent(target, "generated rule\n", OwnershipGenerated)
	empty := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}
	if project := os.Getenv(childProject); project != "" {
		exitAtExclusionBoundary(boundary)
		_, err := NewEngine().ApplyStateFilesWithVendorTrees(t.Context(), project, empty, Ledger{}, []Intent{intent}, func(Ledger) ([]StateFile, error) {
			return nil, nil
		}, func() (VendorTreeChanges, error) {
			return VendorTreeChanges{Installs: []VendorTreeInstall{{Path: vendorPath, Files: []VendorTreeFile{
				{Path: "README.md", Content: []byte(vendorContent), Mode: 0o644},
			}}}}, nil
		})
		t.Fatalf("realization did not reach the exclusion write: %v", err)
	}

	worktree := t.TempDir()
	initGit(t, worktree)
	writeFile(t, worktree, gitExcludePath, userPattern)
	if err := os.Chmod(filepath.Join(worktree, gitExcludePath), 0o640); err != nil {
		t.Fatal(err)
	}
	alphaRoot, betaRoot := worktree, worktree
	git := func(args ...string) {
		t.Helper()
		if output, err := exec.CommandContext(t.Context(), "git", append([]string{"-C", worktree}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	if move != "" {
		fixture := t.TempDir()
		alphaRoot, betaRoot = filepath.Join(fixture, "owner"), filepath.Join(fixture, "sibling")
		git("-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "--allow-empty", "-qm", "Seed")
		git("worktree", "add", "-q", "--detach", alphaRoot)
		git("worktree", "add", "-q", "--detach", betaRoot)
	}
	alpha, beta := filepath.Join(alphaRoot, "alpha"), filepath.Join(betaRoot, "beta")
	for _, project := range []string{alpha, beta} {
		if err := os.Mkdir(project, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var betaLedger, priorLedger Ledger
	apply := func(project string, next *Ledger) error {
		_, err := NewEngine().Run(project, empty, []Intent{intent}, ModeApply, func(ledger Ledger) error {
			*next = ledger
			return nil
		})
		return err
	}
	prior := filepath.Join(worktree, "prior")
	if err := os.Mkdir(prior, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := apply(prior, &priorLedger); err != nil {
		t.Fatal(err)
	}
	before := readFile(t, worktree, gitExcludePath)
	beforeReceipt := readFile(t, worktree, gitExcludeReceiptPath)
	requireExclusionCrash(t, childProject, alpha)
	crashed := readFile(t, worktree, gitExcludePath)
	crashedReceipt := readFile(t, worktree, gitExcludeReceiptPath)
	if (crashedReceipt != beforeReceipt) != (boundary == gitExcludeReceiptPath) {
		t.Fatalf("receipt did not stop at the %s boundary", boundary)
	}
	if !strings.Contains(crashed, "/alpha/"+target) {
		t.Fatalf("interrupted realization did not write its exclusion: %q", crashed)
	}
	if got := readFile(t, alpha, vendorPath+"/README.md"); got != vendorContent {
		t.Fatalf("interrupted realization did not promote the vendor tree: %q", got)
	}
	_, pendingErr := inspectTransactions(alpha)
	var pending *PendingTransactionError
	if !errors.As(pendingErr, &pending) {
		t.Fatalf("interrupted realization did not leave a pending journal: %v", pendingErr)
	}
	manifest, err := loadJournal(alpha, pending.ID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest.SchemaVersion != exclusionJournalSchemaVersion {
		t.Fatalf("mixed transaction journal schema = %d, want %d", manifest.SchemaVersion, exclusionJournalSchemaVersion)
	}
	assertSiblingRefused := func() {
		t.Helper()
		var busy *TransactionBusyError
		if err := apply(beta, &betaLedger); !errors.As(err, &busy) || !strings.Contains(err.Error(), "pending journal") {
			t.Fatalf("sibling realize returned %v, want recoverable exclusion contention", err)
		}
		claim, err := ClaimProject(prior)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := claim.Close(); err != nil {
				t.Error(err)
			}
		}()
		if _, err := claim.Recover(t.Context()); err != nil {
			t.Fatal(err)
		}
		_, err = NewEngine().ApplyClaimed(t.Context(), claim, priorLedger, Ledger{}, []Intent{intent}, func(Ledger) ([]StateFile, error) {
			return nil, nil
		}, nil)
		if !errors.As(err, &busy) || !strings.Contains(err.Error(), "pending journal") {
			t.Fatalf("converged sibling returned %v, want recoverable exclusion contention", err)
		}
		if got := readFile(t, worktree, gitExcludePath); got != crashed || len(betaLedger.Targets) != 0 {
			t.Fatalf("refused sibling changed the exclusion or ledger: %q, %+v", got, betaLedger)
		}
		if got := readFile(t, worktree, gitExcludeReceiptPath); got != crashedReceipt {
			t.Fatal("refused sibling changed the exclusion receipt")
		}
		for _, path := range []string{target, transactionDirectory} {
			if _, err := os.Lstat(filepath.Join(beta, path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused sibling left %s: %v", path, err)
			}
		}
	}
	assertSiblingRefused()
	if move != "" {
		moved := filepath.Join(filepath.Dir(alphaRoot), "moved owner")
		if move == "filesystem" {
			// An ordinary directory rename does not update Git's backlink.
			fencePath := filepath.ToSlash(filepath.Join(".git", "info", gitExclusionJournal))
			beforeFence := readFile(t, worktree, fencePath)
			if err := os.Rename(alphaRoot, moved); err != nil {
				t.Fatal(err)
			}
			selected := filepath.Join(moved, "alpha")
			beforeOwner := treeSnapshot(t, selected)
			err := RecoverTransactions(t.Context(), selected)
			var busy *TransactionBusyError
			var metadata *GitMetadataError
			if !errors.As(err, &busy) || !errors.As(err, &metadata) || metadata.reason != gitStale ||
				!strings.Contains(err.Error(), "return the same checkout to its original location") ||
				strings.Contains(err.Error(), alphaRoot) || strings.Contains(err.Error(), moved) {
				t.Fatalf("recovery with stale registration = %v, want path-free transaction_busy", err)
			}
			if got := readFile(t, worktree, fencePath); got != beforeFence ||
				readFile(t, worktree, gitExcludePath) != crashed ||
				!reflect.DeepEqual(beforeOwner, treeSnapshot(t, selected)) {
				t.Fatal("refused recovery changed the journal, exclusion, or fence")
			}
			if err := os.Rename(moved, alphaRoot); err != nil {
				t.Fatal(err)
			}
		} else {
			if boundary == gitExcludeReceiptPath {
				// Recent Git rewrites the backlink when converting to relative
				// worktree paths. The administrative directory still identifies it.
				git("-c", "worktree.useRelativePaths=true", "worktree", "move", alphaRoot, moved)
			} else {
				git("worktree", "move", alphaRoot, moved)
			}
			assertSiblingRefused()
			if err := os.MkdirAll(alpha, 0o755); err != nil {
				t.Fatal(err)
			}
			assertSiblingRefused()
			alpha = filepath.Join(moved, "alpha")
			alias := filepath.Join(filepath.Dir(moved), "owner-alias")
			if err := os.Symlink(moved, alias); err != nil {
				t.Fatal(err)
			}
			alpha = filepath.Join(alias, "alpha")
		}
	}

	if boundary == beforeExclusionGeneration {
		var conflict *RecoveryConflictError
		if err := RecoverTransactions(t.Context(), alpha); !errors.As(err, &conflict) {
			t.Fatalf("unpublished generation recovery = %v, want recovery_conflict", err)
		}
		assertSiblingRefused()
		if err := os.Rename(filepath.Join(worktree, gitExcludePath), filepath.Join(t.TempDir(), "saved-exclude")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(worktree, gitExcludePath), []byte(before), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := RecoverTransactions(t.Context(), alpha); err != nil {
		t.Fatal(err)
	}
	if boundary == beforeExclusionGeneration && readFile(t, worktree, gitExcludeReceiptPath) != beforeReceipt {
		t.Fatal("recovery restamped the separator receipt after manual reconciliation")
	}
	if got := readFile(t, worktree, gitExcludePath); got != before {
		t.Fatalf("recovered exclusion = %q, want exact before-image %q", got, before)
	}
	if info, err := os.Stat(filepath.Join(worktree, gitExcludePath)); err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("recovered exclusion mode = %v, %v", info, err)
	}
	if _, err := os.Lstat(filepath.Join(alpha, vendorPath)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("recovery left vendor tree at its live path: %v", err)
	}
	if got := readFile(t, alpha, recoveredVendorPath(pending.ID, 0)+"/README.md"); got != vendorContent {
		t.Fatalf("recovered vendor package = %q, want %q", got, vendorContent)
	}
	requireOnlyBorrowedTransactionLock(t, alpha)
	var alphaLedger Ledger
	if err := apply(beta, &betaLedger); err != nil {
		t.Fatalf("retry sibling: %v", err)
	}
	if err := apply(alpha, &alphaLedger); err != nil {
		t.Fatalf("retry recovered project: %v", err)
	}
	for _, ledger := range []Ledger{alphaLedger, betaLedger} {
		if len(ledger.Targets) != 1 || !ledger.Targets[0].Excluded {
			t.Fatalf("retried ledger lacks exclusion: %+v", ledger)
		}
	}
	for _, path := range []string{"alpha/" + target, "beta/" + target, "keep-notes.local"} {
		if output, err := exec.Command("git", "-C", worktree, "check-ignore", "-q", "--", path).CombinedOutput(); err != nil {
			t.Errorf("check-ignore %s: %v: %s", path, err, output)
		}
	}
	for _, installed := range []struct {
		project string
		ledger  Ledger
	}{{prior, priorLedger}, {alpha, alphaLedger}, {beta, betaLedger}} {
		if _, err := NewEngine().Run(installed.project, installed.ledger, nil, ModeApply, func(Ledger) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	want := userPattern
	if boundary == beforeExclusionGeneration {
		want += "\n" // The manually restored file cannot inherit the prior receipt.
	}
	if got := readFile(t, worktree, gitExcludePath); got != want {
		t.Fatalf("cleanup after recovery = %q, want %q", got, want)
	}
}

func TestGitExclusionRecoveryPreservesUnprovenAfterState(t *testing.T) {
	for _, scenario := range []struct {
		name, change, reason      string
		absent, published, legacy bool
	}{
		{name: "first append replaced", change: "replace", reason: "no recorded installation generation"},
		{name: "first append untouched", reason: "no recorded installation generation"},
		{name: "originally absent", change: "replace", reason: "no recorded installation generation", absent: true},
		{name: "legacy journal", change: "replace", reason: "no recorded installation generation", legacy: true},
		{name: "published generation edited and restored in place", change: "edit", reason: "different file generation", published: true},
		{name: "replacement after preflight", change: "late replace", reason: "changed during recovery", published: true},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			const childProject = "ACR_TEST_UNPROVEN_EXCLUSION_PROJECT"
			const userPattern = "keep-*.local"
			const target = ".cursor/rules/generated.mdc"
			const targetContent = "generated rule\n"
			const ledgerPath = ".agents/registry.lock"
			intent := testIntent(target, targetContent, OwnershipGenerated)
			empty := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}
			beforeLedger, err := json.Marshal(empty)
			if err != nil {
				t.Fatal(err)
			}
			if project := os.Getenv(childProject); project != "" {
				boundary := beforeExclusionGeneration
				if scenario.published {
					boundary = gitExcludePath
				}
				exitAtExclusionBoundary(boundary)
				_, err := NewEngine().RunStateFiles(t.Context(), project, empty, Ledger{}, []Intent{intent}, ModeApply, func(ledger Ledger) ([]StateFile, error) {
					content, err := json.Marshal(ledger)
					return []StateFile{{Path: ledgerPath, BeforeExists: true, BeforeContent: beforeLedger, BeforeMode: 0o644, Content: content, Mode: 0o644}}, err
				})
				t.Fatalf("realization did not reach the exclusion write: %v", err)
			}

			worktree := t.TempDir()
			initGit(t, worktree)
			worktree, err = filepath.EvalSymlinks(worktree)
			if err != nil {
				t.Fatal(err)
			}
			alpha, beta := filepath.Join(worktree, "owner"), filepath.Join(worktree, "sibling")
			if err := os.Mkdir(beta, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, alpha, ledgerPath, string(beforeLedger))
			writeFile(t, worktree, "staged", "index fixture\n")
			if output, err := exec.CommandContext(t.Context(), "git", "-C", worktree, "add", "-f", "staged").CombinedOutput(); err != nil {
				t.Fatalf("git add fixture: %v: %s", err, output)
			}
			exclude := filepath.Join(worktree, gitExcludePath)
			if scenario.absent {
				if err := os.Remove(exclude); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			} else {
				writeFile(t, worktree, gitExcludePath, userPattern)
				if err := os.Chmod(exclude, 0o640); err != nil {
					t.Fatal(err)
				}
			}
			requireExclusionCrash(t, childProject, alpha)
			after := readFile(t, worktree, gitExcludePath)
			installed, err := os.Stat(exclude)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(after, "/owner/"+target) || !scenario.absent && (!strings.HasPrefix(after, userPattern+"\n") || installed.Mode().Perm() != 0o640) {
				t.Fatalf("interruption did not leave the expected exclusion, got %q mode %o", after, installed.Mode().Perm())
			}
			if readFile(t, alpha, target) != targetContent || readFile(t, alpha, ledgerPath) == string(beforeLedger) {
				t.Fatal("fixture did not interrupt after native target and ledger writes")
			}
			_, err = inspectTransactions(alpha)
			var pending *PendingTransactionError
			if !errors.As(err, &pending) {
				t.Fatalf("missing interrupted journal: %v", err)
			}
			journal := filepath.Join(alpha, transactionDirectory, pending.ID)
			manifest, err := loadJournal(alpha, pending.ID)
			if err != nil {
				t.Fatal(err)
			}
			var exclusion *journalEntry
			for i := range manifest.Entries {
				if manifest.Entries[i].GitExclusion {
					exclusion = &manifest.Entries[i]
					break
				}
			}
			if exclusion == nil || exclusion.ExclusionEdit == nil {
				t.Fatal("journal did not contain the shared exclusion transition")
			}
			generation := exclusion.ExclusionEdit.AfterGeneration
			if scenario.published && (generation == (fileGeneration{}) || generation != fileGenerationOf(installed)) || !scenario.published && generation != (fileGeneration{}) {
				t.Fatalf("unexpected recorded installation generation: %+v", generation)
			}
			if scenario.legacy {
				exclusion.ExclusionEdit = nil
				manifest.SchemaVersion = journalSchemaVersion
				encoded, err := marshalJournal(manifest)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(journal, journalManifestFilename), encoded, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			replace := func() {
				t.Helper()
				replacement := filepath.Join(filepath.Dir(exclude), "replacement")
				if err := os.WriteFile(replacement, []byte(after), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(replacement, installed.Mode().Perm()); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(replacement, exclude); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(exclude)
				if err != nil || os.SameFile(installed, info) {
					t.Fatalf("fixture did not install a different inode: %v", err)
				}
			}
			switch scenario.change {
			case "replace":
				replace()
			case "edit":
				for _, content := range []string{"external edit\n", after} {
					if err := os.WriteFile(exclude, []byte(content), installed.Mode().Perm()); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Chtimes(exclude, installed.ModTime(), installed.ModTime()); err != nil {
					t.Fatal(err)
				}
				info, err := os.Stat(exclude)
				if err != nil || !os.SameFile(installed, info) || !info.ModTime().Equal(installed.ModTime()) || fileGenerationOf(info).Ctime == generation.Ctime {
					t.Fatalf("fixture did not restore bytes and mtime on the edited inode: %v", err)
				}
			}

			files := []string{
				exclude, filepath.Join(worktree, gitExcludeReceiptPath), filepath.Join(filepath.Dir(exclude), gitExclusionJournal),
				filepath.Join(worktree, ".git", "index"), filepath.Join(alpha, target), filepath.Join(alpha, ledgerPath),
				filepath.Join(beta, target), filepath.Join(beta, ledgerPath), filepath.Join(beta, transactionDirectory),
			}
			capture := func() map[string]exclusionRecoveryFixtureState {
				t.Helper()
				states := make(map[string]exclusionRecoveryFixtureState)
				for _, file := range files {
					states[file] = exclusionRecoveryState(t, file)
				}
				if err := filepath.WalkDir(journal, func(path string, _ fs.DirEntry, err error) error {
					if err == nil {
						states[path] = exclusionRecoveryState(t, path)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				return states
			}
			want := capture()
			if want[exclude].content != after || want[exclude].mode.Perm() != installed.Mode().Perm() {
				t.Fatal("external edit did not reproduce exact after-state bytes and mode")
			}
			if scenario.change == "late replace" {
				sync := rootedJournalDirectorySync
				t.Cleanup(func() { rootedJournalDirectorySync = sync })
				rootedJournalDirectorySync = func(directory *os.File) error {
					if filepath.Clean(directory.Name()) == journal {
						rootedJournalDirectorySync = sync
						replace()
						want[exclude] = exclusionRecoveryState(t, exclude)
					}
					return sync(directory)
				}
			}
			applySibling := func() error {
				_, err := NewEngine().Run(beta, empty, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
				return err
			}
			for attempt := range 2 {
				var conflict *RecoveryConflictError
				err := RecoverTransactions(t.Context(), alpha)
				reason := scenario.reason
				if scenario.change == "late replace" && attempt != 0 {
					reason = "different file generation"
				}
				if !errors.As(err, &conflict) || !strings.Contains(err.Error(), reason) {
					t.Fatalf("owner retry = %v, want recovery_conflict (%s)", err, reason)
				}
				for _, part := range []string{gitExcludePath, filepath.Join(transactionDirectory, filepath.Base(journal)), "preserve the live file separately", "Recreating the after-state bytes will not unblock recovery"} {
					if !strings.Contains(err.Error(), part) {
						t.Fatalf("recovery guidance %q does not include %q", err, part)
					}
				}
				var busy *TransactionBusyError
				if err := applySibling(); !errors.As(err, &busy) || !strings.Contains(err.Error(), "pending journal") {
					t.Fatalf("sibling retry = %v, want transaction_busy", err)
				}
				got := capture()
				if len(got) != len(want) {
					t.Fatalf("refusals changed the journal inventory: got %d entries, want %d", len(got), len(want))
				}
				for file, expected := range want {
					if state, ok := got[file]; !ok || state != expected {
						t.Errorf("refusals changed the bytes, mode, or generation of %s", file)
					}
				}
			}
			backup := filepath.Join(t.TempDir(), "saved-exclude")
			if err := os.Rename(exclude, backup); err != nil {
				t.Fatal(err)
			}
			if exclusion.BeforeExists {
				writeFile(t, worktree, gitExcludePath, readFile(t, journal, exclusion.BeforeImage))
				if err := os.Chmod(exclude, os.FileMode(exclusion.BeforeMode)); err != nil {
					t.Fatal(err)
				}
			}
			reconciled := exclusionRecoveryState(t, exclude)
			if err := RecoverTransactions(t.Context(), alpha); err != nil {
				t.Fatalf("recover after preserving and reconciling the exclusion: %v", err)
			}
			if exclusionRecoveryState(t, exclude) != reconciled || exclusionRecoveryState(t, filepath.Join(worktree, gitExcludeReceiptPath)).exists {
				t.Fatal("recovery rewrote the reconciled file or minted separator proof")
			}
			if exclusionRecoveryState(t, filepath.Join(alpha, target)).exists || readFile(t, alpha, ledgerPath) != string(beforeLedger) ||
				exclusionRecoveryState(t, journal).exists || exclusionRecoveryState(t, filepath.Join(filepath.Dir(exclude), gitExclusionJournal)).exists {
				t.Fatal("recovery did not roll back the transaction and retire the journal and recovery record")
			}
			if err := applySibling(); err != nil {
				t.Fatalf("sibling retry after owner recovery: %v", err)
			}
			if saved := exclusionRecoveryState(t, backup); saved.content != after || saved.mode.Perm() != installed.Mode().Perm() {
				t.Fatal("explicit reconciliation did not retain the saved after-state")
			}
		})
	}
}

type exclusionRecoveryFixtureState struct {
	exists     bool
	content    string
	mode       fs.FileMode
	generation fileGeneration
}

func exclusionRecoveryState(t *testing.T, path string) exclusionRecoveryFixtureState {
	t.Helper()
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return exclusionRecoveryFixtureState{}
	}
	if err != nil {
		t.Fatal(err)
	}
	state := exclusionRecoveryFixtureState{exists: true, mode: info.Mode(), generation: fileGenerationOf(info)}
	if !info.IsDir() {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		state.content = string(content)
	}
	return state
}

func TestGitExclusionRetirementSyncFailureKeepsFence(t *testing.T) {
	for _, restoreCanonical := range []bool{false, true} {
		name := "retry directory sync"
		if restoreCanonical {
			name = "recover restored canonical journal"
		}
		t.Run(name, func(t *testing.T) {
			worktree := t.TempDir()
			initGit(t, worktree)
			const userPattern = "keep-*.local"
			const target = ".cursor/rules/generated.mdc"
			writeFile(t, worktree, gitExcludePath, userPattern)
			alpha, beta := filepath.Join(worktree, "alpha"), filepath.Join(worktree, "beta")
			for _, project := range []string{alpha, beta} {
				if err := os.Mkdir(project, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			// The marker stores a physical path even when TempDir uses a symlink.
			journalParent, err := filepath.EvalSymlinks(worktree)
			if err != nil {
				t.Fatal(err)
			}
			journalParent = filepath.Join(journalParent, "alpha", transactionDirectory)
			syncFailure := errors.New("injected retirement directory sync failure")
			originalRename, originalRootSync := rootedJournalRename, rootedJournalDirectorySync
			t.Cleanup(func() {
				rootedJournalRename, rootedJournalDirectorySync = originalRename, originalRootSync
			})
			var canonical, retired string
			failSync := true
			rootedJournalRename = func(directory *os.Root, from, to string) error {
				if err := originalRename(directory, from, to); err != nil {
					return err
				}
				if strings.HasPrefix(filepath.Base(to), ".staging-complete-") && retired == "" {
					canonical, retired = filepath.Join(directory.Name(), from), filepath.Join(directory.Name(), to)
				}
				return nil
			}
			rootedJournalDirectorySync = func(directory *os.File) error {
				name := filepath.Clean(directory.Name())
				if failSync && retired != "" && (name == journalParent || name == filepath.Dir(retired)) {
					return syncFailure
				}
				return originalRootSync(directory)
			}
			ledgers := map[string]Ledger{}
			apply := func(project string) error {
				_, err := NewEngine().Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion},
					[]Intent{testIntent(target, "generated rule\n", OwnershipGenerated)}, ModeApply,
					func(ledger Ledger) error { ledgers[project] = ledger; return nil })
				return err
			}
			if err := apply(alpha); !errors.Is(err, syncFailure) {
				t.Fatalf("owner realization = %v, want retirement sync failure", err)
			}
			marker := filepath.Join(worktree, ".git", "info", gitExclusionJournal)
			data, err := os.ReadFile(marker)
			if err != nil {
				t.Fatalf("failed retirement lost its shared fence: %v", err)
			}
			var fence gitExclusionFence
			if err := json.Unmarshal(data, &fence); err != nil || filepath.Join(fence.Project.Path, transactionDirectory, fence.Journal) != filepath.Join(journalParent, filepath.Base(canonical)) {
				t.Fatalf("failed retirement lost its shared fence: %q, %v", data, err)
			}
			if _, err := os.Lstat(canonical); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("canonical journal should be absent until simulated crash: %v", err)
			}
			afterAlpha := readFile(t, worktree, gitExcludePath)
			alphaReceipt := readFile(t, worktree, gitExcludeReceiptPath)
			if err := apply(beta); !errors.Is(err, syncFailure) {
				t.Fatalf("sibling retry with an absent journal = %v, want sync failure", err)
			}
			if got := readFile(t, worktree, gitExcludePath); got != afterAlpha || len(ledgers[beta].Targets) != 0 {
				t.Fatalf("refused sibling wrote the exclusion or ledger: %q, %+v", got, ledgers[beta])
			}
			if got := readFile(t, worktree, gitExcludeReceiptPath); got != alphaReceipt {
				t.Fatal("refused sibling changed the exclusion receipt")
			}
			if _, err := os.Lstat(filepath.Join(beta, target)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("refused sibling wrote an output: %v", err)
			}
			if err := RecoverTransactions(t.Context(), alpha); !errors.Is(err, syncFailure) {
				t.Fatalf("owner cleanup = %v, want sync failure", err)
			}
			if _, err := os.Lstat(retired); err != nil {
				t.Fatalf("owner cleanup removed the journal before syncing its rename: %v", err)
			}
			failSync = false
			if restoreCanonical {
				// Model a crash losing the unsynced retirement rename.
				if err := os.Rename(retired, canonical); err != nil {
					t.Fatal(err)
				}
				var busy *TransactionBusyError
				if err := apply(beta); !errors.As(err, &busy) {
					t.Fatalf("sibling bypassed the restored journal: %v", err)
				}
				if err := RecoverTransactions(t.Context(), alpha); err != nil {
					t.Fatal(err)
				}
				if got := readFile(t, worktree, gitExcludePath); got != userPattern {
					t.Fatalf("recovered exclusion = %q, want original operator pattern", got)
				}
				if err := apply(alpha); err != nil {
					t.Fatalf("retry recovered owner: %v", err)
				}
			}
			if err := apply(beta); err != nil {
				t.Fatalf("retry sibling after durable retirement: %v", err)
			}
			if err := RecoverTransactions(t.Context(), alpha); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("durable retirement left its exclusion fence: %v", err)
			}
			for _, path := range []string{"alpha/" + target, "beta/" + target, "keep-notes.local"} {
				if output, err := exec.Command("git", "-C", worktree, "check-ignore", "-q", "--", path).CombinedOutput(); err != nil {
					t.Errorf("check-ignore %s: %v: %s", path, err, output)
				}
			}
		})
	}
}
