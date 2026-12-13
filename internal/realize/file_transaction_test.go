package realize

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
)

func TestWriteSetupFileRefusesChangedBeforeImage(t *testing.T) {
	const filename = ".agents/.gitignore"
	for _, change := range []string{"edited", "created", "removed", "chmod"} {
		t.Run(change, func(t *testing.T) {
			project := t.TempDir()
			if err := os.Mkdir(filepath.Join(project, ".agents"), 0o755); err != nil {
				t.Fatal(err)
			}
			if change != "created" {
				writeFile(t, project, filename, "notes/\n")
			}
			root, err := os.OpenRoot(project)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			state, _, err := ReadRootStateFile(root, filename)
			if err != nil {
				t.Fatal(err)
			}
			state.Content = []byte("notes/\n/registry.lock\n")
			state.Mode = 0o644

			switch change {
			case "edited", "created":
				writeFile(t, project, filename, "editor-backups/\n")
			case "removed":
				if err := root.Remove(filename); err != nil {
					t.Fatal(err)
				}
			case "chmod":
				if err := root.Chmod(filename, 0o444); err != nil {
					t.Fatal(err)
				}
			}
			want := treeSnapshot(t, project)
			if err := WriteSetupFile(root, state); err == nil || !strings.Contains(err.Error(), "changed before replacement") {
				t.Errorf("WriteSetupFile error = %v, want stale before-image refusal", err)
			}
			if !reflect.DeepEqual(want, treeSnapshot(t, project)) {
				t.Error("setup write changed the externally edited tree")
			}
		})
	}
}

func TestFileTransactionMoveDoesNotClaimRollback(t *testing.T) {
	parent := t.TempDir()
	project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
	const filename = "tessl.json"
	writeFile(t, project, filename, "{}\n")
	injected := errors.New("finalization interrupted")
	var replacement map[string]treeEntry
	err := ApplyFileTransactionWithHooks(project, []FileTransactionEdit{{
		Path: filename, Operation: "remove", Before: []byte("{}\n"), BeforeMode: 0o644,
	}}, nil, FileTransactionHooks{AfterEdit: func(int, FileTransactionEdit) error {
		if err := os.Rename(project, moved); err != nil {
			t.Fatal(err)
		}
		writeFile(t, project, filename, "replacement\n")
		replacement = treeSnapshot(t, project)
		return injected
	}})
	var incomplete *IncompleteRecoveryError
	if !errors.Is(err, injected) || !errors.As(err, &incomplete) || !strings.Contains(err.Error(), "--project") ||
		strings.Contains(err.Error(), "were rolled back") || strings.Contains(err.Error(), parent) {
		t.Fatalf("file transaction should report unconfirmed recovery without host paths, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(moved, filename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file transaction unexpectedly restored removal in moved project: %v", err)
	}
	if err := RecoverTransactions(t.Context(), moved); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, moved, filename); got != "{}\n" {
		t.Fatalf("owner retry didn't restore the removal: %q", got)
	}
	if !reflect.DeepEqual(replacement, treeSnapshot(t, project)) {
		t.Fatal("transaction or retry changed the replacement")
	}
}

func setFileTransactionID(t *testing.T, id string) {
	t.Helper()
	original := transactionID
	transactionID = func() (string, error) { return id, nil }
	t.Cleanup(func() { transactionID = original })
}

func TestRemovalBeforeImageIsStagedBeforeAnyRename(t *testing.T) {
	project := t.TempDir()
	filename := filepath.Join(project, "tessl.json")
	content := []byte("manifest\n")
	if err := os.WriteFile(filename, content, 0o640); err != nil {
		t.Fatal(err)
	}
	setFileTransactionID(t, "tx-staging")
	original := fileTransactionRename
	defer func() { fileTransactionRename = original }()
	checked := false
	fileTransactionRename = func(root *os.Root, oldname, newname string) error {
		manifestData, err := os.ReadFile(filepath.Join(project, transactionDirectory, "tx-staging", journalManifestFilename))
		if err != nil {
			t.Fatalf("read committed manifest before rename: %v", err)
		}
		var manifest journalManifest
		if err := json.Unmarshal(manifestData, &manifest); err != nil {
			t.Fatal(err)
		}
		if len(manifest.Entries) != 1 {
			t.Fatalf("journal entries = %#v", manifest.Entries)
		}
		entry := manifest.Entries[0]
		if entry.Operation != "remove" || entry.BeforeHash != contentHash(content) || entry.BeforeSize != int64(len(content)) || entry.BeforeMode != 0o640 || entry.RemovedImage == "" {
			t.Fatalf("removal journal entry = %#v", entry)
		}
		before, err := os.ReadFile(filepath.Join(project, transactionDirectory, "tx-staging", filepath.FromSlash(entry.BeforeImage)))
		if err != nil || string(before) != string(content) {
			t.Fatalf("before-image = %q, %v", before, err)
		}
		checked = true
		return original(root, oldname, newname)
	}
	edit := FileTransactionEdit{Path: "tessl.json", Operation: "remove", Before: content, BeforeMode: 0o640}
	if err := ApplyFileTransaction(project, []FileTransactionEdit{edit}); err != nil {
		t.Fatal(err)
	}
	if !checked {
		t.Fatal("removal ran without observing the staging barrier")
	}
}

