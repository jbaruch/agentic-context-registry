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
				github := newInProcessJourneyGitHub(t)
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
					project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
					project.run(0, "install", pkg.source, "--non-interactive", "--lock-only")
				}
				project.run(0, args...)
				if github.RequestCount("https://"+journeyCodeloadHost+"/") == 0 {
					t.Fatal("no archive payload fetched on cold setup")
				}
				warmProject := convergedApplyMetadata(t, project.root)
				warmCache := convergedApplyMetadata(t, project.stateHome)
				project.run(0, append(args, "--dry-run")...)
				if command == "realize" {
					project.run(0, "check", "--json")
				}
				assertConvergedApplyMetadata(t, warmProject, project.root)
				assertConvergedApplyMetadata(t, warmCache, project.stateHome)
				parent := project.path(".agents")
				transactionDir := project.path(".agents/.acr-transactions")
				t.Cleanup(func() {
					if err := os.Chmod(parent, 0o755); err != nil {
						t.Error(err)
					}
					if err := os.Chmod(transactionDir, 0o700); err != nil && !os.IsNotExist(err) {
						t.Error(err)
					}
				})
				// Fix directory mtimes to detect even a short-lived claim file
				// on coarse filesystems.
				stamp := time.Date(2002, 1, 2, 3, 4, 5, 0, time.UTC)
				assertWarmApply := func(what string, directories ...string) {
					for _, dir := range directories {
						if err := os.Chtimes(dir, stamp, stamp); err != nil {
							t.Fatal(err)
						}
					}
					before, metadata := project.snapshot(), convergedApplyMetadata(t, project.root)
					github.ResetRequests()
					result := journeyResult(t, project.run(0, args...).stdout)
					if command == "migrate" && result["wrote"] != false {
						t.Fatalf("%s reported a write: %v", what, result["wrote"])
					}
					requests := github.Requests()
					if len(requests) != wantProbes {
						t.Fatalf("%s requests = %v, want only %d archive access probes", what, requests, wantProbes)
					}
					for _, request := range requests {
						if !strings.HasSuffix(request, "/repos/"+pkg.fullName+"/tarball/"+pkg.commit) {
							t.Fatalf("%s made unexpected request %q", what, request)
						}
					}
					project.assertUnchanged(before, what)
					assertConvergedApplyMetadata(t, metadata, project.root)
				}
				if err := os.Chmod(parent, 0o555); err != nil {
					t.Fatal(err)
				}
				assertWarmApply("a converged apply without transaction scaffolding", parent)

				if err := os.Chmod(parent, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(filepath.Join(transactionDir, ".staging-synthetic"), 0o700); err != nil {
					t.Fatal(err)
				}
				scaffold, err := os.Lstat(transactionDir)
				if err != nil {
					t.Fatal(err)
				}
				project.run(0, args...)
				if after, err := os.Lstat(transactionDir); err != nil || !os.SameFile(scaffold, after) {
					t.Fatalf("staging cleanup did not preserve the scaffold: %v", err)
				}
				if entries, err := os.ReadDir(transactionDir); err != nil || len(entries) != 0 {
					t.Fatalf("staging cleanup left entries %v: %v", entries, err)
				}
				if err := os.Chmod(parent, 0o555); err != nil {
					t.Fatal(err)
				}
				assertWarmApply("a converged apply with a writable empty scaffold", parent, transactionDir)
				for _, mode := range []fs.FileMode{0o500, 0o555} {
					if err := os.Chmod(transactionDir, mode); err != nil {
						t.Fatal(err)
					}
					assertWarmApply("a converged apply with a read-only empty scaffold", parent, transactionDir)
				}

				before, metadata := project.snapshot(), convergedApplyMetadata(t, project.root)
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
				busy := project.runContending(1, args...)
				if code := journeyError(t, busy.stderr)["code"]; code != "transaction_busy" || len(github.Requests()) != 0 {
					t.Fatalf("concurrent claim: code=%v, requests=%v", code, github.Requests())
				}
				project.assertUnchanged(before, "a busy apply with no journal claim")
				assertConvergedApplyMetadata(t, metadata, project.root)
			})
		}
	}
}

func TestFreshnessInstallLeavesArchiveCacheUntouched(t *testing.T) {
	for _, existing := range []bool{false, true} {
		name := "absent"
		if existing {
			name = "populated"
		}
		t.Run(name, func(t *testing.T) {
			github := newInProcessJourneyGitHub(t)
			project := newJourneyProject(t, github)
			project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
			install := func(repository string) {
				t.Helper()
				pkg := newJourneySmallPackage(t, repository, "1.0.0")
				github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
				project.run(0, "install", pkg.source, "--non-interactive", "--lock-only")
			}
			cache := filepath.Join(project.stateHome, "package-archives")
			var before map[string]fs.FileInfo
			if existing {
				install("example/alpha")
				project.run(0, "realize")
				before = convergedApplyMetadata(t, cache)
			}
			install("example/beta")
			github.ResetRequests()
			project.run(0, "freshness", "run", "--policy", "install", "--json")
			if github.RequestCount("https://"+journeyCodeloadHost+"/") == 0 {
				t.Fatal("expected freshness install to materialize the uncached package")
			}
			if existing {
				assertConvergedApplyMetadata(t, before, cache)
			} else if _, err := os.Lstat(cache); !os.IsNotExist(err) {
				t.Fatalf("expected the archive cache to remain absent, stat returned %v", err)
			}
		})
	}
}

