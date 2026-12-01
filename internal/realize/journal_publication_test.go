package realize

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestJournalPublicationFollowsOriginalProject(t *testing.T) {
	const id = "move-checkout"
	const target = "generated.md"
	const content = "managed content\n"
	const vendor = ".agents/vendor/example/alpha"
	for _, writer := range []string{"realize with vendor", "file transaction"} {
		for _, boundary := range []string{"during staging", "after fence"} {
			t.Run(writer+"/"+boundary, func(t *testing.T) {
				parent := t.TempDir()
				project, moved := filepath.Join(parent, "project"), filepath.Join(parent, "moved")
				initGit(t, project)
				writeFile(t, project, gitExcludePath, "# local patterns\n")
				writeFile(t, project, transactionLockPath, "") // pre-existing claim scaffolding
				before := treeSnapshot(t, project)

				move := func() {
					t.Helper()
					if err := os.Rename(project, moved); err != nil {
						t.Fatal(err)
					}
					writeFile(t, project, "unrelated.md", "separate project\n")
				}
				originalSync, originalRename := rootedJournalDirectorySync, rootedJournalRename
				t.Cleanup(func() { rootedJournalDirectorySync, rootedJournalRename = originalSync, originalRename })
				if boundary == "during staging" {
					rootedJournalDirectorySync = func(dir *os.File) error {
						if filepath.Base(filepath.Clean(dir.Name())) == ".staging-"+id {
							move()
						}
						return originalSync(dir)
					}
				} else {
					rootedJournalRename = func(root *os.Root, from, to string) error {
						if from == ".staging-"+id && to == id {
							move()
						}
						return originalRename(root, from, to)
					}
				}
				setFileTransactionID(t, id)
				intents := []Intent{testIntent(target, content, OwnershipGenerated)}
				var next Ledger
				apply := func() error {
					if writer == "file transaction" {
						return ApplyFileTransactionWithGitExclusion(t.Context(), project, testLedger(testTarget(target, content, OwnershipGenerated)), func(planned Ledger) ([]FileTransactionEdit, error) {
							next = planned
							return []FileTransactionEdit{{Path: target, Operation: "splice", BeforeAbsent: true, After: []byte(content), AfterMode: 0o644}}, nil
						}, nil, FileTransactionHooks{})
					}
					plan, err := NewEngine().ApplyStateFilesWithVendorTrees(t.Context(), project, testLedger(), Ledger{}, intents, func(Ledger) ([]StateFile, error) { return nil, nil }, func() (VendorTreeChanges, error) {
						return VendorTreeChanges{Installs: []VendorTreeInstall{{Path: vendor, Files: []VendorTreeFile{{Path: "docs/rule.md", Content: []byte(content), Mode: 0o640}}}}}, nil
					})
					next = plan.NextLedger
					return err
				}
				if err := apply(); !errors.Is(err, errTransactionClaimChanged) || !strings.Contains(err.Error(), "retry") || strings.Contains(err.Error(), parent) || strings.Contains(err.Error(), "were rolled back") {
					t.Fatalf("unexpected move diagnostic: %v", err)
				}
				rootedJournalDirectorySync, rootedJournalRename = originalSync, originalRename
				replacement := treeSnapshot(t, project)
				if len(replacement) != 2 || replacement["unrelated.md"].content != "separate project\n" {
					t.Fatalf("changed replacement: %v", replacement)
				}
				after := treeSnapshot(t, moved)
				if boundary == "during staging" {
					if !reflect.DeepEqual(before, after) {
						t.Fatal("move during staging changed original checkout")
					}
				} else {
					journal := filepath.Join(transactionDirectory, id)
					fence := ".git/info/" + gitExclusionJournal
					if !after[journal].mode.IsDir() || after[fence].content == "" {
						t.Fatal("missing canonical journal or Git fence")
					}
					for name := range after {
						if name == journal || strings.HasPrefix(name, journal+"/") || name == fence {
							delete(after, name)
						}
					}
					if !reflect.DeepEqual(before, after) {
						t.Fatal("published transaction changed target or borrowed state before owner retry")
					}
				}
				replacementPath := filepath.Join(parent, "replacement")
				if err := os.Rename(project, replacementPath); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(moved, project); err != nil {
					t.Fatal(err)
				}
				if err := apply(); err != nil {
					t.Fatalf("owner retry: %v", err)
				}
				if _, err := NewEngine().Run(project, next, intents, ModeCheck, nil); err != nil {
					t.Fatalf("check after retry: %v", err)
				}
				final := treeSnapshot(t, project)
				if final[target] != (treeEntry{content: content, mode: 0o644}) || final[transactionLockPath] != before[transactionLockPath] {
					t.Fatal("retry lost exact target or borrowed lock")
				}
				if writer == "realize with vendor" && final[vendor+"/docs/rule.md"] != (treeEntry{content: content, mode: 0o640}) {
					t.Fatal("retry lost vendor bytes or mode")
				}
				for _, name := range []string{filepath.Join(transactionDirectory, id), ".git/info/" + gitExclusionJournal} {
					if _, exists := final[name]; exists {
						t.Fatalf("retry retained %s", name)
					}
				}
				if !reflect.DeepEqual(replacement, treeSnapshot(t, replacementPath)) {
					t.Fatal("retry changed replacement")
				}
			})
		}
	}
}
