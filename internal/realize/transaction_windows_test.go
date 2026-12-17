package realize

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestWindowsTransactionRefusesPathsBeforeClaim(t *testing.T) {
	project := t.TempDir()
	writeFile(t, project, "Observed.txt", "ordinary original\r\n")
	before := treeSnapshot(t, project)
	for _, edits := range [][]string{
		{"C:/target.txt"}, {"Observed.TXT"}, {"NUL.txt"}, {"new.txt."},
		{"new.txt "}, {"new.txt:stream"}, {"new/folder.txt", "New/other.txt"},
		{".Agents/registry.lock"}, {".GIT/info/exclude"},
	} {
		var plan []FileTransactionEdit
		for _, name := range edits {
			plan = append(plan, FileTransactionEdit{
				Path: name, Operation: "splice", BeforeAbsent: true, After: []byte("after"), AfterMode: 0o666,
			})
		}
		if err := ApplyFileTransaction(project, plan); err == nil {
			t.Fatalf("accepted native aliases or unsupported names %v", edits)
		}
		if after := treeSnapshot(t, project); len(after) != len(before) || after["Observed.txt"] != before["Observed.txt"] {
			t.Fatalf("refused paths %v altered the inventory: %v", edits, after)
		}
	}
	if _, err := os.Lstat(filepath.Join(project, ".agents")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path refusal created claim state: %v", err)
	}
}

func TestWindowsNativeJunctionRefusal(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "Original/notes.txt", "unchanged")
	command := exec.CommandContext(t.Context(), "cmd.exe", "/c", "mklink", "/J", "Alias", "Original")
	command.Dir = dir
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("create local fixture junction: %v: %s", err, output)
	}
	edit := FileTransactionEdit{Path: "Alias/notes.txt", Operation: "splice", Before: []byte("unchanged"),
		After: []byte("changed"), BeforeMode: 0o666, AfterMode: 0o666}
	if err := ApplyFileTransaction(dir, []FileTransactionEdit{edit}); err == nil {
		t.Fatal("transaction accepted an ordinary NTFS junction")
	}
	assertWindowsFixtureBytes(t, filepath.Join(dir, "Original", "notes.txt"), []byte("unchanged"))
	if _, err := os.Lstat(filepath.Join(dir, ".agents")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("junction refusal created claim state: %v", err)
	}
	if err := os.Rename(filepath.Join(dir, "Alias"), filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	project := filepath.Join(dir, "nested")
	initGit(t, project)
	if err := ApplyFileTransaction(project, []FileTransactionEdit{{
		Path: "generated.txt", Operation: "splice", BeforeAbsent: true, After: []byte("generated"), AfterMode: 0o666,
	}}); err != nil {
		t.Fatalf("ancestor junction blocked journal publication: %v", err)
	}
}