func TestFreshnessInstallNamesUpdatedPackages(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			github := newInProcessJourneyGitHub(t)
			project := newJourneyProject(t, github)
			project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
			seed := func(repository, version string) string {
				pkg := newJourneySmallPackage(t, repository, version)
				github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
				return pkg.source
			}
			project.run(0, "install", seed("example/alpha", "1.0.0"), "--non-interactive")
			project.run(0, "install", seed("example/beta", "1.0.0"), "--non-interactive")
			seed("example/alpha", "1.1.0")

			args := []string{"freshness", "run", "--policy", "install"}
			if format == "text" {
				const want = "restart_required: Restart affected agents to load freshness changes: codex\ngithub:example/alpha v1.0.0 -> v1.1.0\n"
				if got := project.run(0, args...).stderr; got != want {
					t.Fatalf("notice = %q, want %q", got, want)
				}
				return
			}
			versions, _ := journeyResult(t, project.run(0, append(args, "--json")...).stdout)["versions"].([]any)
			if len(versions) != 1 {
				t.Fatalf("versions = %v, want only the moved dependency", versions)
			}
			moved, _ := versions[0].(map[string]any)
			if moved["source"] != "github:example/alpha" || moved["from"] != "v1.0.0" || moved["to"] != "v1.1.0" {
				t.Fatalf("moved dependency = %v", moved)
			}
		})
	}
}

