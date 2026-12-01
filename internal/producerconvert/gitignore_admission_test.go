package producerconvert

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

const admittedLockRules = "!/.agents/\n/.agents/generated.txt\n!/.agents/registry.lock\n"
const foldedAgentsPaths = ":(top,icase,glob).agents/**"

func requireDistinctIgnoreSpellings(t *testing.T, root string) {
	t.Helper()
	if nativeIgnorePathExists(t, root, ".GITIGNORE") {
		t.Skip("distinct spellings require a case-sensitive filesystem")
	}
}

func TestManagedGitignorePreservesInactiveRootMetadata(t *testing.T) {
	const alias = ".GITIGNORE"
	const inactive = "# === Tessl-generated artifacts (unknown owner) ===\r\n" +
		"# Run `tessl install` and read `.tessl/plugins/upstream/orbit/skills/check/data.txt`.\r\n" +
		"/.agents/registry.lock"
	for _, mode := range []string{"false", "true", "standalone"} {
		for _, canonical := range []bool{false, true} {
			name := mode + "/alias-only"
			if canonical {
				name = mode + "/with-canonical"
			}
			t.Run(name, func(t *testing.T) {
				original := fixtureManagedGitignore + "\n" + admittedLockRules
				root, opts := gitignoreProducer(t, original)
				requireDistinctIgnoreSpellings(t, root)
				put(t, root, ".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"1.2.3","skills":["skills/check"]}`, 0o644)
				put(t, root, "skills/check/SKILL.md", "# Check\n", 0o644)
				put(t, root, "skills/check/data.txt", "synthetic data\n", 0o644)
				put(t, root, alias, inactive, 0o751)
				if !canonical {
					if err := os.Remove(filepath.Join(root, ".gitignore")); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "standalone" {
					if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", root)
				} else {
					producerGit(t, root, "config", "core.ignoreCase", mode)
				}

				before := treeAt(t, root)[alias]
				expectManagedIgnoreApplyMatchesPreview(t, root, opts)
				if after := treeAt(t, root)[alias]; !reflect.DeepEqual(before, after) || after.Mode != 0o751 {
					t.Fatalf("inactive ignore changed: %#v", after)
				}
				var rec receipt
				if err := json.Unmarshal([]byte(read(t, root, ReceiptPath)), &rec); err != nil {
					t.Fatal(err)
				}
				if src, out := rec.Source[alias], rec.Output[alias]; src.Digest != digest([]byte(inactive)) || src.Mode != 0o755 || !reflect.DeepEqual(src, out) {
					t.Fatalf("receipt did not preserve the inactive file's fingerprint: %#v, %#v", src, out)
				}
				if canonical {
					if got := read(t, root, ".gitignore"); got != retainedFixtureRules("\n")+admittedLockRules {
						t.Fatalf("canonical rules changed: %q", got)
					}
				} else {
					absent(t, root, ".gitignore")
				}
				if mode != "standalone" && producerGit(t, root, "ls-files", "--stage") != "" {
					t.Fatal("conversion changed the index")
				}
			})
		}
	}
}

func TestManagedGitignorePendingLockDiskAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, dir, extra, conflict, sensitive string
		files                                 map[string]string
	}{
		{name: "leaf", conflict: ".agents/REGISTRY.LOCK", sensitive: ".agents/REGISTRY.LOCK\x00",
			files: map[string]string{".agents/REGISTRY.LOCK": "alternate lock"}},
		{name: "parent", conflict: ".Agents/report.txt", sensitive: ".Agents/report.txt\x00",
			files: map[string]string{".Agents/report.txt": "ordinary report"}},
		{name: "empty parent", dir: ".Agents"},
		{name: "ignored descendants", sensitive: ".Agents/generated.txt\x00",
			files: map[string]string{".Agents/generated.txt": "generated data"}},
		{name: "pruned nested rules", extra: "/.agents/*\n!/.agents/registry.lock\n",
			sensitive: ".Agents/deep/.gitignore\x00.Agents/deep/report.txt\x00",
			files:     map[string]string{".Agents/deep/.gitignore": "!report.txt\n", ".Agents/deep/report.txt": "excluded data"}},
		{name: "nested precedence", extra: "/.agents/**/long-name-for-matcher.txt\n/.agents/**/.gitignore\n",
			conflict:  ".Agents/deep/long-name-for-matcher.txt",
			sensitive: ".Agents/.gitignore\x00.Agents/deep/.gitignore\x00.Agents/deep/long-name-for-matcher.txt\x00",
			files: map[string]string{".Agents/.gitignore": "/deep/long-name-for-matcher.txt\n", ".Agents/deep/.gitignore": "!/long-name-for-matcher.txt\n",
				".Agents/deep/long-name-for-matcher.txt": "admitted data"}},
		{name: "ignored alias leaf", extra: "/.agents/.gitignore\n", sensitive: ".Agents/.gitignore\x00",
			files: map[string]string{".Agents/.gitignore": "/REGISTRY.LOCK\n", ".Agents/REGISTRY.LOCK": "excluded data"}},
		{name: "admitted nested ignore file", conflict: ".Agents/.gitignore", sensitive: ".Agents/.gitignore\x00",
			files: map[string]string{".Agents/.gitignore": "# ordinary rules\n"}},
	} {
		for _, mode := range []string{"true", "false", "standalone"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				suffix := admittedLockRules + tc.extra + "/outside/*\n!/outside/keep.txt\n"
				root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n"+suffix)
				requireDistinctIgnoreSpellings(t, root)
				for name, body := range tc.files {
					put(t, root, name, body, 0o640)
				}
				if tc.dir != "" {
					if err := os.Mkdir(filepath.Join(root, tc.dir), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				put(t, root, ".agents/generated.txt", "generated data", 0o644)
				put(t, root, "outside/no.txt", "excluded data", 0o644)
				put(t, root, "outside/keep.txt", "retained data\r\n", 0o751)
				absent(t, root, agentsLockFile)
				pathBefore := os.Getenv("PATH")
				if mode == "standalone" {
					if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", root)
				} else {
					producerGit(t, root, "config", "core.ignoreCase", mode)
				}

				blocked := mode != "false" && tc.conflict != ""
				if blocked {
					expectManagedIgnoreRefusal(t, root, opts, tc.conflict, "reconcile the path spelling")
				} else {
					expectManagedIgnoreApplyMatchesPreview(t, root, opts)
					if got := read(t, root, ".gitignore"); got != retainedFixtureRules("\n")+suffix {
						t.Fatalf("already admitted lock received a rule change: %q", got)
					}
				}
				for name, body := range tc.files {
					if read(t, root, name) != body {
						t.Fatalf("conversion changed %s", name)
					}
				}
				if keep := treeAt(t, root)["outside/keep.txt"]; keep.Mode != 0o751 || string(keep.Content) != "retained data\r\n" {
					t.Fatalf("conversion changed the unrelated file: %#v", keep)
				}
				absent(t, root, agentsLockFile)
				folds := []string{mode}
				if mode == "standalone" {
					absent(t, root, ".git")
					t.Setenv("PATH", pathBefore)
					producerGit(t, root, "init", "-q", "--template=")
					folds = []string{"false", "true"}
				}
				if got := producerGit(t, root, "ls-files", "--stage", "-z"); got != "" {
					t.Fatalf("conversion changed the index: %q", got)
				}
				put(t, root, agentsLockFile, "synthetic lock", 0o644)
				for _, fold := range folds {
					producerGit(t, root, "config", "core.ignoreCase", fold)
					if fold == "true" && tc.conflict == ".agents/REGISTRY.LOCK" {
						cmd := exec.Command("git", "add", "--all")
						cmd.Dir = root
						output, err := cmd.CombinedOutput()
						var exit *exec.ExitError
						if !errors.As(err, &exit) || exit.ExitCode() != 128 || !strings.Contains(string(output), "file alias") ||
							producerGit(t, root, "ls-files", "--stage", "-z") != "" {
							t.Fatalf("expected ordinary Git to reject the alias without staging files: %s, %v", output, err)
						}
						continue
					}
					want := agentsLockFile + "\x00"
					if fold == "false" {
						want = tc.sensitive + want
					} else if tc.conflict != "" {
						names := []string{tc.conflict, ".Agents/registry.lock"}
						slices.Sort(names)
						want = strings.Join(names, "\x00") + "\x00"
					}
					want += "outside/keep.txt\x00"
					producerGit(t, root, "add", "--all")
					if got := producerGit(t, root, "ls-files", "-z", "--", foldedAgentsPaths, "outside"); got != want {
						t.Fatalf("ordinary staging with core.ignoreCase=%s: got %q, want %q", fold, got, want)
					}
					producerGit(t, root, "read-tree", "--empty")
				}
			})
		}
	}
}

func TestManagedGitignorePendingLockIndexAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, tracked, alias, conflict, want string
		deleted                              bool
	}{
		{"retained canonical parent", ".agents/anchor.txt", ".Agents/report.txt", "",
			".agents/anchor.txt\x00.agents/registry.lock\x00.agents/report.txt\x00", false},
		{"deleted canonical parent", ".agents/anchor.txt", ".Agents/report.txt", ".Agents/report.txt",
			".Agents/registry.lock\x00.Agents/report.txt\x00", true},
		{"retained parent with folded leaf", ".agents/anchor.txt", ".agents/REGISTRY.LOCK", ".agents/REGISTRY.LOCK", "", false},
		{"canonical indexed lock with folded leaf", agentsLockFile, ".agents/REGISTRY.LOCK", "",
			".agents/registry.lock\x00", true},
		{"canonical indexed lock with alias parent", agentsLockFile, ".Agents/report.txt", "",
			".agents/registry.lock\x00.agents/report.txt\x00", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n"+admittedLockRules)
			requireDistinctIgnoreSpellings(t, root)
			put(t, root, tc.tracked, "synthetic tracked file", 0o644)
			producerGit(t, root, "add", "--", tc.tracked)
			if tc.deleted {
				if err := os.Remove(filepath.Join(root, tc.tracked)); err != nil {
					t.Fatal(err)
				}
			}
			put(t, root, tc.alias, "synthetic alternate path", 0o644)
			producerGit(t, root, "config", "core.ignoreCase", "true")
			index := read(t, root, ".git/index")
			absent(t, root, agentsLockFile)
			if tc.conflict != "" {
				expectManagedIgnoreRefusal(t, root, opts, tc.conflict, "reconcile the path spelling")
			} else {
				expectManagedIgnoreApplyMatchesPreview(t, root, opts)
			}
			if read(t, root, ".git/index") != index {
				t.Fatal("conversion changed the index")
			}
			put(t, root, agentsLockFile, "synthetic installed lock", 0o644)
			if tc.want == "" {
				cmd := exec.Command("git", "add", "--all")
				cmd.Dir = root
				output, err := cmd.CombinedOutput()
				if err == nil || !strings.Contains(string(output), "file alias") || read(t, root, ".git/index") != index {
					t.Fatalf("expected ordinary Git to reject the alias without changing the index: %s, %v", output, err)
				}
				return
			}
			producerGit(t, root, "add", "--all")
			if got := producerGit(t, root, "ls-files", "-z", "--", foldedAgentsPaths); got != tc.want {
				t.Fatalf("ordinary staging: got %q, want %q", got, tc.want)
			}
			if tc.conflict == "" && producerGit(t, root, "show", ":"+agentsLockFile) != "synthetic installed lock" {
				t.Fatal("Git did not stage the materialized lock bytes")
			}
		})
	}
}