func TestWindowsDirectoryFlushHandleValidation(t *testing.T) {
	project := t.TempDir()
	writeFile(t, project, "Held/file.txt", "fixture")
	writeFile(t, project, "Other/file.txt", "fixture")
	root, err := os.OpenRoot(project)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	held, err := openRegular(root, "Held", os.O_RDONLY)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	info, err := transactionFileInfo(held)
	if err != nil {
		t.Fatal(err)
	}
	volumePath, err := windowsFinalPath(held.Fd(), volumeNameGUID)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, candidate, expected, volumePath, want string }{
		{"same directory", "Held", "Held", volumePath, ""},
		{"different directory", "Other", "Other", volumePath, "no longer identifies"},
		{"regular file", "Held/file.txt", "Held/file.txt", volumePath, "requires a real directory"},
		{"different spelling", "Held", "held", volumePath, "exact local disk spelling"},
		{"different volume path", "Held", "Held", volumePath + "-old", "moved or resolved to another volume"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			candidate, err := openRegular(root, tc.candidate, os.O_RDONLY)
			if err != nil {
				t.Fatal(err)
			}
			defer candidate.Close()
			err = verifyWindowsFlushHandle(syscall.Handle(candidate.Fd()), info, filepath.Join(project, tc.expected), tc.volumePath)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Fatalf("flush handle validation = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestWindowsNativePrivateJournalAndGeneration(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	claim, err := ClaimRootProject(root)
	if claim != nil {
		t.Fatal("scoped project claim on Windows succeeded", claim.Close())
	}
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("scoped project claim on Windows = %v, want unsupported", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatalf("scoped claim refusal changed the project: %v, %v", entries, err)
	}
	if err := preflightTransactionRoot(root); err != nil {
		t.Fatal(err)
	}
	// Inspect the empty file returned by the creation primitive, before the
	// replacement writer has called any preparation or written any bytes.
	const stage = "empty-stage"
	file, err := createTransactionTemporary(root, stage, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	info, statErr := transactionFileInfo(file)
	if err := errors.Join(statErr, file.Close()); err != nil {
		t.Fatal(err)
	}
	if info.Size() != 0 || verifyPrivateJournalFile(info) != nil {
		t.Fatalf("new empty stage has size %d and mode %v, want size zero and a private ACL", info.Size(), info.Mode())
	}
	if err := root.Remove(stage); err != nil {
		t.Fatal(err)
	}
	const name = "before-image"
	if err := writeFileAtomic(root, name, []byte("private"), 0o600); err != nil {
		t.Fatal(err)
	}
	if data, err := readRootJournalFile(root, name); err != nil || string(data) != "private" {
		t.Fatalf("read verified private before-image: %q, %v", data, err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != name {
		t.Fatalf("only the published before-image should remain: %v, %v", entries, err)
	}
	const ordinary = "ordinary"
	writeFile(t, dir, ordinary, "before")
	if _, err := readRootJournalFile(root, ordinary); err == nil {
		t.Fatal("ordinary inherited ACL supplied private journal evidence")
	}
	// Seed the NTFS change stamp explicitly so a real write can be
	// distinguished even when it occurs within one filesystem clock tick.
	mtime := time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC)
	if err := root.Chtimes(ordinary, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	stamp := windows.NsecToFiletime(mtime.UnixNano())
	fixedChange := int64(stamp.HighDateTime)<<32 | int64(stamp.LowDateTime)
	basic := struct {
		Creation, Access, Write, Change int64
		Attributes                      uint32
		_                               uint32
	}{Change: fixedChange}
	ordinaryFile, err := root.OpenFile(ordinary, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	setErr := windows.SetFileInformationByHandle(windows.Handle(ordinaryFile.Fd()), windows.FileBasicInfo,
		(*byte)(unsafe.Pointer(&basic)), uint32(unsafe.Sizeof(basic)))
	if err := errors.Join(setErr, ordinaryFile.Close()); err != nil {
		t.Fatal(err)
	}
	first, err := snapshotFile(root, ordinary)
	if err != nil {
		t.Fatal(err)
	}
	if first.generation.Ctime != fixedChange || first.generation.Mtime != mtime.UnixNano() {
		t.Fatalf("fixture did not retain the seeded NTFS times: %+v", first.generation)
	}
	writeFile(t, dir, ordinary, "edited")
	if err := root.Chtimes(ordinary, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	after, err := snapshotFile(root, ordinary)
	if err != nil {
		t.Fatal(err)
	}
	a, b := first.generation, after.generation
	if a.Device != b.Device || a.Inode != b.Inode || a.Size != b.Size || a.Mtime != b.Mtime || a.Ctime == b.Ctime {
		t.Fatalf("in-place NTFS generation = %+v -> %+v", a, b)
	}
}

func TestWindowsNativeSharingViolationRollsBack(t *testing.T) {
	project := t.TempDir()
	const target = "Human notes.txt"
	writeFile(t, project, target, "original\r\n")
	originalACL := windowsFixtureACL(t, filepath.Join(project, target))
	name, err := syscall.UTF16PtrFromString(filepath.Join(project, target))
	if err != nil {
		t.Fatal(err)
	}
	handle, err := syscall.CreateFile(name, syscall.GENERIC_READ, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE, nil, syscall.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.CloseHandle(handle)
	edit := FileTransactionEdit{Path: target, Operation: "splice", Before: []byte("original\r\n"),
		After: []byte("replacement\r\n"), BeforeMode: 0o666, AfterMode: 0o666}
	if err := ApplyFileTransaction(project, []FileTransactionEdit{edit}); err == nil || !errors.Is(err, syscall.Errno(32)) {
		t.Fatalf("wanted a native sharing violation, got %v", err)
	}
	assertWindowsFixtureBytes(t, filepath.Join(project, target), []byte("original\r\n"))
	if got := windowsFixtureACL(t, filepath.Join(project, target)); got != originalACL {
		t.Fatal("the failed replacement changed the existing owner, group or DACL")
	}
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project); err != nil || rolledBack {
		t.Fatalf("sharing violation left unexpected recovery work: rollback %t, err %v", rolledBack, err)
	}
}

func TestWindowsNativeRemovalRollbackKeepsOriginalObject(t *testing.T) {
	dir := t.TempDir()
	const name = "ordinary.txt"
	const id = "native-removal"
	const journal = transactionDirectory + "/" + id
	const removed = journal + "/removed/000000"
	writeFile(t, dir, name, "before")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	before, err := snapshotFile(root, name)
	if err != nil {
		t.Fatal(err)
	}
	acl := windowsFixtureACL(t, filepath.Join(dir, name))
	assertOriginal := func(location string) {
		t.Helper()
		got, err := snapshotFile(root, location)
		if err != nil || !got.exists || got.generation.Inode != before.generation.Inode ||
			got.generation.Device != before.generation.Device || !bytes.Equal(got.content, before.content) ||
			got.mode != before.mode {
			t.Fatalf("%s did not retain the original object: %v, %v", location, got, err)
		}
		if got := windowsFixtureACL(t, filepath.Join(dir, location)); got != acl {
			t.Fatalf("%s did not retain the original owner, group and DACL", location)
		}
	}
	assertMissing := func(location string) {
		t.Helper()
		if _, err := root.Lstat(location); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("%s should be absent, got %v", location, err)
		}
	}
	edit := FileTransactionEdit{Path: name, Operation: "remove", Before: before.content, BeforeMode: uint32(before.mode)}
	interrupted := errors.New("fixture stops after moving the original")
	rename, syncDir := fileTransactionRename, rootedJournalDirectorySync
	t.Cleanup(func() {
		fileTransactionRename = rename
		rootedJournalDirectorySync = syncDir
	})
	fileTransactionRename = func(root *os.Root, old, next string) error {
		if old == removed {
			return syscall.ERROR_ACCESS_DENIED
		}
		return rename(root, old, next)
	}
	hooks := FileTransactionHooks{
		TransactionID: func() (string, error) { return id, nil },
		AfterEdit: func(_ int, _ FileTransactionEdit) error {
			assertMissing(name)
			return interrupted
		},
	}
	var incomplete *IncompleteRecoveryError
	var conflict *RecoveryConflictError
	if err := ApplyFileTransactionWithHooks(dir, []FileTransactionEdit{edit}, nil, hooks); !errors.Is(err, interrupted) ||
		!errors.As(err, &incomplete) || !errors.As(incomplete.RecoveryErr, &conflict) ||
		!errors.Is(incomplete.RecoveryErr, syscall.ERROR_ACCESS_DENIED) {
		t.Fatalf("wanted an unconfirmed rollback with a staged rename failure: %v", err)
	}
	assertMissing(name)
	assertOriginal(removed)
	proof, err := loadJournal(dir, id)
	if err != nil || proof.SchemaVersion != originalRemovalJournalSchemaVersion || len(proof.Entries) != 1 {
		t.Fatalf("load original-object proof: %v, %v", proof, err)
	}
	if original := proof.Entries[0].OriginalRemoval; original == nil || original.Device != before.generation.Device ||
		original.Inode != before.generation.Inode || original.Security != acl {
		t.Fatal("published journal did not bind the original NTFS identity and owner, group and DACL")
	}
	manifest := readFile(t, dir, journal+"/"+journalManifestFilename)

	fileTransactionRename = rename
	// A recorded byte image does not authorize creation of a different NTFS object.
	const saved = journal + "/removed/saved"
	if err := root.Rename(removed, saved); err != nil {
		t.Fatal(err)
	}
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), dir); rolledBack || !errors.As(err, &conflict) {
		t.Fatalf("missing staged original: rollback %t, err %v", rolledBack, err)
	}
	assertMissing(name)
	assertOriginal(saved)
	if err := root.Rename(saved, removed); err != nil {
		t.Fatal(err)
	}

	rootedJournalDirectorySync = func(file *os.File) error {
		if filepath.Clean(file.Name()) == filepath.Clean(dir) {
			return interrupted
		}
		return syncDir(file)
	}
	for range 2 {
		if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), dir); rolledBack || !errors.Is(err, interrupted) {
			t.Fatalf("failed rollback sync: rollback %t, err %v", rolledBack, err)
		}
		assertOriginal(name)
		assertMissing(removed)
		if got := readFile(t, dir, journal+"/"+journalManifestFilename); got != manifest {
			t.Fatal("unconfirmed rollback changed the journal manifest")
		}
	}
	rootedJournalDirectorySync = syncDir
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), dir); !rolledBack || err != nil {
		t.Fatalf("retry after sync recovery: rollback %t, err %v", rolledBack, err)
	}
	assertOriginal(name)
	assertMissing(journal)
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), dir); rolledBack || err != nil {
		t.Fatalf("repeat after retirement: rollback %t, err %v", rolledBack, err)
	}
}