func TestPackageArchiveCacheWarningPreservesJSONError(t *testing.T) {
	for _, command := range []string{"realize", "migrate"} {
		t.Run(command, func(t *testing.T) {
			github := newInProcessJourneyGitHub(t)
			pkg := newJourneyPackageFrom(t, "example/alpha", "1.0.0", []journeyFile{
				{path: "agent-plugin.yaml", body: `schemaVersion: 1
name: example/alpha
version: 1.0.0
source:
  repository: https://github.com/example/alpha
artifacts:
  rules:
    - id: always
      path: rules/always.md
      activation:
        mode: always
  skills:
    - id: cache-example
      path: skills/cache-example
`},
				{path: "rules/always.md", body: "# Inert cache fixture\n"},
				{path: "skills/cache-example/SKILL.md", body: "---\nname: cache-example\ndescription: Describe a cache fixture.\n---\nInert test content.\n"},
			})
			github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
			project := newJourneyProject(t, github)
			project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
			args, wantCode := []string{"realize"}, "realization_failed"
			if command == "migrate" {
				reverify2Put(t, project.root, "tessl.json", `{"name":"consumer","dependencies":{"example/alpha":{"version":"1.0.0"}}}`, 0o644)
				const installed = ".tessl/plugins/example/alpha"
				reverify2Put(t, project.root, installed+"/.tessl-plugin/plugin.json", `{"name":"example/alpha","version":"1.0.0","rules":["rules/always.md"],"skills":["skills/cache-example"]}`, 0o644)
				reverify2Put(t, project.root, installed+"/rules/always.md", pkg.body(t, "rules/always.md"), 0o644)
				reverify2Put(t, project.root, installed+"/skills/cache-example/SKILL.md", pkg.body(t, "skills/cache-example/SKILL.md"), 0o644)
				if err := os.MkdirAll(project.path(".codex/skills"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink("../../"+installed+"/skills/cache-example", project.path(".codex/skills/tessl__cache-example")); err != nil {
					t.Fatal(err)
				}
				args = []string{"migrate", "tessl", "--map", pkg.fullName + "=" + pkg.source + "@latest"}
				wantCode = "migrate_failed"
			} else {
				project.run(0, "install", pkg.source, "--non-interactive", "--lock-only")
			}
			project.run(0, args...)
			before := project.snapshot()
			dryRun := append(args, "--dry-run")
			jsonRun := append(dryRun, "--json")
			badState := filepath.Join(t.TempDir(), "private-state-path")
			if err := os.WriteFile(badState, []byte("not a directory"), 0o600); err != nil {
				t.Fatal(err)
			}

			github.mutex.Lock()
			delete(github.repositoryLocked(pkg.fullName).Archives, pkg.commit)
			github.mutex.Unlock()
			t.Setenv("ACR_STATE_HOME", filepath.Join(t.TempDir(), "absent"))
			baseline := project.run(1, jsonRun...)
			baselineText := project.run(1, dryRun...)
			failure := journeyError(t, baseline.stderr)
			message, _ := failure["message"].(string)
			if failure["code"] != wantCode || !strings.Contains(message, "not found or is inaccessible") {
				t.Fatalf("ordinary cache miss error = %v, want %s from the archive 404", failure, wantCode)
			}
			const report = "retry the command.\nReport persistent failures at https://github.com/jbaruch/agentic-context-registry/issues\n"
			cause, fix, _ := strings.Cut(message, "; ")
			fix, _, _ = strings.Cut(fix, "; ")
			if _, ok := journeyEnvelope(t, baseline.stderr)["result"]; ok || baseline.stdout != "" ||
				baselineText.stdout != "" || baselineText.stderr != "acr "+command+": "+cause+"\n"+fix+"\n"+report {
				t.Fatalf("unexpected output for an ordinary cache miss: JSON=%q text=%q", baseline.stderr, baselineText.stderr)
			}

			t.Setenv("ACR_STATE_HOME", badState)
			failed := project.run(1, jsonRun...)
			notice := assertCacheNoticeOnError(t, baseline, failed, badState)
			text := project.run(1, dryRun...)
			if text.stdout != "" || text.stderr != "package_archive_cache_unavailable: "+strings.ReplaceAll(notice, "; ", "\n")+"\n"+baselineText.stderr {
				t.Fatalf("text failure did not report the sanitized warning and the original 404: %q", text.stderr)
			}

			github.PublishSource(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
			succeeded := project.run(0, jsonRun...)
			notices, _ := journeyResult(t, succeeded.stdout)["notices"].([]any)
			cacheNotices := 0
			for _, entry := range notices {
				if notice, ok := entry.(map[string]any); ok && notice["code"] == "package_archive_cache_unavailable" {
					cacheNotices++
				}
			}
			if cacheNotices != 1 || strings.Count(succeeded.stderr, "package_archive_cache_unavailable:") != 1 ||
				!strings.Contains(succeeded.stderr, "set ACR_STATE_HOME") || strings.Contains(succeeded.stderr, badState) {
				t.Fatalf("successful fallback did not report one sanitized cache notice: result notices=%v stderr=%q", notices, succeeded.stderr)
			}
			project.assertUnchanged(before, "archive cache fallback during dry-run")
			if command == "migrate" {
				// A finalization refusal also carries a structured migration report.
				journeyGit(t, project.root, "init", "-q")
				finalize := append(args, "--finalize", "--dry-run", "--json")
				t.Setenv("ACR_STATE_HOME", filepath.Join(t.TempDir(), "absent"))
				ordinary := project.run(4, finalize...)
				report, ok := journeyEnvelope(t, ordinary.stderr)["result"].(map[string]any)
				if !ok || report["blockers"] == nil || journeyError(t, ordinary.stderr)["code"] != "finalization_blocked" {
					t.Fatal("expected a finalization refusal with a blocker report")
				}
				t.Setenv("ACR_STATE_HOME", badState)
				withWarning := project.run(4, finalize...)
				assertCacheNoticeOnError(t, ordinary, withWarning, badState)
			}
		})
	}
}

func assertCacheNoticeOnError(t *testing.T, ordinary, warned journeyRun, privatePath string) string {
	t.Helper()
	got := journeyEnvelope(t, warned.stderr)
	result, _ := got["result"].(map[string]any)
	notices, _ := result["notices"].([]any)
	if len(notices) != 1 {
		t.Fatalf("want one cache notice in the error envelope, got %v", got)
	}
	notice, _ := notices[0].(map[string]any)
	message, _ := notice["message"].(string)
	if notice["code"] != "package_archive_cache_unavailable" || !strings.Contains(message, "set ACR_STATE_HOME") || strings.Contains(warned.stderr, privatePath) {
		t.Fatalf("want a sanitized, actionable cache notice, got %v", notice)
	}
	want := journeyEnvelope(t, ordinary.stderr)
	delete(result, "notices")
	if len(result) == 0 && want["result"] == nil {
		delete(got, "result")
	}
	if warned.stdout != "" || !reflect.DeepEqual(got, want) {
		t.Fatalf("cache warning changed the original error output: stdout=%q envelope=%v, want %v", warned.stdout, got, want)
	}
	return message
}

func TestApplyHandlesStagingResidueAndReceiptDrift(t *testing.T) {
	project := newJourneyProject(t, newInProcessJourneyGitHub(t))
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "realize")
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
	project.run(0, "realize")
	project.assertUnchanged(before, "recovery from staging residue")
	transactionAfter, err := os.Lstat(transactionDir)
	if err != nil || !os.SameFile(transactionBefore, transactionAfter) {
		t.Fatalf("apply did not preserve the pre-existing transaction directory: %v", err)
	}
	if err := os.Remove(project.path(".agents/.acr-applied.json")); err != nil {
		t.Fatal(err)
	}
	project.run(0, "realize")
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