func TestManagedGitignorePendingLockGitlinkAdmission(t *testing.T) {
	t.Setenv("GIT_AUTHOR_DATE", "2000-01-01T00:00:00Z")
	t.Setenv("GIT_COMMITTER_DATE", "2000-01-01T00:00:00Z")
	for _, tc := range []struct {
		name, path, ignore, want string
		tail                     bool
	}{
		{"parent", ".Agents/embedded", "", ".Agents/embedded\x00.Agents/registry.lock\x00", false},
		{"ignored parent", ".Agents/embedded", "/.agents/embedded/\n", agentsLockFile + "\x00", false},
		{"leaf", ".agents/REGISTRY.LOCK", "", "", false},
		{"ignored leaf", ".agents/REGISTRY.LOCK", "/.agents/registry.lock/\n", agentsLockFile + "\x00", false},
		{"leaf with tail", ".agents/REGISTRY.LOCK", "/.agents/registry.lock\n!/.agents/registry.lock/\n", "", true},
	} {
		for _, mode := range []string{"git", "standalone"} {
			t.Run(tc.name+"/"+mode, func(t *testing.T) {
				root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n"+admittedLockRules+tc.ignore)
				requireDistinctIgnoreSpellings(t, root)
				nested := filepath.Join(root, tc.path)
				producerGit(t, root, "init", "-q", "--template=", nested)
				producerGit(t, nested, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
					"-c", "maintenance.auto=false", "commit", "-q", "--allow-empty", "-m", "Fixture root")
				pathBefore := os.Getenv("PATH")
				reason := "reconcile the path spelling"
				if mode == "standalone" {
					if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", root)
					if !tc.tail {
						reason = "embedded Git metadata makes the staging spelling uncertain"
					}
				} else {
					producerGit(t, root, "config", "core.ignoreCase", "true")
				}
				absent(t, root, agentsLockFile)
				if tc.ignore == "" || tc.tail {
					expectManagedIgnoreRefusal(t, root, opts, tc.path, reason)
				} else {
					expectManagedIgnoreApplyMatchesPreview(t, root, opts)
				}
				if mode == "standalone" {
					t.Setenv("PATH", pathBefore)
					producerGit(t, root, "init", "-q", "--template=")
					producerGit(t, root, "config", "core.ignoreCase", "true")
				}
				if tc.tail {
					// The lock exception would admit both candidates without
					// changing the already-admitted directory decision.
					put(t, root, ".gitignore", retainedFixtureRules("\n")+admittedLockRules+tc.ignore+"!/.agents/registry.lock\n", 0o640)
				}
				put(t, root, agentsLockFile, "synthetic lock", 0o644)
				if tc.want == "" {
					cmd := exec.Command("git", "add", "--all")
					cmd.Dir = root
					output, err := cmd.CombinedOutput()
					if err == nil || !strings.Contains(string(output), "file alias") {
						t.Fatalf("expected ordinary Git to reject the Git link alias: %s, %v", output, err)
					}
				} else {
					producerGit(t, root, "add", "--all")
					if got := producerGit(t, root, "ls-files", "-z", "--", foldedAgentsPaths); got != tc.want {
						t.Fatalf("ordinary staging: got %q, want %q", got, tc.want)
					}
				}
			})
		}
	}
}