func TestWindowsNativeReadOnlyRefusal(t *testing.T) {
	t.Run("attribute", testWindowsNativeReadOnlyAttributeRefusal)
	t.Run("DACL", testWindowsNativeReadOnlyDACLRefusal)
}

func testWindowsNativeReadOnlyAttributeRefusal(t *testing.T) {
	dir := t.TempDir()
	const target = "Notes.txt"
	name := filepath.Join(dir, target)
	writeFile(t, dir, target, "original\r\n")
	if err := os.Chmod(name, 0o444); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if before.Mode().Perm() != 0o444 {
		t.Fatalf("fixture is not read-only: %v", before.Mode())
	}
	acl := windowsFixtureACL(t, name)
	edit := FileTransactionEdit{Path: target, Operation: "splice", Before: []byte("original\r\n"),
		BeforeMode: 0o444, After: []byte("updated\r\n"), AfterMode: 0o666}
	if err := ApplyFileTransaction(dir, []FileTransactionEdit{edit}); err == nil || !strings.Contains(err.Error(), "roll back existing file mode 444") {
		t.Fatalf("wanted read-only refusal before publication, got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".agents")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only refusal created claim or journal state: %v", err)
	}
	assertWindowsFixtureBytes(t, name, edit.Before)
	after, err := os.Stat(name)
	if err != nil || !os.SameFile(before, after) || after.Mode() != before.Mode() || !after.ModTime().Equal(before.ModTime()) {
		t.Fatalf("read-only refusal changed file metadata: %v, %v", after, err)
	}
	if windowsFixtureACL(t, name) != acl {
		t.Fatal("read-only refusal changed the original ACL")
	}
}

