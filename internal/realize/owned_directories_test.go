//go:build darwin || linux

package realize

import (
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCreatedDirectoryBindingRejectsReplacementAfterObservation(t *testing.T) {
	root := openOwnedDirectoryFixture(t)
	const dir = ".claude/skills/example"
	created, err := ensureTransactionParents(root, dir+"/SKILL.md", true)
	if err != nil || len(created) != 3 {
		t.Fatalf("parent creation: %d directories, %v", len(created), err)
	}
	made := created[len(created)-1]
	if _, ok := createdDirectoryBinding(root, made); !ok {
		t.Fatal("the newly created directory has no binding")
	}
	if err := root.Rename(dir, dir+"-saved"); err != nil {
		t.Fatal(err)
	}
	if err := root.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, ok := createdDirectoryBinding(root, made); ok {
		t.Fatal("replacement directory received a creation binding")
	}
}

func TestDirectoryCreationDoesNotAdoptExistingDestination(t *testing.T) {
	for _, collision := range []bool{false, true} {
		name := "preexisting"
		if collision {
			name = "mkdir collision"
		}
		t.Run(name, func(t *testing.T) {
			root := openOwnedDirectoryFixture(t)
			const parent = ".claude/skills"
			const dir = parent + "/example"
			if err := root.MkdirAll(parent, 0o755); err != nil {
				t.Fatal(err)
			}
			makeDirectory := func() directoryIdentity {
				t.Helper()
				if err := root.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				id := inspectOwnedDirectory(root, dir)
				if !id.usable() {
					t.Fatal("fixture filesystem did not report a usable directory identity")
				}
				return id
			}
			var original directoryIdentity
			if !collision {
				original = makeDirectory()
			}
			created, err := ensureParentDirectoriesWith(root, dir+"/SKILL.md", true, func(name string, mode os.FileMode) error {
				if !collision || name != dir {
					t.Fatalf("unexpected mkdir of %q", name)
				}
				original = makeDirectory()
				err := root.Mkdir(name, mode)
				if !errors.Is(err, os.ErrExist) {
					t.Fatalf("mkdir of existing directory: %v", err)
				}
				return err
			})
			if err != nil || len(created) != 0 {
				t.Fatalf("existing directory was not accepted without adoption: %d created, %v", len(created), err)
			}
			if !original.usable() || inspectOwnedDirectory(root, dir) != original {
				t.Fatal("existing directory was replaced")
			}
		})
	}
}

func TestOwnedDirectoryInheritsDestinationPermissions(t *testing.T) {
	root := openOwnedDirectoryFixture(t)
	const parent = ".claude/skills"
	const dir = parent + "/example"
	if err := root.MkdirAll(parent, 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		rule := "everyone allow list,file_inherit,directory_inherit"
		if output, err := exec.Command("/bin/chmod", "+a", rule, filepath.Join(root.Name(), parent)).CombinedOutput(); err != nil {
			t.Fatalf("set inheritable directory ACL: %v: %s", err, output)
		}
	} else if err := root.Chmod(parent, 0o755|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}

	created, err := ensureTransactionParents(root, dir+"/SKILL.md", true)
	if err != nil || len(created) != 1 {
		t.Fatalf("parent creation: %d directories, %v", len(created), err)
	}
	if _, ok := createdDirectoryBinding(root, created[0]); !ok {
		t.Fatal("the directory with inherited permissions has no binding")
	}
	if runtime.GOOS == "darwin" {
		output, err := exec.Command("/bin/ls", "-lde", filepath.Join(root.Name(), dir)).CombinedOutput()
		if err != nil {
			t.Fatalf("read inherited directory ACL: %v: %s", err, output)
		}
		if !strings.Contains(string(output), "everyone inherited allow list") {
			t.Fatalf("directory did not inherit the destination parent's ACL: %s", output)
		}
	} else {
		info, err := root.Lstat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode()&os.ModeSetgid == 0 {
			t.Errorf("directory did not inherit setgid: %v", info.Mode())
		}
	}
}

func TestDirectoryCreationWithoutReadableAncestor(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can open a directory without read permission")
	}
	const ancestor = ".claude"
	const dir = ancestor + "/skills/example"
	makeFixture := func() *os.Root {
		t.Helper()
		root := openOwnedDirectoryFixture(t)
		if err := root.MkdirAll(path.Dir(dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := root.Chmod(ancestor, 0o100); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := root.Chmod(ancestor, 0o755); err != nil {
				t.Errorf("restore ancestor permissions: %v", err)
			}
		})
		return root
	}
	ordinary, ordinaryErr := ensureParentDirectories(makeFixture(), dir+"/SKILL.md")
	created, err := ensureTransactionParents(makeFixture(), dir+"/SKILL.md", true)
	// Confined path traversal can itself require read permission.
	if errors.Is(ordinaryErr, os.ErrPermission) {
		if len(ordinary) != 0 || len(created) != 0 || !errors.Is(err, os.ErrPermission) {
			t.Fatalf("tracking changed the ordinary refusal: ordinary = %d directories, %v; tracking = %d directories, %v", len(ordinary), ordinaryErr, len(created), err)
		}
		return
	}
	if ordinaryErr != nil || len(ordinary) != 1 || err != nil || len(created) != 1 {
		t.Fatalf("ordinary = %d directories, %v; tracking = %d directories, %v", len(ordinary), ordinaryErr, len(created), err)
	}
	if created[0].identity.usable() {
		t.Fatal("unreadable ancestor allowed ownership evidence")
	}
}