func TestManagedGitignoreCanonicalEmbeddedGitlink(t *testing.T) {
	for _, mode := range []string{"false", "true", "standalone"} {
		for _, tail := range []string{"needs exception", "already admitted"} {
			t.Run(mode+"/"+tail, func(t *testing.T) {
				ignore := fixtureManagedGitignore + "\n"
				if tail == "already admitted" {
					ignore += admittedLockRules
				}
				root, opts := gitignoreProducer(t, ignore)
				nested := filepath.Join(root, agentsDir)
				producerGit(t, root, "init", "-q", "--template=", nested)
				producerGit(t, nested, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
					"commit", "-q", "--allow-empty", "-m", "Fixture root")
				put(t, root, "outside/keep.txt", "untouched data", 0o751)
				head := read(t, nested, ".git/HEAD")
				var index string
				if mode == "standalone" {
					if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", root)
				} else {
					producerGit(t, root, "config", "core.ignoreCase", mode)
					producerGit(t, root, "add", "--", "outside/keep.txt")
					index = read(t, root, ".git/index")
				}

				expectManagedIgnoreRefusal(t, root, opts, agentsDir, "ordinary project directory")
				absent(t, root, agentsLockFile)
				if read(t, nested, ".git/HEAD") != head || (mode != "standalone" && read(t, root, ".git/index") != index) {
					t.Fatal("refusal changed Git metadata or the staged sentinel")
				}
			})
		}
	}
}