func testWindowsNativeReadOnlyDACLRefusal(t *testing.T) {
	dir := t.TempDir()
	const target = "Notes.txt"
	writeFile(t, dir, target, "ordinary notes\r\n")
	user, err := windows.GetCurrentThreadEffectiveToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	// Keep read access and allow deleting this temporary fixture during
	// cleanup. Do not set the Windows read-only attribute.
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FRSD;;;" + user.User.Sid.String() + ")")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(filepath.Join(dir, target), windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	before, err := snapshotFile(root, target)
	if err != nil || !before.exists || before.mode != 0o666 {
		t.Fatalf("expected a readable fixture with ordinary Windows mode bits, got mode %03o, err %v", before.mode, err)
	}
	assertRefused := func(err error) {
		t.Helper()
		if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) || !strings.Contains(err.Error(), "verify durable Windows rollback access") {
			t.Fatalf("wanted an ACL refusal before journal preparation, got %v", err)
		}
	}
	assertRefused(preflightPlanMutations([]preparedOperation{{
		operation: Operation{Path: target, Mode: 0o666}, root: root, path: target, snapshot: before,
	}}))
	edit := FileTransactionEdit{Path: target, Operation: "splice", Before: before.content,
		BeforeMode: 0o666, After: []byte("updated notes\r\n"), AfterMode: 0o666}
	// Even on regression the fixture stops before any journal or edit.
	hooks := FileTransactionHooks{TransactionID: func() (string, error) {
		return "", errors.New("fixture stops before journal preparation")
	}}
	assertRefused(ApplyFileTransactionWithHooks(dir, []FileTransactionEdit{edit}, nil, hooks))
	if after, err := snapshotFile(root, target); err != nil || !matchesGitSnapshot(before, after) || before.security != after.security {
		t.Fatalf("permission refusal changed the original bytes, identity, mode or ACL: %v", err)
	}
}

