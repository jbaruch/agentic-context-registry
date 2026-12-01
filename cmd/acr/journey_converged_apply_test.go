package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestConvergedApplyWithVerifiedArchive(t *testing.T) {
	for _, command := range []string{"realize", "migrate"} {
		for _, projectKind := range []string{"standalone", "git"} {
			t.Run(command+"/"+projectKind, func(t *testing.T) {
				github := newJourneyGitHub(t)
				pkg := newJourneySmallPackage(t, "example/alpha", "1.0.0")
				github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
				project := newJourneyProject(t, github)
				t.Setenv("TMPDIR", t.TempDir())
				args := []string{"realize", "--json"}
				wantProbes := 1
				if command == "migrate" {
					journeyTesslConsumer(t, project, pkg)
					if projectKind == "git" {
						verify8GitCommit(t, project.root)
					}
					args = []string{"migrate", "tessl", "--map", pkg.fullName + "=" + pkg.source + "@latest", "--vendor-unmapped", "--non-interactive", "--json"}
					wantProbes = 3
				} else {
					if projectKind == "git" {
						journeyGit(t, project.root, "init", "-q")
					}
					project.runSubprocess(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
					project.runSubprocess(0, "install", pkg.source, "--non-interactive")
				}
				project.runSubprocess(0, args...)
				if github.RequestCount("https://"+journeyCodeloadHost+"/") == 0 {
					t.Fatal("no archive payload fetched on cold setup")
				}
				parent := project.path(".agents")
				if err := os.Chmod(parent, 0o555); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(parent, 0o755); err != nil {
						t.Error(err)
					}
				})
				// Fix the containing directory's mtime so even a short-lived
				// claim file cannot escape detection on coarse filesystems.
				stamp := time.Date(2002, 1, 2, 3, 4, 5, 0, time.UTC)
				if err := os.Chtimes(parent, stamp, stamp); err != nil {
					t.Fatal(err)
				}
				before, metadata := project.snapshot(), convergedApplyMetadata(t, project.root)
				github.ResetRequests()
				result := journeyResult(t, project.runSubprocess(0, args...).stdout)
				if command == "migrate" && result["wrote"] != false {
					t.Fatalf("repeat migration reported a write: %v", result["wrote"])
				}
				requests := github.Requests()
				if len(requests) != wantProbes {
					t.Fatalf("warm requests = %v, want only %d archive access probes", requests, wantProbes)
				}
				for _, request := range requests {
					if !strings.HasSuffix(request, "/repos/"+pkg.fullName+"/tarball/"+pkg.commit) {
						t.Fatalf("unexpected warm request %q", request)
					}
				}
				project.assertUnchanged(before, "a converged apply")
				assertConvergedApplyMetadata(t, metadata, project.root)

				claim, err := realize.ClaimProject(project.root)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := claim.Close(); err != nil {
						t.Error(err)
					}
				})
				github.ResetRequests()
				busy := project.runSubprocess(1, args...)
				if code := journeyError(t, busy.stderr)["code"]; code != "transaction_busy" || len(github.Requests()) != 0 {
					t.Fatalf("concurrent claim: code=%v, requests=%v", code, github.Requests())
				}
				project.assertUnchanged(before, "a busy apply with no journal claim")
				assertConvergedApplyMetadata(t, metadata, project.root)
			})
		}
	}
}

func TestApplyHandlesStagingResidueAndReceiptDrift(t *testing.T) {
	project := newJourneyProject(t, newJourneyGitHub(t))
	project.runSubprocess(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.runSubprocess(0, "realize")
	transactionDir := project.path(".agents/.acr-transactions")
	if err := os.MkdirAll(filepath.Join(transactionDir, ".staging-synthetic"), 0o700); err != nil {
		t.Fatal(err)
	}
	transactionBefore, err := os.Lstat(transactionDir)
	if err != nil {
		t.Fatal(err)
	}
	before := project.snapshot()
	delete(before, ".agents/.acr-transactions/.staging-synthetic")
	project.runSubprocess(0, "realize")
	project.assertUnchanged(before, "recovery from staging residue")
	transactionAfter, err := os.Lstat(transactionDir)
	if err != nil || !os.SameFile(transactionBefore, transactionAfter) {
		t.Fatalf("apply did not preserve the pre-existing transaction directory: %v", err)
	}
	if err := os.Remove(project.path(".agents/.acr-applied.json")); err != nil {
		t.Fatal(err)
	}
	project.runSubprocess(0, "realize")
	project.assertUnchanged(before, "the receipt-only repair after recovering staging residue")
}

func convergedApplyMetadata(t *testing.T, root string) map[string]fs.FileInfo {
	t.Helper()
	metadata := make(map[string]fs.FileInfo)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if isTransientGitInternal(relative) && !strings.HasPrefix(relative, ".git/info/") {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		metadata[relative], err = entry.Info()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return metadata
}

func assertConvergedApplyMetadata(t *testing.T, before map[string]fs.FileInfo, root string) {
	t.Helper()
	after := convergedApplyMetadata(t, root)
	if len(before) != len(after) {
		t.Errorf("metadata entry count changed from %d to %d", len(before), len(after))
	}
	for path, old := range before {
		current := after[path]
		if current == nil || !os.SameFile(old, current) || old.Mode() != current.Mode() || !old.ModTime().Equal(current.ModTime()) || changeTime(old) != changeTime(current) {
			t.Errorf("%s identity, mode, mtime or ctime changed", path)
		}
	}
}

func changeTime(info fs.FileInfo) any {
	// Linux and macOS expose the same timespec under different field names.
	stat := reflect.ValueOf(info.Sys()).Elem()
	for _, name := range []string{"Ctim", "Ctimespec"} {
		if value := stat.FieldByName(name); value.IsValid() {
			return value.Interface()
		}
	}
	return nil
}