func indexAgentsGitlink(t *testing.T, root, parent, stage string) string {
	t.Helper()
	t.Setenv("GIT_AUTHOR_DATE", "2000-01-01T00:00:00Z")
	t.Setenv("GIT_COMMITTER_DATE", "2000-01-01T00:00:00Z")
	tree := strings.TrimSpace(producerGit(t, root, "write-tree"))
	commit := strings.TrimSpace(producerGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid",
		"commit-tree", tree, "-m", "Fixture root"))
	row := "160000 " + commit + " " + stage + "\t" + parent + "\n"
	cmd := exec.Command("git", "update-index", "--index-info")
	cmd.Dir = root
	cmd.Stdin = strings.NewReader(row)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("index fixture gitlink: %v\n%s", err, output)
	}
	return row
}

func TestManagedGitignoreCanonicalIndexedGitlink(t *testing.T) {
	for _, mode := range []string{"false", "true"} {
		for _, tc := range []struct {
			name, stage string
			onDisk      bool
		}{
			{"missing parent", "0", false},
			{"ordinary directory over gitlink", "0", true},
			{"unmerged gitlink", "2", false},
			{"ordinary directory control", "", true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				ignore := fixtureManagedGitignore + "\n/scratch/*\n!/scratch/keep.txt\n"
				if tc.onDisk && tc.stage != "" {
					ignore += admittedLockRules
				}
				root, opts := gitignoreProducer(t, ignore)
				producerGit(t, root, "config", "core.ignoreCase", mode)
				put(t, root, "scratch/keep.txt", "staged data", 0o751)
				put(t, root, "scratch/drop.txt", "ignored data", 0o640)
				producerGit(t, root, "add", "--", "scratch/keep.txt")
				if tc.onDisk {
					if err := os.Mkdir(filepath.Join(root, agentsDir), 0o755); err != nil {
						t.Fatal(err)
					}
				} else {
					absent(t, root, agentsDir)
				}
				var want string
				if tc.stage != "" {
					want = indexAgentsGitlink(t, root, agentsDir, tc.stage)
				}
				index := read(t, root, ".git/index")
				if tc.stage == "" {
					expectManagedIgnoreApplyMatchesPreview(t, root, opts)
				} else {
					expectManagedIgnoreRefusal(t, root, opts, agentsDir, "reconcile its outer Git index entry")
				}
				if got := read(t, root, ".git/index"); got != index {
					t.Fatal("conversion changed the index")
				}
				if tc.stage == "2" {
					return
				}
				if tc.stage == "0" && !tc.onDisk {
					// Simulate the proposed admitted lock without changing the
					// converter refusal or using force-add.
					put(t, root, ".gitignore", ignore+admittedLockRules, 0o640)
				}
				put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
				if tc.stage == "" {
					blob := strings.TrimSpace(producerGit(t, root, "hash-object", agentsLockFile))
					want = "100644 " + blob + " 0\t" + agentsLockFile + "\n"
				}
				producerGit(t, root, "add", "--all")
				if got := producerGit(t, root, "ls-files", "--stage", "--", agentsDir); got != want {
					t.Fatalf("ordinary staging: got %q, want %q", got, want)
				}
				if got := producerGit(t, root, "ls-files", "--", "scratch"); got != "scratch/keep.txt\n" {
					t.Fatalf("unrelated staging changed: %q", got)
				}
			})
		}
	}
}

func TestManagedGitignoreFoldedIndexedGitlink(t *testing.T) {
	for _, mode := range []string{"false", "true"} {
		for _, tc := range []struct{ name, rules string }{
			{"needs exception", ""},
			{"already admitted", admittedLockRules},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n"+tc.rules)
				producerGit(t, root, "config", "core.ignoreCase", mode)
				put(t, root, "outside/keep.txt", "staged data", 0o644)
				producerGit(t, root, "add", "--", "outside/keep.txt")
				indexAgentsGitlink(t, root, ".Agents", "0")
				absent(t, root, agentsDir)
				absent(t, root, ".Agents")
				sentinel := producerGit(t, root, "ls-files", "--stage", "--", "outside/keep.txt")
				index := read(t, root, ".git/index")
				if mode == "true" {
					expectManagedIgnoreRefusal(t, root, opts, agentsDir, "reconcile its outer Git index entry")
					absent(t, root, agentsDir)
					absent(t, root, ".Agents")
				} else {
					expectManagedIgnoreApplyMatchesPreview(t, root, opts)
				}
				if got := read(t, root, ".git/index"); got != index {
					t.Fatal("conversion changed the index")
				}
				if mode == "true" {
					return
				}

				put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
				blob := strings.TrimSpace(producerGit(t, root, "hash-object", agentsLockFile))
				want := "100644 " + blob + " 0\t" + agentsLockFile + "\n"
				producerGit(t, root, "add", "--all")
				if got := producerGit(t, root, "ls-files", "--stage", "--", foldedAgentsPaths); got != want {
					t.Fatalf("ordinary staging: got %q, want %q", got, want)
				}
				if got := producerGit(t, root, "ls-files", "--stage", "--", "outside/keep.txt"); got != sentinel {
					t.Fatalf("unrelated staging: got %q, want %q", got, sentinel)
				}
			})
		}
	}
}