func TestWindowsNativeNestedDirectoryRollback(t *testing.T) {
	for _, name := range []string{"empty", "occupied"} {
		t.Run(name, func(t *testing.T) { testWindowsNativeNestedDirectoryRollback(t, name == "occupied") })
	}
}

func testWindowsNativeNestedDirectoryRollback(t *testing.T, occupied bool) {
	project := t.TempDir()
	writeFile(t, project, "existing/notes.txt", "retained")
	const parent = "existing/generated/nested"
	const target = parent + "/example.txt"
	const note = parent + "/unrelated.txt"
	var originalParent os.FileInfo
	intent := testIntent(target, "new content", OwnershipGenerated)
	intent.Mode = 0o666
	interrupted := errors.New("fixture stops after the nested file is installed")
	_, err := NewEngine().Run(project, Ledger{SchemaVersion: BaselineLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error {
		assertWindowsFixtureBytes(t, filepath.Join(project, target), intent.Content)
		if occupied {
			writeFile(t, project, note, "unrelated notes")
			info, err := os.Stat(filepath.Join(project, parent))
			if err != nil {
				t.Fatal(err)
			}
			originalParent = info
		}
		return interrupted
	})
	var incomplete *IncompleteRecoveryError
	if !errors.Is(err, interrupted) || errors.As(err, &incomplete) {
		t.Fatalf("wanted rollback after the injected finalizer failure, got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(project, target)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback did not remove the generated file: %v", err)
	}
	if occupied {
		info, err := os.Stat(filepath.Join(project, parent))
		if err != nil || originalParent == nil || !os.SameFile(originalParent, info) {
			t.Fatalf("rollback did not retain the occupied directory: %v", err)
		}
		assertWindowsFixtureBytes(t, filepath.Join(project, note), []byte("unrelated notes"))
	} else if _, err := os.Lstat(filepath.Join(project, "existing/generated")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback did not remove both transaction-created parents: %v", err)
	}
	assertWindowsFixtureBytes(t, filepath.Join(project, "existing/notes.txt"), []byte("retained"))
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), project); rolledBack || err != nil {
		t.Fatalf("nested rollback did not retire its journal: rollback %t, err %v", rolledBack, err)
	}
}