func TestRemovalFallsBackToBeforeImageOnEXDEV(t *testing.T) {
	project := t.TempDir()
	filename := filepath.Join(project, "tessl.json")
	content := []byte("manifest\n")
	if err := os.WriteFile(filename, content, 0o644); err != nil {
		t.Fatal(err)
	}
	setFileTransactionID(t, "tx-exdev")
	original := fileTransactionRename
	defer func() { fileTransactionRename = original }()
	fileTransactionRename = func(*os.Root, string, string) error { return syscall.EXDEV }
	edit := FileTransactionEdit{Path: "tessl.json", Operation: "remove", Before: content, BeforeMode: 0o644}
	if err := ApplyFileTransaction(project, []FileTransactionEdit{edit}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filename); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("EXDEV fallback retained target: %v", err)
	}
}

func TestRemovalRecoveryRestoresSymlinkFromRemovedArea(t *testing.T) {
	project := t.TempDir()
	if err := os.MkdirAll(filepath.Join(project, ".agents", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	const target = "../../.tessl/plugins/example/orphan/skills/review"
	link := filepath.Join(project, ".agents", "skills", "tessl__review")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	original, err := os.Lstat(link)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := claimTransactions(project)
	if err != nil {
		t.Fatal(err)
	}
	setFileTransactionID(t, "tx-link")
	edit := FileTransactionEdit{Path: ".agents/skills/tessl__review", Operation: "remove", BeforeMode: uint32(original.Mode().Perm()), LinkTarget: target}
	id, err := createFileTransactionJournal(t.Context(), claim, []FileTransactionEdit{edit}, transactionID)
	if err != nil {
		t.Fatal(err)
	}
	if manifest, err := loadJournal(project, id); err != nil || manifest.SchemaVersion != 1 {
		t.Fatalf("file-only writer must retain v1: version %d, error %v", manifest.SchemaVersion, err)
	}
	removed := filepath.Join(project, transactionDirectory, id, "removed", "000000")
	if err := os.Rename(link, removed); err != nil {
		t.Fatal(err)
	}
	if err := claim.Close(); err != nil {
		t.Fatal(err)
	}
	rename := fileTransactionRename
	t.Cleanup(func() { fileTransactionRename = rename })
	fileTransactionRename = func(*os.Root, string, string) error { return syscall.EACCES }
	for range 2 {
		if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project); rolledBack || !errors.Is(err, syscall.EACCES) {
			t.Fatalf("staged rename failure: rolledBack=%t, err=%v", rolledBack, err)
		}
		if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("destination after failed rename: %v", err)
		}
		if staged, err := os.Lstat(removed); err != nil || !os.SameFile(original, staged) {
			t.Fatalf("original symlink missing from journal: %v", err)
		}
	}
	fileTransactionRename = rename
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project); !rolledBack || err != nil {
		t.Fatalf("retry after clearing rename failure: rolledBack=%t, err=%v", rolledBack, err)
	}
	if _, err := os.Stat(filepath.Join(project, transactionDirectory, id)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("journal after successful retry: %v", err)
	}
	restored, err := os.Readlink(link)
	if err != nil || restored != target {
		t.Fatalf("restored link = %q, %v", restored, err)
	}
	info, err := os.Lstat(link)
	if err != nil || !os.SameFile(original, info) || original.Mode() != info.Mode() {
		t.Fatalf("recovery did not return the staged symlink with its original mode: %v", err)
	}
}

func TestWriteSetupFileKeepsReplacementReadable(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	const name = ".agents/.gitignore"
	if err := root.Mkdir(".agents", 0755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, dir, name, "# original\n")
	state, _, err := ReadRootStateFile(root, name)
	if err != nil {
		t.Fatal(err)
	}
	state.Content = make([]byte, maxTargetBytes+1)
	var tooLarge *FileTooLargeError
	if err := WriteSetupFile(root, state); !errors.As(err, &tooLarge) || tooLarge.Path != name {
		t.Fatalf("expected size refusal for %s, got %v", name, err)
	}
	if got, err := root.ReadFile(name); err != nil || string(got) != "# original\n" {
		t.Fatalf("original changed: size %d, %v", len(got), err)
	}
}