func TestManagedGitignoreRevalidatesIndexedGitlink(t *testing.T) {
	for _, tc := range []struct{ parent, phase string }{
		{agentsDir, "validate"},
		{agentsDir, "commit"},
		{".Agents", "validate"},
		{".Agents", "commit"},
	} {
		t.Run(tc.parent+"/"+tc.phase, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			producerGit(t, root, "config", "core.ignoreCase", "true")
			put(t, root, "outside/keep.txt", "staged data", 0o751)
			producerGit(t, root, "add", "--", "outside/keep.txt")
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			before := treeAt(t, root)
			var index string
			report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == tc.phase {
					indexAgentsGitlink(t, root, tc.parent, "0")
					index = read(t, root, ".git/index")
				}
				return nil
			}})
			var refusal *Error
			if report.Wrote || !errors.As(err, &refusal) || refusal.Code != "source_changed" ||
				refusal.Path != agentsDir || !strings.Contains(refusal.Reason, "ordinary project directory") {
				t.Fatalf("wanted refusal for late gitlink: wrote=%t err=%v", report.Wrote, err)
			}
			if !matches(before, treeAt(t, root)) || read(t, root, ".git/index") != index {
				t.Fatal("failed apply did not preserve source bytes, modes and the fixture's index")
			}
			absent(t, root, agentsDir)
			absent(t, root, tc.parent)
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
		})
	}
}

func TestManagedGitignoreRevalidatesPendingLockAdmission(t *testing.T) {
	const alias = ".agents/REGISTRY.LOCK"
	for _, mode := range []string{"git", "standalone"} {
		for _, phase := range []string{"validate", "commit"} {
			t.Run(mode+"/"+phase, func(t *testing.T) {
				root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n"+admittedLockRules)
				requireDistinctIgnoreSpellings(t, root)
				put(t, root, "outside/keep.txt", "untouched data", 0o751)
				var index string
				if mode == "standalone" {
					if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
						t.Fatal(err)
					}
					t.Setenv("PATH", root)
				} else {
					producerGit(t, root, "config", "core.ignoreCase", "true")
					producerGit(t, root, "add", "--", "outside/keep.txt")
					index = read(t, root, ".git/index")
				}
				plan, err := Prepare(opts)
				if err != nil {
					t.Fatal(err)
				}
				before := treeAt(t, root)
				report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
					if at == phase {
						put(t, root, alias, "late folded alias", 0o640)
					}
					return nil
				}})
				var refusal *Error
				if report.Wrote || !errors.As(err, &refusal) || refusal.Code != "source_changed" ||
					refusal.Path != alias || !strings.Contains(refusal.Reason, "reconcile the path spelling") {
					t.Fatalf("wanted refusal for late alias: wrote=%t err=%v", report.Wrote, err)
				}
				if read(t, root, alias) != "late folded alias" || !matches(before, treeAt(t, root)) {
					t.Fatal("failed apply did not preserve the before-image and new alias")
				}
				absent(t, root, ReceiptPath)
				absent(t, root, transactionPath)
				if mode == "git" && read(t, root, ".git/index") != index {
					t.Fatal("failed apply changed the index")
				}
			})
		}
	}
}