func TestWindowsNativeSharedTransaction(t *testing.T) {
	const (
		ownerEnvironment = "ACR_TEST_WINDOWS_TRANSACTION_OWNER"
		target           = "Live notes.txt"
		ready            = "windows fixture owner holds published transaction"
	)
	ledger := Ledger{SchemaVersion: CurrentLedgerSchemaVersion,
		Targets: []Target{{Path: "Généré notes.txt", Ownership: OwnershipGenerated}}}
	apply := func(ctx context.Context, project string, hooks FileTransactionHooks) error {
		return ApplyFileTransactionWithGitExclusion(ctx, project, ledger, func(Ledger) ([]FileTransactionEdit, error) {
			return []FileTransactionEdit{{Path: target, Operation: "splice", Before: []byte("before\r\n"),
				After: []byte("after\r\n"), BeforeMode: 0o666, AfterMode: 0o666}}, nil
		}, nil, hooks)
	}
	if owner := os.Getenv(ownerEnvironment); owner != "" {
		if err := apply(t.Context(), owner, FileTransactionHooks{AfterEdit: func(_ int, edit FileTransactionEdit) error {
			if edit.Path == target {
				fmt.Println(ready)
				// The parent holds stdin open until it kills this owner.
				var unexpected [1]byte
				if _, err := io.ReadFull(os.Stdin, unexpected[:]); err != nil {
					return fmt.Errorf("owner stdin closed before termination: %w", err)
				}
				return fmt.Errorf("unexpected byte on owner stdin: %#x", unexpected[0])
			}
			return nil
		}}); err != nil {
			t.Fatal(err)
		}
		t.Fatal("fixture owner exited before being terminated")
	}

	dir := t.TempDir()
	repo, owner, sibling := filepath.Join(dir, "Git dépôt"), filepath.Join(dir, "First owner"), filepath.Join(dir, "Second sibling")
	gitPath, err := exec.LookPath("git.exe")
	if err != nil {
		t.Fatal(err)
	}
	git := func(root string, args ...string) string {
		t.Helper()
		command := exec.CommandContext(t.Context(), gitPath, append([]string{"-C", root}, args...)...)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
		return string(output)
	}
	if err := os.Mkdir(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Logf("native %s/%s fixture on %s: %s %s", runtime.GOOS, runtime.GOARCH, filepath.VolumeName(dir), gitPath, git(repo, "--version"))
	git(repo, "init", "-q")
	git(repo, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "--allow-empty", "-qm", "Seed")
	git(repo, "worktree", "add", "-q", "--detach", owner)
	git(repo, "worktree", "add", "-q", "--detach", sibling)
	const excludeBefore = "# user pattern\r\nlocal-user-file"
	exclude := filepath.Join(repo, ".git", "info", "exclude")
	if err := os.WriteFile(exclude, []byte(excludeBefore), 0o666); err != nil {
		t.Fatal(err)
	}
	excludeACL := windowsFixtureACL(t, exclude)
	writeFile(t, owner, target, "before\r\n")
	targetPath := filepath.Join(owner, target)
	targetACL := windowsFixtureACL(t, targetPath)

	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.CommandContext(t.Context(), binary, "-test.run=^TestWindowsNativeSharedTransaction$")
	child.Env = append(child.Environ(), ownerEnvironment+"="+owner)
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stderr = os.Stderr
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	done := false
	defer func() {
		if !done {
			if err := child.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				t.Error(err)
			}
			child.Wait()
		}
	}()
	rendezvous := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		var diagnostic strings.Builder
		for scanner.Scan() {
			if scanner.Text() == ready {
				rendezvous <- nil
				return
			}
			diagnostic.WriteString(scanner.Text() + "\n")
		}
		rendezvous <- fmt.Errorf("owner did not report a published journal: %s (%v)", diagnostic.String(), scanner.Err())
	}()
	select {
	case err := <-rendezvous:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(90 * time.Second):
		t.Fatal("timed out waiting for the owner fixture")
	}

	assertBusy := func(root, wantPath string) {
		t.Helper()
		snapshot := func() map[string]treeEntry {
			t.Helper()
			if root == owner {
				// The live owner holds a mandatory byte-range lock on this claim.
				return treeSnapshotWithMetadataOnlyFile(t, root, transactionLockPath)
			}
			return treeSnapshot(t, root)
		}
		before := snapshot()
		if root == owner {
			if claim, ok := before[transactionLockPath]; !ok || !claim.mode.IsRegular() {
				t.Fatalf("expected a regular transaction claim at %s in %s", transactionLockPath, root)
			}
		}
		var err error
		if done {
			err = apply(t.Context(), root, FileTransactionHooks{})
		} else {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				result := make(chan error, 1)
				go func() { result <- apply(ctx, root, FileTransactionHooks{}) }()
				// The owner has published its journal and stays paused. At
				// quiescence the contender has returned or is waiting on a lock.
				synctest.Wait()
				cancel()
				err = <-result
			})
		}
		var busy *TransactionBusyError
		if !errors.As(err, &busy) || busy.Path != wantPath {
			t.Fatalf("contention from %s = %v, want busy at %s", root, err, wantPath)
		}
		if after := snapshot(); !reflect.DeepEqual(before, after) {
			t.Fatalf("loser at %s changed the file inventory", root)
		}
	}
	assertBusy(owner, transactionLockPath)
	assertBusy(sibling, gitExclusionMetadata)
	var pending *PendingTransactionError
	ownerRoot, err := os.OpenRoot(owner)
	if err != nil {
		t.Fatal(err)
	}
	_, inspection := InspectRootTransactions(ownerRoot)
	if err := ownerRoot.Close(); err != nil {
		t.Fatal(err)
	}
	if err := inspection; !errors.As(err, &pending) {
		t.Fatalf("expected the owner's readable, ACL-verified live journal: %v", err)
	}
	assertWindowsFixtureBytes(t, targetPath, []byte("after\r\n"))
	excludeAfter, err := os.ReadFile(exclude)
	if err != nil || !bytes.HasPrefix(excludeAfter, []byte(excludeBefore)) {
		t.Fatalf("shared replacement lost unmanaged bytes: %q, %v", excludeAfter, err)
	}
	if got := windowsFixtureACL(t, exclude); got != excludeACL {
		t.Fatal("shared replacement changed the owner, group or DACL")
	}
	git(owner, "check-ignore", "--", "Généré notes.txt")
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	if err := child.Wait(); err == nil {
		t.Fatal("terminated fixture child returned success")
	}
	done = true
	assertBusy(sibling, gitExclusionMetadata)

	// An ordinary editor may save while the owner is down. Preserve that
	// third image and the evidence, then restore the recorded after-image.
	if err := os.WriteFile(targetPath, []byte("external\r\n"), 0o666); err != nil {
		t.Fatal(err)
	}
	var conflict *RecoveryConflictError
	if _, err := RecoverTransactionsWithStatus(t.Context(), owner); !errors.As(err, &conflict) {
		t.Fatalf("rollback should refuse the user's new bytes: %v", err)
	}
	assertWindowsFixtureBytes(t, targetPath, []byte("external\r\n"))
	assertWindowsFixtureBytes(t, exclude, excludeAfter)
	assertBusy(sibling, gitExclusionMetadata)
	if err := os.WriteFile(targetPath, []byte("after\r\n"), 0o666); err != nil {
		t.Fatal(err)
	}

	sync := rootedJournalDirectorySync
	t.Cleanup(func() { rootedJournalDirectorySync = sync })
	interrupted := errors.New("fixture interrupted owner directory sync")
	rootedJournalDirectorySync = func(file *os.File) error {
		if filepath.Clean(file.Name()) == owner {
			return interrupted
		}
		return sync(file)
	}
	if _, err := RecoverTransactionsWithStatus(t.Context(), owner); !errors.Is(err, interrupted) && (err == nil || !strings.Contains(err.Error(), interrupted.Error())) {
		t.Fatalf("rollback sync did not fail at the fixture boundary: %v", err)
	}
	assertBusy(sibling, gitExclusionMetadata)
	rootedJournalDirectorySync = sync
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), owner); err != nil || !rolledBack {
		t.Fatalf("owner retry: rollback %t, err %v", rolledBack, err)
	}
	assertWindowsFixtureBytes(t, targetPath, []byte("before\r\n"))
	assertWindowsFixtureBytes(t, exclude, []byte(excludeBefore))
	if windowsFixtureACL(t, targetPath) != targetACL || windowsFixtureACL(t, exclude) != excludeACL {
		t.Fatal("rollback changed the owner, group or DACL")
	}
	before := treeSnapshot(t, owner)
	if rolledBack, err := RecoverTransactionsWithStatus(t.Context(), owner); err != nil || rolledBack {
		t.Fatalf("repeat recovery: rollback %t, err %v", rolledBack, err)
	}
	if !reflect.DeepEqual(before, treeSnapshot(t, owner)) {
		t.Fatal("repeat recovery changed the owner inventory")
	}
}

