package realize

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestCanceledVendorApplyDoesNotStagePackage(t *testing.T) {
	project := t.TempDir()
	const destination = ".agents/vendor/example/alpha"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ledger := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}
	_, err := NewEngine().ApplyStateFilesWithVendorTrees(ctx, project, ledger, ledger, nil, func(Ledger) ([]StateFile, error) {
		cancel()
		return nil, nil
	}, func() (VendorTreeChanges, error) {
		return VendorTreeChanges{Installs: []VendorTreeInstall{{Path: destination, Files: []VendorTreeFile{
			{Path: "README.md", Content: []byte("vendor package\n"), Mode: 0o644},
		}}}}, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("vendor apply = %v, want cancellation", err)
	}
	if _, err := os.Lstat(filepath.Join(project, ".agents")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("canceled vendor apply left package or journal state: %v", err)
	}
}

func TestVendorPromotionSyncFailureRollsBack(t *testing.T) {
	project := t.TempDir()
	first := ".agents/vendor/example/alpha"
	second := ".agents/vendor/example/bravo"
	injected := errors.New("injected directory sync failure after promotion")
	oldSync := rootedJournalDirectorySync
	t.Cleanup(func() { rootedJournalDirectorySync = oldSync })
	failed := false
	rootedJournalDirectorySync = func(directory *os.File) error {
		if !failed && filepath.Clean(directory.Name()) == filepath.Dir(filepath.Join(project, second)) {
			if _, err := os.Stat(filepath.Join(project, second)); err == nil {
				failed = true
				return injected
			}
		}
		return oldSync(directory)
	}
	files := []VendorTreeFile{{Path: "README.md", Content: []byte("vendor package\n"), Mode: 0o644}}
	ledger := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}
	_, err := NewEngine().ApplyStateFilesWithVendorTrees(t.Context(), project, ledger, ledger, nil, func(Ledger) ([]StateFile, error) {
		return []StateFile{{Path: "agents.yaml", Content: []byte("agents: []\n"), Mode: 0o644}}, nil
	}, func() (VendorTreeChanges, error) {
		return VendorTreeChanges{Installs: []VendorTreeInstall{{Path: first, Files: files}, {Path: second, Files: files}}}, nil
	})
	if !errors.Is(err, injected) || !failed {
		t.Fatalf("apply error = %v, want injected sync failure", err)
	}
	for _, filename := range []string{first, second, ".agents/vendor", transactionDirectory, "agents.yaml"} {
		if _, err := os.Lstat(filepath.Join(project, filename)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("failed promotion left %s: %v", filename, err)
		}
	}
}