func TestManagedGitignoreNestedRecoveryWithFoldedIndexedGitlink(t *testing.T) {
	const nested = "# Nested fixture\n/registry.lock\n!/REGISTRY.LOCK\n/cache-output\n"
	const lock = "synthetic lock\n"
	const sentinelPath = "outside/keep.txt"
	for _, name := range []string{"folded control", "indexed gitlink"} {
		t.Run(name, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n"+admittedLockRules)
			producerGit(t, root, "config", "core.ignoreCase", "false")
			put(t, root, agentsIgnoreFile, nested, 0o640)
			checkNested := func(want string) {
				t.Helper()
				if got := read(t, root, agentsIgnoreFile); got != want {
					t.Fatalf("nested ignore contents: got %q, want %q", got, want)
				}
				if info, err := os.Stat(filepath.Join(root, agentsIgnoreFile)); err != nil || info.Mode().Perm() != 0o640 {
					t.Fatalf("nested ignore mode changed: %v, %v", info, err)
				}
			}
			put(t, root, ".agents/cache-output", "synthetic generated\n", 0o644)
			put(t, root, sentinelPath, "staged data\n", 0o644)
			producerGit(t, root, "add", "--", sentinelPath)
			sentinel := producerGit(t, root, "ls-files", "--stage", "--", sentinelPath)
			withGitlink := name == "indexed gitlink"
			if withGitlink {
				indexAgentsGitlink(t, root, ".Agents", "0")
			}
			index, sensitiveConfig := read(t, root, ".git/index"), read(t, root, ".git/config")
			expectGitIgnore(t, root, agentsLockFile, true)
			blocker := expectManagedIgnoreRefusal(t, root, opts, agentsIgnoreFile, "line 2 excludes .agents/registry.lock with effective core.ignoreCase=false")
			if !strings.Contains(blocker.Reason, "rerun the dry-run") || strings.Contains(blocker.Reason, "core.ignoreCase=true") {
				t.Fatalf("nested winner must direct recovery to the nested source: %v", blocker)
			}
			checkNested(nested)
			if read(t, root, ".git/index") != index || read(t, root, ".git/config") != sensitiveConfig {
				t.Fatal("nested refusal changed the fixture's index or config")
			}

			producerGit(t, root, "config", "core.ignoreCase", "true")
			wantNested := nested
			if withGitlink {
				foldedConfig := read(t, root, ".git/config")
				expectManagedIgnoreRefusal(t, root, opts, agentsDir, "reconcile its outer Git index entry")
				checkNested(nested)
				if read(t, root, ".git/index") != index || read(t, root, ".git/config") != foldedConfig {
					t.Fatal("gitlink refusal changed the fixture's index or config")
				}
				producerGit(t, root, "config", "core.ignoreCase", "false")
				wantNested = strings.Replace(nested, "/registry.lock\n", "!/registry.lock\n", 1)
				put(t, root, agentsIgnoreFile, wantNested, 0o640)
			}
			expectGitIgnore(t, root, agentsLockFile, false)
			config := read(t, root, ".git/config")
			expectManagedIgnoreApplyMatchesPreview(t, root, opts)
			checkNested(wantNested)
			if read(t, root, ".git/index") != index || read(t, root, ".git/config") != config {
				t.Fatal("conversion changed the fixture's index or config")
			}
			absent(t, root, agentsLockFile)
			put(t, root, agentsLockFile, lock, 0o644)
			blob := strings.TrimSpace(producerGit(t, root, "hash-object", agentsLockFile))
			producerGit(t, root, "add", "--all")
			want := "100644 " + blob + " 0\t" + agentsLockFile + "\n"
			if got := producerGit(t, root, "ls-files", "--stage", "--", agentsLockFile); got != want {
				t.Fatalf("first ordinary staging of lock: got %q, want %q", got, want)
			}
			if got := producerGit(t, root, "cat-file", "blob", ":"+agentsLockFile); got != lock {
				t.Fatalf("staged lock bytes: got %q, want %q", got, lock)
			}
			expectGitIgnore(t, root, ".agents/cache-output", true)
			if got := producerGit(t, root, "ls-files", "--stage", "--", sentinelPath); got != sentinel {
				t.Fatalf("unrelated staging: got %q, want %q", got, sentinel)
			}
		})
	}
}