func TestWindowsNativeGitDrainAfterLeaderExit(t *testing.T) {
	const childRole = "ACR_TEST_WINDOWS_GIT_DRAIN_ROLE"
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const test = "-test.run=^TestWindowsNativeGitDrainAfterLeaderExit$"
	switch os.Getenv(childRole) {
	case "holder":
		// Keep the inherited output pipes open until the parent releases us.
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		return
	case "leader":
		cmd := exec.Command(binary, test)
		cmd.Env = append(cmd.Environ(), childRole+"=holder")
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stderr, "ordinary leader diagnostic")
		os.Exit(7)
	}
	ctx := t.Context()
	waitForRelease, release, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := errors.Join(release.Close(), waitForRelease.Close()); err != nil {
			t.Error(err)
		}
	}()
	cmd := exec.CommandContext(ctx, binary, test)
	cmd.Env = append(cmd.Environ(), childRole+"=leader")
	cmd.Stdin = waitForRelease
	_, err = runPreparedInspectionGit(ctx, cmd, gitDiscoverOperation)
	var exit *exec.ExitError
	if !errors.Is(err, exec.ErrWaitDelay) || !errors.As(err, &exit) || exit.ExitCode() != 7 ||
		!bytes.Contains(exit.Stderr, []byte("ordinary leader diagnostic")) {
		t.Fatalf("expected the actual leader error, diagnostic and bounded drain error, got %v", err)
	}
}