func openOwnedDirectoryFixture(t *testing.T) *os.Root {
	t.Helper()
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

func TestUninstallDirectoryCaseMatchRequiresIdentity(t *testing.T) {
	for _, same := range []bool{true, false} {
		name := "same directory"
		if !same {
			name = "different directory"
		}
		t.Run(name, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { root.Close() })
			const original = ".claude/skills/example/references"
			const alternate = ".claude/skills/example/References"
			if err := root.MkdirAll(original, 0o755); err != nil {
				t.Fatal(err)
			}
			binding := directoryBinding{Path: original, directoryIdentity: inspectOwnedDirectory(root, original)}
			if !binding.usable() {
				t.Fatal("fixture filesystem did not report a usable directory birth time")
			}
			receipt, err := encodeAppliedReceipt(root, Ledger{}, []directoryBinding{binding})
			if err != nil {
				t.Fatal(err)
			}
			const saved = ".claude/skills/saved"
			if err := root.Rename(original, saved); err != nil {
				t.Fatal(err)
			}
			if same {
				err = root.Rename(saved, alternate)
			} else {
				err = root.Mkdir(alternate, 0o755)
			}
			if err != nil {
				t.Fatal(err)
			}
			target := testTarget(alternate+"/new.md", "managed", OwnershipGenerated)
			plan := Plan{absentGenerated: []string{target.Path}}
			cleanup := UninstallDirectories(root, receipt, nil, testLedger(target), Ledger{}, plan, target.Entries[0].Source)
			if same {
				if len(cleanup.bindings) != 1 || cleanup.bindings[0].Path != alternate {
					t.Fatalf("same directory did not qualify for cleanup: %+v", cleanup.bindings)
				}
			} else if len(cleanup.bindings) != 0 {
				t.Fatalf("different directory qualified for cleanup: %+v", cleanup.bindings)
			}
		})
	}
}

func TestOwnedDirectoryRemovalRefusesSymlinkedPaths(t *testing.T) {
	for _, link := range []string{".claude/skills/example", ".claude/skills"} {
		t.Run(link, func(t *testing.T) {
			root, err := os.OpenRoot(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { root.Close() })
			const dir = ".claude/skills/example"
			if err := root.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			binding := directoryBinding{Path: dir, directoryIdentity: inspectOwnedDirectory(root, dir)}
			if !binding.usable() {
				t.Fatal("fixture filesystem did not report a usable directory birth time")
			}
			if err := root.Rename(link, link+"-saved"); err != nil {
				t.Fatal(err)
			}
			// The symlink resolves to the very same original directory. Neither
			// the matching inode nor emptiness makes a symlinked path eligible.
			if err := root.Symlink(path.Base(link)+"-saved", link); err != nil {
				t.Fatal(err)
			}
			if _, err := root.Stat(dir); err != nil {
				t.Fatal(err)
			}
			if err := removeOwnedDirectory(root, binding); err != nil {
				t.Fatal(err)
			}
			if info, err := root.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("symlink was removed or replaced: %v, %v", info, err)
			}
			if info, err := root.Stat(dir); err != nil || !info.IsDir() {
				t.Fatalf("symlink target was removed or replaced: %v, %v", info, err)
			}
		})
	}
}