func TestVendorRollbackPreservesWriteThroughOpenFile(t *testing.T) {
	project := t.TempDir()
	const destination = ".agents/vendor/example/alpha"
	const before = "vendor\n"
	const edited = "edited\n"
	originalRename, originalSync := rootedJournalRename, rootedJournalDirectorySync
	t.Cleanup(func() { rootedJournalRename, rootedJournalDirectorySync = originalRename, originalSync })
	interrupted := errors.New("injected failure retiring transaction")
	var journal string
	rootedJournalRename = func(root *os.Root, from, to string) error {
		if strings.HasPrefix(filepath.Base(to), ".staging-complete-") {
			journal = from
			return interrupted
		}
		return originalRename(root, from, to)
	}
	ledger := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}
	_, err := NewEngine().ApplyStateFilesWithVendorTrees(t.Context(), project, ledger, ledger, nil, func(Ledger) ([]StateFile, error) {
		return nil, nil
	}, func() (VendorTreeChanges, error) {
		return VendorTreeChanges{Installs: []VendorTreeInstall{{Path: destination, Files: []VendorTreeFile{{Path: "README.md", Content: []byte(before), Mode: 0o644}}}}}, nil
	})
	if !errors.Is(err, interrupted) {
		t.Fatalf("apply error = %v, want interrupted retirement", err)
	}
	rootedJournalRename = originalRename
	file, err := os.OpenFile(filepath.Join(project, destination, "README.md"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	preserved := filepath.Join(project, recoveredVendorPath(filepath.Base(journal), 0))
	rootedJournalDirectorySync = func(directory *os.File) error {
		if filepath.Clean(directory.Name()) == filepath.Dir(preserved) {
			if _, err := file.WriteAt([]byte(edited), 0); err != nil {
				return err
			}
		}
		return originalSync(directory)
	}
	if err := RecoverTransactions(t.Context(), project); err != nil {
		t.Fatalf("recover with concurrent write = %v", err)
	}
	if content, err := os.ReadFile(filepath.Join(preserved, "README.md")); err != nil || string(content) != edited {
		t.Fatalf("concurrent content in recovered vendor tree = %q, %v", content, err)
	}
	if _, err := os.Lstat(filepath.Join(project, destination)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("rollback with concurrent write left %s: %v", destination, err)
	}
	if entries, err := os.ReadDir(filepath.Join(project, transactionDirectory)); err != nil || len(entries) != 0 {
		t.Fatalf("want empty transaction directory retained after recovery, got %v, %v", entries, err)
	}
}

func TestVendorRollbackRetirementPreservesLateWrite(t *testing.T) {
	project := t.TempDir()
	const first = ".agents/vendor/example/alpha"
	const second = ".agents/vendor/example/bravo"
	const fileName = "README.md"
	const original = "vendor\n"
	const edited = "edited\n"
	const latest = "latest\n"
	ledger := Ledger{SchemaVersion: CurrentLedgerSchemaVersion}
	files := []VendorTreeFile{{Path: fileName, Content: []byte(original), Mode: 0o644}}
	oldRename, oldSync := rootedJournalRename, rootedJournalDirectorySync
	t.Cleanup(func() { rootedJournalRename, rootedJournalDirectorySync = oldRename, oldSync })
	interrupted := errors.New("interrupt journal retirement")
	var journal string
	rootedJournalRename = func(root *os.Root, from, to string) error {
		if strings.HasPrefix(filepath.Base(to), ".staging-complete-") {
			journal = from
			return interrupted
		}
		return oldRename(root, from, to)
	}
	_, err := NewEngine().ApplyStateFilesWithVendorTrees(t.Context(), project, ledger, ledger, nil, func(Ledger) ([]StateFile, error) {
		return nil, nil
	}, func() (VendorTreeChanges, error) {
		return VendorTreeChanges{Installs: []VendorTreeInstall{{Path: first, Files: files}, {Path: second, Files: files}}}, nil
	})
	if !errors.Is(err, interrupted) {
		t.Fatalf("apply error = %v", err)
	}
	file, err := os.OpenFile(filepath.Join(project, first, fileName), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	id := filepath.Base(journal)
	firstFile := filepath.Join(project, recoveredVendorPath(id, 0), fileName)
	secondPath := filepath.Join(project, recoveredVendorPath(id, 1))
	wrote := false
	rootedJournalDirectorySync = func(directory *os.File) error {
		if filepath.Clean(directory.Name()) == filepath.Dir(secondPath) && !wrote {
			if _, err := os.Lstat(secondPath); err == nil {
				if _, err := file.WriteAt([]byte(edited), 0); err != nil {
					return err
				}
				wrote = true
			}
		}
		return oldSync(directory)
	}
	// Write after all recovery checks and interrupt the cleanup after the
	// canonical journal has been renamed. A retry may delete only the journal.
	rootedJournalRename = func(root *os.Root, from, to string) error {
		if err := oldRename(root, from, to); err != nil {
			return err
		}
		if strings.HasPrefix(filepath.Base(to), ".staging-complete-") {
			if content, err := os.ReadFile(firstFile); err != nil || string(content) != edited {
				t.Errorf("file written during the second rollback = %q, %v", content, err)
			}
			if _, err := file.WriteAt([]byte(latest), 0); err != nil {
				return err
			}
			return interrupted
		}
		return nil
	}
	if err := RecoverTransactions(t.Context(), project); !wrote || !errors.Is(err, interrupted) {
		t.Fatalf("recovery at journal retirement = %v", err)
	}
	rootedJournalRename = oldRename
	if err := RecoverTransactions(t.Context(), project); err != nil {
		t.Fatal(err)
	}
	if content, err := os.ReadFile(firstFile); err != nil || string(content) != latest {
		t.Fatalf("file after journal cleanup = %q, %v", content, err)
	}
	for _, name := range []string{first, second} {
		if _, err := os.Lstat(filepath.Join(project, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("rollback left %s: %v", name, err)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(project, transactionDirectory)); err != nil || len(entries) != 0 {
		t.Fatalf("want empty transaction directory retained after recovery, got %v, %v", entries, err)
	}
}

// OnVendorMigrationRename is visible only to the external test package.
func OnVendorMigrationRename(t *testing.T, hook func(string)) {
	original := transactionRenameHook
	t.Cleanup(func() { transactionRenameHook = original })
	transactionRenameHook = hook
}

// OnVendorCleanupCommit observes the rename that commits ownership.
func OnVendorCleanupCommit(t *testing.T, hook func()) {
	original := rootedJournalRename
	t.Cleanup(func() { rootedJournalRename = original })
	rootedJournalRename = func(root *os.Root, from, to string) error {
		if err := original(root, from, to); err != nil {
			return err
		}
		if strings.HasPrefix(to, committedVendorPrefix) {
			hook()
		}
		return nil
	}
}

// OnApplyClaim is visible only to the external test package.
func OnApplyClaim(t *testing.T, hook func()) {
	original := beforeApplyClaim
	t.Cleanup(func() { beforeApplyClaim = original })
	beforeApplyClaim = hook
}

// ArmVendorMigrationCrash is visible only to the external test package.
func ArmVendorMigrationCrash(point string) {
	kill := func() {
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			panic(err)
		}
		select {}
	}
	transactionRenameHook = func(target string) {
		if point == target {
			kill()
		}
	}
	vendorTreeSnapshotAfterOpen = func(target string) {
		if point == "stage" && strings.HasPrefix(target, "vendor-000000/") {
			kill()
		}
	}
	ownershipRenamed := false
	rootedJournalRename = func(root *os.Root, from, to string) error {
		if err := root.Rename(from, to); err != nil {
			return err
		}
		ownershipRenamed = strings.HasPrefix(to, committedVendorPrefix)
		if point == "publish" && strings.HasPrefix(from, ".staging-") ||
			point == "retire" && strings.HasPrefix(to, ".staging-complete-") {
			kill()
		}
		return nil
	}
	if point == "vendor-ownership-commit" {
		rootedJournalDirectorySync = func(directory *os.File) error {
			if err := directory.Sync(); err != nil {
				return err
			}
			if ownershipRenamed {
				kill()
			}
			return nil
		}
	}
	if point == "rollback-vendor" {
		rootedJournalDirectorySync = func(directory *os.File) error {
			if strings.HasPrefix(filepath.Base(filepath.Clean(directory.Name())), ".acr-recovered-vendors-") {
				kill()
			}
			return directory.Sync()
		}
	}
}

func FailVendorCleanupSync(fail func() error) func() {
	original := rootedJournalDirectorySync
	rootedJournalDirectorySync = func(directory *os.File) error {
		if strings.HasPrefix(filepath.Base(filepath.Clean(directory.Name())), committedVendorPrefix) {
			rootedJournalDirectorySync = original
			return fail()
		}
		return original(directory)
	}
	return func() { rootedJournalDirectorySync = original }
}

func FailRollbackParentSync(parent string) func() {
	original := rootedJournalDirectorySync
	rootedJournalDirectorySync = func(directory *os.File) error {
		if filepath.Base(filepath.Clean(directory.Name())) == parent {
			return syscall.EIO
		}
		return original(directory)
	}
	return func() { rootedJournalDirectorySync = original }
}

// Install after cleanup starts. The committed manifest still has to record
// compensation before rollback writes any restored generation. Allow after
// checkpoint writes before returning EIO.
func FailRollbackCheckpointWrite(after int) func() {
	original := rootedJournalFileWriter
	rootedJournalFileWriter = func(root *os.Root, name string, data []byte, mode os.FileMode) error {
		if name == journalManifestFilename && !strings.HasPrefix(filepath.Base(filepath.Clean(root.Name())), committedVendorPrefix) {
			if after == 0 {
				return syscall.EIO
			}
			after--
		}
		return original(root, name, data, mode)
	}
	return func() { rootedJournalFileWriter = original }
}