func windowsFixtureACL(t *testing.T, name string) string {
	t.Helper()
	file, err := os.Open(name)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	_, acl, err := windowsSecurity(file)
	if err != nil {
		t.Fatal(err)
	}
	return acl
}

func assertWindowsFixtureBytes(t *testing.T, name string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(name)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("%s: got %q, %v, want %q", name, got, err, want)
	}
}

func TestWindowsNativeRealizationRemovalRollback(t *testing.T) {
	t.Run("finalization failure", func(t *testing.T) {
		testWindowsNativeRealizationRemovalRollback(t, false)
	})
	t.Run("stream added before rename", func(t *testing.T) {
		testWindowsNativeRealizationRemovalRollback(t, true)
	})
}

func testWindowsNativeRealizationRemovalRollback(t *testing.T, addStream bool) {
	t.Helper()
	project := t.TempDir()
	const target = "AGENTS.md"
	intent := testIntent(target, "managed guidance\r\n", OwnershipGenerated)
	intent.Mode = 0o666
	engine := NewEngine()
	plan, err := engine.Run(project, Ledger{SchemaVersion: CurrentLedgerSchemaVersion}, []Intent{intent}, ModeApply, func(Ledger) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	filename := filepath.Join(project, target)
	original, err := os.Stat(filename)
	if err != nil {
		t.Fatal(err)
	}
	acl := windowsFixtureACL(t, filename)
	const streamBytes = "user data\r\n"
	stream := filename + ":note"
	if addStream {
		rename := fileTransactionRename
		t.Cleanup(func() { fileTransactionRename = rename })
		fileTransactionRename = func(root *os.Root, old, next string) error {
			if old == target {
				if err := os.WriteFile(stream, []byte(streamBytes), 0o600); err != nil {
					return fmt.Errorf("write fixture named stream: %w", err)
				}
			}
			return rename(root, old, next)
		}
	}
	injected := errors.New("fail after realization removed the original")
	finalized := false
	_, err = engine.Run(project, plan.NextLedger, nil, ModeApply, func(Ledger) error {
		finalized = true
		if addStream {
			return nil
		}
		if _, err := os.Stat(filename); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("file not staged for removal: %v", err)
		}
		return injected
	})
	var incomplete *IncompleteRecoveryError
	if addStream {
		if finalized || err == nil || !strings.Contains(err.Error(), "data stream") ||
			!strings.Contains(err.Error(), "preserve or move any named streams") || errors.As(err, &incomplete) {
			t.Fatalf("wanted stream refusal and rollback before ledger finalization, got finalized %t, error %v", finalized, err)
		}
		assertWindowsFixtureBytes(t, stream, []byte(streamBytes))
	} else if !errors.Is(err, injected) || errors.As(err, &incomplete) {
		t.Fatalf("wanted rollback of realization removal, got %v", err)
	}
	restored, err := os.Stat(filename)
	if err != nil || !os.SameFile(original, restored) || windowsFixtureACL(t, filename) != acl {
		t.Fatalf("rollback did not restore the original file and ACL: %v", err)
	}
	assertWindowsFixtureBytes(t, filename, intent.Content)
	if recovered, err := RecoverTransactionsWithStatus(t.Context(), project); recovered || err != nil {
		t.Fatalf("rollback left a pending journal: %t, %v", recovered, err)
	}
}
