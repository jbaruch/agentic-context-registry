package producerconvert

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// A synthetic producer with the block emitted by Coding Policy's tessl-hygiene.sh.
//
//go:embed testdata/managed-gitignore
var managedGitignoreFixture string

var fixtureManagedGitignore = strings.TrimSuffix(managedGitignoreFixture, "\n")

// The full .gitignore from frequent-flyer-advocate at 142babbb1e2bebc798eb42128ac2466f21b5131d.
//
//go:embed testdata/historical-ffa-gitignore
var historicalFFAGitignoreFixture string

func gitignoreProducer(t *testing.T, ignore string) (string, Options) {
	t.Helper()
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "xdg"))
	producerGit(t, root, "init", "-q", "--template=")
	put(t, root, ".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"1.2.3","rules":["rules/guide.md"]}`, 0o644)
	put(t, root, "rules/guide.md", "---\nalwaysApply: true\n---\n# Guide\n", 0o644)
	put(t, root, ".gitignore", ignore, 0o640)
	return root, Options{PackageRoot: root, Repository: "https://github.com/destination/nebula"}
}

func producerGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = root
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return string(output)
}

func expectGitIgnore(t *testing.T, root, path string, ignored bool) {
	t.Helper()
	cmd := exec.Command("git", "-c", "core.excludesFile="+os.DevNull, "check-ignore", "-q", "--", path)
	cmd.Dir = root
	err := cmd.Run()
	var exit *exec.ExitError
	if (ignored && err != nil) || (!ignored && (!errors.As(err, &exit) || exit.ExitCode() != 1)) {
		t.Errorf("git check-ignore %s: want ignored=%t, got %v", path, ignored, err)
	}
}

func TestCleanConversionManagedGitignore(t *testing.T) {
	const beforeBlock = "# Local `tessl install` history\n/fixtures/tessl.json\n/cache/*\n!/.claude/settings.json\n!*.json\n!/.agents/vendor/\n"
	const afterBlock = "\n!/cache/keep.txt\n!/.codex/config.toml\n!/nested/.agents/cache/\n!/.agents/cache/generated.txt\n**/.DS_Store\n**/node_modules/\n/.agents/**/extra.txt\n/private/*.local"
	for _, nl := range []string{"\n", "\r\n"} {
		name := "LF"
		if nl == "\r\n" {
			name = "CRLF"
		}
		t.Run(name, func(t *testing.T) {
			prefix := strings.ReplaceAll(beforeBlock, "\n", nl)
			suffix := strings.ReplaceAll(afterBlock, "\n", nl)
			original := prefix + strings.ReplaceAll(fixtureManagedGitignore, "\n", nl) + suffix
			root, opts := gitignoreProducer(t, original)
			put(t, root, ".agents/registry.lock", "synthetic lock\n", 0o644)
			put(t, root, ".agents/.acr-applied.json", "{}\n", 0o644)
			put(t, root, ".agents/vendor/kept.txt", "synthetic\n", 0o644)
			put(t, root, ".agents/cache/.gitignore", "!generated.txt\n", 0o644)
			put(t, root, "nested/.DS_Store", "synthetic\n", 0o644)
			put(t, root, "nested/node_modules/output.txt", "synthetic\n", 0o644)
			ignored := map[string]bool{
				".agents/.acr-applied.json": true, ".agents/vendor/kept.txt": true,
				".agents/cache/generated.txt": true, "nested/.agents/cache/file.txt": true,
				".tessl/cache/file.txt": true, ".mcp.json": true, ".claude/settings.json": true,
				".codex/config.toml": false, ".codex/skills/.gitignore": true,
				".github/hooks/tessl.json": true, ".github/hooks/custom.json": false,
				"fixtures/tessl.json": false, "cache/keep.txt": false, "cache/drop.txt": true,
				"private/settings.local": true, "agent-plugin.yaml": false,
				"nested/.DS_Store": true, "nested/node_modules/output.txt": true, ".agents/extra.txt": true,
			}
			expectGitIgnore(t, root, ".agents/registry.lock", true)
			for name, want := range ignored {
				expectGitIgnore(t, root, name, want)
			}
			opts.DryRun = true
			preview, err := Convert(opts)
			if err != nil || preview.Wrote || !preview.DryRun {
				t.Fatalf("preview: wrote=%t dryRun=%t blockers=%v err=%v", preview.Wrote, preview.DryRun, preview.Blockers, err)
			}
			if got := read(t, root, ".gitignore"); got != original {
				t.Fatal("dry-run changed .gitignore")
			}
			absent(t, root, "agent-plugin.yaml")
			absent(t, root, ReceiptPath)
			opts.DryRun = false
			applied, err := Convert(opts)
			if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
				t.Fatalf("apply did not match dry-run: wrote=%t blockers=%v err=%v", applied.Wrote, applied.Blockers, err)
			}
			desired := read(t, root, ".gitignore")
			if !strings.HasPrefix(desired, prefix) || !strings.Contains(desired, strings.TrimPrefix(suffix, nl)) || strings.Contains(desired, "Tessl-generated artifacts") {
				t.Fatalf("unexpected .gitignore after conversion:\n%s", desired)
			}
			found := false
			for _, c := range applied.Changes {
				if c.Path == ".gitignore" {
					found = c.Operation == "modify" && c.Before == original && c.After == desired && c.BeforeMode == 0o640 && c.AfterMode == 0o640
				}
			}
			info, err := os.Stat(filepath.Join(root, ".gitignore"))
			if err != nil {
				t.Fatal(err)
			}
			if !found || info.Mode().Perm() != 0o640 {
				t.Fatal(".gitignore delta or on-disk permissions did not match the plan")
			}
			expectGitIgnore(t, root, ".agents/registry.lock", false)
			for name, want := range ignored {
				expectGitIgnore(t, root, name, want)
			}
			producerGit(t, root, "add", "--all")
			if tracked := producerGit(t, root, "ls-files", "--", ".agents", "nested"); tracked != ".agents/registry.lock\n" {
				t.Fatalf("git add should track the lock and not generated or recursively ignored output, got %q", tracked)
			}
			if rerun, err := Convert(opts); err != nil || !rerun.Current || rerun.Wrote || len(rerun.Changes) != 0 {
				t.Fatalf("rerun: current=%t wrote=%t changes=%d err=%v", rerun.Current, rerun.Wrote, len(rerun.Changes), err)
			}
		})
	}
}

func TestCleanConversionHistoricalFFAGitignore(t *testing.T) {
	const python = "# Python\n__pycache__/\n*.py[cod]\n"
	const local = "# Local output\n/cache/*\n!/cache/keep.txt\n"
	for name, suffix := range map[string]string{"original": "", "with local rules": local} {
		t.Run(name, func(t *testing.T) {
			original := historicalFFAGitignoreFixture + suffix
			root, opts := gitignoreProducer(t, original)
			put(t, root, ".agents/registry.lock", "synthetic lock\n", 0o644)
			put(t, root, ".agents/.acr-applied.json", "{}\n", 0o644)
			expectGitIgnore(t, root, ".agents/registry.lock", true)

			opts.DryRun = true
			preview, err := Convert(opts)
			if err != nil || preview.Wrote || !preview.DryRun {
				t.Fatalf("preview: wrote=%t dryRun=%t blockers=%v err=%v", preview.Wrote, preview.DryRun, preview.Blockers, err)
			}
			if got := read(t, root, ".gitignore"); got != original {
				t.Fatal("dry-run changed .gitignore")
			}
			opts.DryRun = false
			applied, err := Convert(opts)
			if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
				t.Fatalf("apply did not match dry-run: wrote=%t blockers=%v err=%v", applied.Wrote, applied.Blockers, err)
			}

			var exclusions strings.Builder
			for line := range strings.SplitAfterSeq(strings.TrimPrefix(historicalFFAGitignoreFixture, python), "\n") {
				if !strings.HasPrefix(line, "#") {
					exclusions.WriteString(line)
				}
			}
			const lockException = "!/.agents/\n/.agents/*\n!/.agents/registry.lock\n/.agents/registry.lock/\n"
			want := python + exclusions.String() + suffix + lockException
			if got := read(t, root, ".gitignore"); got != want {
				t.Fatalf("rewritten .gitignore = %q, want %q", got, want)
			}
			expectGitIgnore(t, root, ".agents/registry.lock", false)
			expectGitIgnore(t, root, ".agents/.acr-applied.json", true)
			expectGitIgnore(t, root, "nested/__pycache__/example.pyc", true)
			expectGitIgnore(t, root, ".github/hooks/tessl.json", true)
			producerGit(t, root, "add", "--all")
			if tracked := producerGit(t, root, "ls-files", "--", ".agents"); tracked != ".agents/registry.lock\n" {
				t.Fatalf("git add should track only the lock in .agents, got %q", tracked)
			}
		})
	}
}

func TestManagedGitignoreJSONPreviewMatchesAppliedBytes(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, legacyPrefix string
	}{
		{"UTF-8", "/legacy-\uFFFD*\n", "/legacy-\uFFFD*\n"},
		{"non-UTF-8", "/legacy-\xe9*\n", "/legacy-\uFFFD*\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := tc.prefix + fixtureManagedGitignore + "\n"
			root, opts := gitignoreProducer(t, original)
			opts.DryRun = true
			preview, err := Convert(opts)
			if err != nil || preview.Wrote || !preview.DryRun || read(t, root, ".gitignore") != original {
				t.Fatalf("preview: wrote=%t dryRun=%t err=%v", preview.Wrote, preview.DryRun, err)
			}
			absent(t, root, transactionPath)
			opts.DryRun = false
			applied, err := Convert(opts)
			if err != nil || !applied.Wrote {
				t.Fatalf("apply: wrote=%t err=%v", applied.Wrote, err)
			}
			after := read(t, root, ".gitignore")
			if !strings.HasPrefix(after, tc.prefix) {
				t.Fatal("apply changed the unrelated byte pattern")
			}
			for _, run := range []struct {
				name   string
				report Report
			}{{"preview", preview}, {"apply", applied}} {
				t.Run(run.name, func(t *testing.T) {
					blob, err := json.Marshal(run.report)
					if err != nil {
						t.Fatal(err)
					}
					var wire struct {
						ReportVersion int               `json:"reportVersion"`
						Changes       []json.RawMessage `json:"changes"`
					}
					if err := json.Unmarshal(blob, &wire); err != nil {
						t.Fatal(err)
					}
					if wire.ReportVersion != 1 {
						t.Fatalf("reportVersion = %d, want 1", wire.ReportVersion)
					}
					for _, raw := range wire.Changes {
						var legacy legacyChangeJSON
						if err := json.Unmarshal(raw, &legacy); err != nil {
							t.Fatal(err)
						}
						if legacy.Path != ".gitignore" {
							continue
						}
						if !strings.Contains(legacy.Diff, tc.legacyPrefix) {
							t.Fatalf("diff does not display the unrelated pattern %q", tc.legacyPrefix)
						}
						checkChangeJSONImages(t, raw, legacy, original, after,
							tc.legacyPrefix+strings.TrimPrefix(original, tc.prefix),
							tc.legacyPrefix+strings.TrimPrefix(after, tc.prefix))
						return
					}
					t.Fatal("JSON report omitted the .gitignore change")
				})
			}
		})
	}
}

func TestChangeJSONCreateAndRemove(t *testing.T) {
	const invalid = "/legacy-\xe9*\n"
	const legacyText = "/legacy-\uFFFD*\n"
	for _, tc := range []struct {
		operation, before, after, beforeText, afterText string
	}{
		{"create", "", invalid, "", legacyText},
		{"remove", invalid, "", legacyText, ""},
	} {
		t.Run(tc.operation, func(t *testing.T) {
			change := Change{Path: ".gitignore", Operation: tc.operation, Before: tc.before, After: tc.after}
			raw, err := json.Marshal(change)
			if err != nil {
				t.Fatal(err)
			}
			var legacy legacyChangeJSON
			if err := json.Unmarshal(raw, &legacy); err != nil {
				t.Fatal(err)
			}
			checkChangeJSONImages(t, raw, legacy, tc.before, tc.after, tc.beforeText, tc.afterText)
		})
	}
}

// legacyChangeJSON sees only v1 fields. Pointers distinguish non-null strings
// (including empty strings) from absent or null images.
type legacyChangeJSON struct {
	Path   string  `json:"path"`
	Before *string `json:"before"`
	After  *string `json:"after"`
	Diff   string  `json:"diff"`
}

func checkChangeJSONImages(t *testing.T, raw json.RawMessage, legacy legacyChangeJSON, before, after, beforeText, afterText string) {
	t.Helper()
	var exact map[string]json.RawMessage
	if err := json.Unmarshal(raw, &exact); err != nil {
		t.Fatal(err)
	}
	for _, image := range []struct {
		field     string
		text      *string
		wantBytes string
		wantText  string
	}{
		{"before", legacy.Before, before, beforeText},
		{"after", legacy.After, after, afterText},
	} {
		if image.text == nil {
			t.Fatalf("%s is missing or null", image.field)
		}
		if *image.text != image.wantText {
			t.Fatalf("%s = %q, want %q", image.field, *image.text, image.wantText)
		}
		field := image.field + "Base64"
		if image.wantText == image.wantBytes {
			if _, ok := exact[field]; ok {
				t.Fatalf("%s should be absent for exact UTF-8 text", field)
			}
			continue
		}
		var encoded string
		if err := json.Unmarshal(exact[field], &encoded); err != nil {
			t.Fatalf("%s must be a base64 string: %v", field, err)
		}
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || string(decoded) != image.wantBytes {
			t.Fatalf("%s decoded to %q, want %q (err: %v)", field, decoded, image.wantBytes, err)
		}
	}
}

func TestCleanConversionCaseAliasedGitignore(t *testing.T) {
	const alias = ".GITIGNORE"
	original := fixtureManagedGitignore + "\n"
	for _, phase := range []string{"stable", "validate", "commit"} {
		t.Run(phase, func(t *testing.T) {
			root, opts := gitignoreProducer(t, original)
			if err := os.Remove(filepath.Join(root, ".gitignore")); err != nil {
				t.Fatal(err)
			}
			put(t, root, alias, original, 0o640)
			if _, err := os.Lstat(filepath.Join(root, ".gitignore")); errors.Is(err, os.ErrNotExist) {
				t.Skip("Git requires a case-folding filesystem to open this alias")
			} else if err != nil {
				t.Fatal(err)
			}
			producerGit(t, root, "config", "core.ignoreCase", "true")
			producerGit(t, root, "add", "--", alias)
			put(t, root, agentsLockFile, "synthetic lock\n", 0o644)
			const generated = ".agents/cache/generated.txt"
			put(t, root, generated, "synthetic cache\n", 0o644)
			expectGitIgnore(t, root, agentsLockFile, true)
			expectGitIgnore(t, root, generated, true)
			opts.DryRun = true
			before := treeAt(t, root)
			index := producerGit(t, root, "ls-files", "--stage")
			preview, err := Convert(opts)
			if err != nil || preview.Wrote || !preview.DryRun || !matches(before, treeAt(t, root)) || index != producerGit(t, root, "ls-files", "--stage") {
				t.Fatalf("preview should report changes without modifying the checkout or index: wrote=%t blockers=%v err=%v", preview.Wrote, preview.Blockers, err)
			}
			opts.DryRun = false
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			applied, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == phase {
					put(t, root, agentsIgnoreFile, "!cache/\n", 0o644)
				}
				return nil
			}})
			if phase != "stable" {
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != agentsIgnoreFile || applied.Wrote || read(t, root, alias) != original {
					t.Fatalf("apply should refuse a new nested ignore and preserve the alias: wrote=%t err=%v", applied.Wrote, err)
				}
				absent(t, root, "agent-plugin.yaml")
				absent(t, root, ReceiptPath)
				absent(t, root, transactionPath)
				expectGitIgnore(t, root, agentsLockFile, true)
				expectGitIgnore(t, root, generated, true)
				return
			}
			if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
				t.Fatalf("apply did not match the preview: wrote=%t err=%v", applied.Wrote, err)
			}
			if _, ok := treeAt(t, root)[alias]; !ok {
				t.Fatal("apply changed the root ignore file's spelling")
			}
			desired, found := read(t, root, alias), false
			for _, c := range applied.Changes {
				if c.Path == alias && c.Operation == "modify" && c.Before == original && c.After == desired && c.BeforeMode == 0o640 && c.AfterMode == 0o640 {
					found = true
				}
			}
			if !found || strings.Contains(desired, "Tessl-generated artifacts") {
				t.Fatal("missing in-place delta for the case-aliased ignore file")
			}
			expectGitIgnore(t, root, agentsLockFile, false)
			expectGitIgnore(t, root, generated, true)
			producerGit(t, root, "add", "--all")
			if tracked := producerGit(t, root, "ls-files", "--", alias, ".agents"); tracked != alias+"\n"+agentsLockFile+"\n" {
				t.Fatalf("git add should stage the alias and lock but not generated state, got %q", tracked)
			}
			if rerun, err := Convert(opts); err != nil || !rerun.Current || rerun.Wrote || len(rerun.Changes) != 0 {
				t.Fatalf("rerun: current=%t wrote=%t changes=%d err=%v", rerun.Current, rerun.Wrote, len(rerun.Changes), err)
			}
		})
	}
}

func TestCleanConversionKeepsLockNamedDirectoryIgnored(t *testing.T) {
	root, opts := gitignoreProducer(t, fixtureManagedGitignore)
	const generated = ".agents/registry.lock/generated.txt"
	put(t, root, generated, "synthetic\n", 0o644)
	expectGitIgnore(t, root, generated, true)
	if report, err := Convert(opts); err != nil || !report.Wrote {
		t.Fatalf("conversion: wrote=%t err=%v", report.Wrote, err)
	}
	expectGitIgnore(t, root, generated, true)
}

func TestCleanConversionRefusesNewlyActivatedNestedGitignore(t *testing.T) {
	for _, nested := range []string{"!cache/\n", "/registry.lock\n"} {
		t.Run(nested, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			put(t, root, agentsIgnoreFile, nested, 0o644)
			put(t, root, agentsLockFile, "synthetic\n", 0o644)
			expectGitIgnore(t, root, agentsLockFile, true)
			expectManagedIgnoreRefusal(t, root, opts, agentsIgnoreFile, "activate this nested ignore file")
			if read(t, root, agentsIgnoreFile) != nested {
				t.Fatal("refusal changed the nested ignore file")
			}
			expectGitIgnore(t, root, agentsLockFile, true)
		})
	}
}

func TestCleanConversionAcceptsUnrelatedFullIgnorePatterns(t *testing.T) {
	for _, tc := range []struct {
		suffix, probe string
		ignored       bool
	}{
		{"**/build/.agents/", "out/build/.agents", true},
		{"**/build/registry.lock", "out/build/registry.lock", true},
		{"**/fixtures/.agents/", "fixtures/.agents", true},
		{"**/fixtures/registry.lock", "fixtures/registry.lock", true},
		{"**/[Tt]humbs.db", "out/Thumbs.db", true},
		{"**/.DS_Store", "out/.DS_Store", true},
		{"**/node_modules/", "out/node_modules", true},
		{"**/[R]egistry.lock", ".agents/registry.lock", false}, // Git does not fold bracket members.
		{"!**/fixtures/cache/", "out/fixtures/cache", false},
		{"!/.agents/cache/**", ".agents/cache/output", true}, // Cannot reopen cache itself.
		{"!/.agents/[.][.]", ".agents/cache/output", true},   // Has no legal child witness.
		{"/.agents/**/", ".agents/cache", true},              // Lock is not a directory.
	} {
		for _, standalone := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/standalone=%t", tc.suffix, standalone), func(t *testing.T) {
				const lock = ".agents/registry.lock"
				const cache = ".agents/cache/output"
				const prefix = "# Local rules\n!/.agents/vendor/\n"
				suffix := "\n# Keep in place\n" + tc.suffix + "  \n"
				root, opts := gitignoreProducer(t, prefix+fixtureManagedGitignore+suffix)
				producerGit(t, root, "config", "core.ignoreCase", "true")
				for _, file := range []string{lock, cache, ".tessl/cache/output", ".codex/skills/tessl__orbit/SKILL.md"} {
					put(t, root, file, "synthetic\n", 0o644)
					expectGitIgnore(t, root, file, true)
				}
				// Query typed directory paths without a trailing slash.
				if strings.HasSuffix(tc.suffix, "/") {
					if err := os.MkdirAll(filepath.Join(root, tc.probe), 0o755); err != nil {
						t.Fatal(err)
					}
				}
				expectGitIgnore(t, root, tc.probe, tc.probe == lock || tc.ignored)
				var metadata string
				if standalone {
					metadata = filepath.Join(t.TempDir(), "git")
					if err := os.Rename(filepath.Join(root, ".git"), metadata); err != nil {
						t.Fatal(err)
					}
				}
				before := treeAt(t, root)
				opts.DryRun = true
				preview, err := Convert(opts)
				if err != nil || preview.Wrote || !matches(before, treeAt(t, root)) {
					t.Fatalf("preview: wrote=%t blockers=%v err=%v", preview.Wrote, preview.Blockers, err)
				}
				absent(t, root, ReceiptPath)
				absent(t, root, transactionPath)
				opts.DryRun = false
				applied, err := Convert(opts)
				if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
					t.Fatalf("apply did not match dry-run: wrote=%t blockers=%v err=%v", applied.Wrote, applied.Blockers, err)
				}
				if got := read(t, root, ".gitignore"); !strings.HasPrefix(got, prefix) || !strings.Contains(got, strings.TrimPrefix(suffix, "\n")) {
					t.Fatal("conversion changed surrounding rules")
				}
				if replay, err := Convert(opts); err != nil || !replay.Current || replay.Wrote || len(replay.Changes) != 0 {
					t.Fatalf("replay: current=%t wrote=%t changes=%d err=%v", replay.Current, replay.Wrote, len(replay.Changes), err)
				}
				if standalone {
					absent(t, root, ".git")
					if err := os.Rename(metadata, filepath.Join(root, ".git")); err != nil {
						t.Fatal(err)
					}
				}
				for _, file := range []string{cache, ".tessl/cache/output", ".codex/skills/tessl__orbit/SKILL.md"} {
					expectGitIgnore(t, root, file, true)
				}
				expectGitIgnore(t, root, lock, false)
				expectGitIgnore(t, root, tc.probe, tc.ignored)
				producerGit(t, root, "add", "--all")
				if got := producerGit(t, root, "ls-files", "--", ".agents"); got != lock+"\n" {
					t.Fatalf("expected to stage only the lock under .agents, got %q", got)
				}
			})
		}
	}
}

func TestCleanConversionReconcilesMatchingFullIgnorePatterns(t *testing.T) {
	for _, suffix := range []string{
		"**/[.][aA]gents/",
		"**/.agents/**/[rR]egistry.lock",
		"/.agents/**",
		"/**",
		"!**/.agents/[nN]?w-output/",
		"!/.agents/[.][.][.]",
		"!/.agents/**",
		"!/.agents/cache/\n/.agents/[cd]ache/",
		"/.agents/[cd]ache/\n!/.agents/cache/",
	} {
		t.Run(suffix, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n"+suffix+"\n")
			producerGit(t, root, "config", "core.ignoreCase", "true")
			if report, err := Convert(opts); err != nil || !report.Wrote {
				t.Fatalf("conversion: wrote=%t err=%v", report.Wrote, err)
			}
			// Both the lock and other future children were absent at conversion.
			for _, name := range []string{agentsLockFile, ".agents/cache/output", ".agents/dache/output", ".agents/new-output/file", ".agents/..."} {
				put(t, root, name, "synthetic\n", 0o644)
				expectGitIgnore(t, root, name, name != agentsLockFile)
			}
			producerGit(t, root, "add", "--all")
			if got := producerGit(t, root, "ls-files", "--", ".agents"); got != agentsLockFile+"\n" {
				t.Fatalf("staged paths under .agents: %q", got)
			}
		})
	}
}

func TestCleanConversionAcceptsOtherIgnoreSyntax(t *testing.T) {
	for _, pattern := range []string{`unrelated/a\ b`, "a**b", "[a-z]", "[[:digit:]]", "[!x]", "[]", "[abc", "a//b", "aé"} {
		t.Run(pattern, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n# suffix\n"+pattern+"\n")
			if report, err := Convert(opts); err != nil || !report.Wrote {
				t.Fatalf("conversion: wrote=%t err=%v", report.Wrote, err)
			}
			if !strings.Contains(read(t, root, ".gitignore"), "# suffix\n"+pattern+"\n") {
				t.Fatal("conversion changed the original rule")
			}
		})
	}
	t.Run("NUL outside block", func(t *testing.T) {
		root, opts := gitignoreProducer(t, "# comment\x00\n"+fixtureManagedGitignore+"\n")
		expectManagedIgnoreRefusal(t, root, opts, ".gitignore", "line 1 contains a NUL")
	})
}

func TestCleanConversionChecksEffectiveGitCase(t *testing.T) {
	for _, ignoreCase := range []string{"false", "true"} {
		t.Run(ignoreCase, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			producerGit(t, root, "config", "core.ignoreCase", "false")
			// The effective runtime setting can override the local config.
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "core.ignoreCase")
			t.Setenv("GIT_CONFIG_VALUE_0", ignoreCase)
			const generated = ".AGENTS/cache/generated.txt"
			put(t, root, generated, "synthetic\n", 0o644)
			if ignoreCase == "true" {
				put(t, root, ".AGENTS/.gitignore", "!cache/\n", 0o644)
			}
			expectGitIgnore(t, root, generated, ignoreCase == "true")
			if ignoreCase == "true" {
				pathname, reason := ".AGENTS", "case-insensitive ignore rules"
				if _, err := os.Lstat(filepath.Join(root, agentsIgnoreFile)); err == nil {
					// On a case-folding filesystem even a lowercase lookup finds the file.
					pathname, reason = ".AGENTS/.gitignore", "activate this nested ignore file"
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
				expectManagedIgnoreRefusal(t, root, opts, pathname, reason)
			} else if nativeIgnorePathExists(t, root, agentsDir) {
				expectManagedIgnoreRefusal(t, root, opts, ".AGENTS/registry.lock", "restore the canonical path spelling")
			} else if report, err := Convert(opts); err != nil || !report.Wrote {
				t.Fatalf("case-sensitive conversion: wrote=%t err=%v", report.Wrote, err)
			}
			expectGitIgnore(t, root, generated, ignoreCase == "true")
		})
	}
}

func TestCleanConversionRefusesGitLockCaseAlias(t *testing.T) {
	for _, indexed := range []bool{false, true} {
		t.Run(fmt.Sprintf("indexed=%t", indexed), func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			producerGit(t, root, "config", "core.ignoreCase", "true")
			const alias = ".agents/REGISTRY.LOCK"
			put(t, root, alias, "synthetic\n", 0o644)
			expectGitIgnore(t, root, alias, true)
			if indexed {
				producerGit(t, root, "add", "-f", "--", alias)
				if err := os.Remove(filepath.Join(root, alias)); err != nil {
					t.Fatal(err)
				}
			}
			reason := "case-insensitive ignore rules"
			if indexed || nativeIgnorePathExists(t, root, agentsLockFile) {
				reason = "restore the canonical path spelling"
			}
			expectManagedIgnoreRefusal(t, root, opts, alias, reason)
		})
	}
}

func TestCleanConversionRefusesIndexOnlyGitignore(t *testing.T) {
	for _, tc := range []struct {
		name, ignoreFile, rule, probe string
		sparse, foldCase              bool
	}{
		{"skip-worktree generated output", ".agents/.gitignore", "!cache/\n", ".agents/cache/generated.txt", false, false},
		{"sparse checkout lock", ".agents/.gitignore", "/registry.lock\n", ".agents/registry.lock", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			producerGit(t, root, "config", "core.ignoreCase", fmt.Sprint(tc.foldCase))
			put(t, root, tc.ignoreFile, tc.rule, 0o644)
			producerGit(t, root, "add", "-f", "--", tc.ignoreFile)
			if tc.sparse {
				producerGit(t, root, "add", "--all")
				producerGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "Fixture")
				producerGit(t, root, "sparse-checkout", "set", "--no-cone", "/*", "!/.agents/")
			} else {
				producerGit(t, root, "update-index", "--skip-worktree", "--", tc.ignoreFile)
				if err := os.Remove(filepath.Join(root, tc.ignoreFile)); err != nil {
					t.Fatal(err)
				}
			}
			absent(t, root, tc.ignoreFile)
			tracked := "S " + tc.ignoreFile + "\n"
			if got := producerGit(t, root, "ls-files", "-t", "--", tc.ignoreFile); got != tracked {
				t.Fatalf("expected skip-worktree index entry, got %q", got)
			}
			put(t, root, tc.probe, "synthetic\n", 0o644)
			expectGitIgnore(t, root, tc.probe, true)
			expectManagedIgnoreRefusal(t, root, opts, tc.ignoreFile, "activate this nested ignore file")
			expectGitIgnore(t, root, tc.probe, true)
			absent(t, root, tc.ignoreFile)
			if got := producerGit(t, root, "ls-files", "-t", "--", tc.ignoreFile); got != tracked {
				t.Fatalf("refusal changed the index entry, got %q", got)
			}
		})
	}
}

func TestCleanConversionConeSparseIndexGitignore(t *testing.T) {
	for _, nestedIgnore := range []bool{false, true} {
		t.Run(fmt.Sprintf("nested ignore=%t", nestedIgnore), func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			producerGit(t, root, "config", "core.ignoreCase", "true")
			producerGit(t, root, "config", "advice.sparseIndexExpanded", "true")
			put(t, root, "outside/keep.txt", "tracked outside the cone\n", 0o644)
			if nestedIgnore {
				put(t, root, ".agents/.gitignore", "/registry.lock\n", 0o644)
				producerGit(t, root, "add", "-f", "--", ".agents/.gitignore")
			}
			producerGit(t, root, "add", "--all")
			producerGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "Fixture")
			producerGit(t, root, "sparse-checkout", "set", "--cone", "--sparse-index", "rules", ".tessl-plugin")
			if got := producerGit(t, root, "ls-files", "--sparse", "-t"); !strings.Contains(got, "S outside/\n") {
				t.Fatalf("expected a collapsed sparse index directory, got %q", got)
			}
			absent(t, root, ".agents/.gitignore")
			if nestedIgnore {
				expectManagedIgnoreRefusal(t, root, opts, ".agents/.gitignore", "activate this nested ignore file")
				return
			}
			expectManagedIgnoreConversion(t, root, opts)
		})
	}
}

func TestCleanConversionNonConeSparseRootGitignore(t *testing.T) {
	root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
	producerGit(t, root, "add", "--all")
	producerGit(t, root, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.test", "commit", "-qm", "Fixture")
	producerGit(t, root, "sparse-checkout", "set", "--no-cone", "/*", "!/.gitignore")
	absent(t, root, ".gitignore")
	expectGitIgnore(t, root, ".agents/registry.lock", true)
	expectGitIgnore(t, root, ".agents/cache/output", true)
	expectManagedIgnoreRefusal(t, root, opts, ".gitignore", "materialize .gitignore")
	expectGitIgnore(t, root, ".agents/registry.lock", true)
	expectGitIgnore(t, root, ".agents/cache/output", true)
	absent(t, root, ".gitignore")
	if got := producerGit(t, root, "ls-files", "-t", "--", ".gitignore"); got != "S .gitignore\n" {
		t.Fatalf("expected the root ignore's skip-worktree entry to be preserved, got %q", got)
	}

	producerGit(t, root, "sparse-checkout", "disable")
	expectManagedIgnoreConversion(t, root, opts)
}

func expectManagedIgnoreConversion(t *testing.T, root string, opts Options) {
	t.Helper()
	const lock = ".agents/registry.lock"
	const cache = ".agents/cache/output"
	put(t, root, lock, "synthetic lock\n", 0o644)
	put(t, root, cache, "synthetic output\n", 0o644)
	expectGitIgnore(t, root, lock, true)
	expectGitIgnore(t, root, cache, true)
	before := treeAt(t, root)
	opts.DryRun = true
	preview, err := Convert(opts)
	if err != nil || preview.Wrote || !matches(before, treeAt(t, root)) {
		t.Fatalf("preview: wrote=%t blockers=%v err=%v", preview.Wrote, preview.Blockers, err)
	}
	absent(t, root, ReceiptPath)
	opts.DryRun = false
	applied, err := Convert(opts)
	if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
		t.Fatalf("apply did not match dry-run: wrote=%t blockers=%v err=%v", applied.Wrote, applied.Blockers, err)
	}
	expectGitIgnore(t, root, lock, false)
	expectGitIgnore(t, root, cache, true)
	producerGit(t, root, "add", "--sparse", "--all")
	if got := producerGit(t, root, "-c", "advice.sparseIndexExpanded=false", "ls-files", "--", ".agents"); got != lock+"\n" {
		t.Fatalf("expected to stage the lock and not generated state, got %q", got)
	}
}

func expectManagedIgnoreRefusal(t *testing.T, root string, opts Options, pathname, reason string) Blocker {
	t.Helper()
	before := treeAt(t, root)
	var preview Report
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || report.Wrote {
			t.Fatalf("dry-run=%t: wanted refusal, got wrote=%t err=%v", dry, report.Wrote, err)
		}
		if len(report.Blockers) != 1 || report.Blockers[0].Path != pathname || !strings.Contains(report.Blockers[0].Reason, reason) {
			t.Fatalf("wanted diagnostic for %s mentioning %q, got %v", pathname, reason, report.Blockers)
		}
		if dry {
			preview = report
		} else if !reflect.DeepEqual(preview.Blockers, report.Blockers) ||
			!reflect.DeepEqual(preview.Changes, report.Changes) {
			t.Fatal("apply did not match the blocked preview")
		}
		if !matches(before, treeAt(t, root)) {
			t.Fatal("refusal changed source")
		}
		absent(t, root, ReceiptPath)
		absent(t, root, transactionPath)
	}
	return preview.Blockers[0]
}

func TestCleanConversionRevalidatesIndexOnlyRootGitignore(t *testing.T) {
	for _, phase := range []string{"validate", "commit"} {
		t.Run(phase, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			producerGit(t, root, "add", "--", ".gitignore")
			if err := os.Remove(filepath.Join(root, ".gitignore")); err != nil {
				t.Fatal(err)
			}
			expectGitIgnore(t, root, ".agents/registry.lock", false)
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			before := treeAt(t, root)
			report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == phase {
					producerGit(t, root, "update-index", "--skip-worktree", "--", ".gitignore")
				}
				return nil
			}})
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != ".gitignore" || !strings.Contains(err.Error(), "materialize .gitignore") || report.Wrote {
				t.Fatalf("wanted refusal for a new index-only root ignore, got wrote=%t err=%v", report.Wrote, err)
			}
			if !matches(before, treeAt(t, root)) {
				t.Fatal("refusal did not preserve source")
			}
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
			expectGitIgnore(t, root, ".agents/registry.lock", true)
		})
	}
}

func TestCleanConversionRejectsNewNestedGitignore(t *testing.T) {
	for _, phase := range []string{"validate", "commit"} {
		t.Run(phase, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			before := treeAt(t, root)
			report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == phase {
					put(t, root, ".agents/.gitignore", "!cache/\n", 0o644)
				}
				return nil
			}})
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != ".agents/.gitignore" || report.Wrote {
				t.Fatalf("wanted refusal for new nested ignore file, got wrote=%t err=%v", report.Wrote, err)
			}
			if !matches(before, treeAt(t, root)) || read(t, root, ".agents/.gitignore") != "!cache/\n" {
				t.Fatal("refusal did not preserve source")
			}
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
		})
	}
}

func TestCleanConversionRevalidatesIndexAndGitCase(t *testing.T) {
	for _, phase := range []string{"validate", "commit"} {
		for _, changeCase := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/case change=%t", phase, changeCase), func(t *testing.T) {
				original := fixtureManagedGitignore + "\n"
				if changeCase {
					original += "!/.agents/\n!/.agents/registry.lock\n" // No tail needed in either mode.
				}
				root, opts := gitignoreProducer(t, original)
				producerGit(t, root, "config", "core.ignoreCase", "false")
				ignore := ".agents/.gitignore"
				if changeCase {
					ignore = ".AGENTS/.gitignore"
				}
				addIndexIgnore := func() {
					put(t, root, ignore, "!cache/\n", 0o644)
					producerGit(t, root, "add", "-f", "--", ignore)
					producerGit(t, root, "update-index", "--skip-worktree", "--", ignore)
					if err := os.Remove(filepath.Join(root, ignore)); err != nil {
						t.Fatal(err)
					}
				}
				if changeCase {
					addIndexIgnore() // The uppercase index path is distinct when Git is case-sensitive.
					if err := os.Remove(filepath.Join(root, ".AGENTS")); err != nil {
						t.Fatal(err)
					}
				}
				plan, err := Prepare(opts)
				if err != nil {
					t.Fatal(err)
				}
				before := treeAt(t, root)
				report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
					if at == phase {
						if changeCase {
							producerGit(t, root, "config", "core.ignoreCase", "true")
						} else {
							addIndexIgnore()
						}
					}
					return nil
				}})
				var refusal *Error
				blocker := ignore
				if changeCase {
					blocker = ".AGENTS/registry.lock" // A retained index parent, not an ignore source.
				}
				if !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != blocker || report.Wrote {
					t.Fatalf("wanted refusal for changed index facts, got wrote=%t err=%v", report.Wrote, err)
				}
				if !matches(before, treeAt(t, root)) {
					t.Fatal("refusal did not preserve source")
				}
				absent(t, root, ignore)
				absent(t, root, ReceiptPath)
				absent(t, root, transactionPath)
			})
		}
	}
}

func TestCleanConversionRevalidatesTypedDecisionsWithNewGitCase(t *testing.T) {
	for _, phase := range []string{"validate", "commit"} {
		t.Run(phase, func(t *testing.T) {
			const lock = ".agents/registry.lock"
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n**/registry.lock\n!/.agents/registry.lock/\n**/REGISTRY.lock/\n")
			producerGit(t, root, "config", "core.ignoreCase", "false")
			put(t, root, lock, "synthetic\n", 0o644)
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			before := treeAt(t, root)
			index := producerGit(t, root, "ls-files", "--stage")
			report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == phase {
					producerGit(t, root, "config", "core.ignoreCase", "true")
				}
				return nil
			}})
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != ".gitignore" ||
				!strings.Contains(err.Error(), "effective Git ignore decisions changed") || report.Wrote {
				t.Fatalf("wanted refusal for newly matching suffix, got wrote=%t err=%v", report.Wrote, err)
			}
			if !matches(before, treeAt(t, root)) || producerGit(t, root, "ls-files", "--stage") != index {
				t.Fatal("refusal did not preserve source and index")
			}
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
			expectGitIgnore(t, root, lock, true)
		})
	}
}

func TestCleanConversionRefusesUnreadableGitIgnoreState(t *testing.T) {
	for _, scenario := range []string{"invalid config", "invalid index", "invalid index with missing root ignore"} {
		t.Run(scenario, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n")
			switch scenario {
			case "invalid config":
				producerGit(t, root, "config", "core.ignoreCase", "not-a-boolean")
			case "invalid index", "invalid index with missing root ignore":
				put(t, root, ".git/index", "not an index\n", 0o644)
			}
			if scenario == "invalid index with missing root ignore" {
				if err := os.Remove(filepath.Join(root, ".gitignore")); err != nil {
					t.Fatal(err)
				}
			}
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				if err == nil || !strings.Contains(err.Error(), "check the checkout's configuration and index") || report.Wrote {
					t.Fatalf("dry-run=%t: wanted Git inspection error, got wrote=%t err=%v", dry, report.Wrote, err)
				}
				if !matches(before, treeAt(t, root)) {
					t.Fatal("refusal changed source")
				}
				absent(t, root, ReceiptPath)
				absent(t, root, transactionPath)
			}
		})
	}
}

func TestCleanConversionRefusesUnrecognizedManagedGitignore(t *testing.T) {
	for name, block := range map[string]string{
		"custom rule":                strings.Replace(fixtureManagedGitignore, ".agents/\n", ".agents/\n/private/\n", 1),
		"changed rule":               strings.Replace(fixtureManagedGitignore, ".agents/\n", "/.agents/*\n!/.agents/registry.lock\n", 1),
		"unknown owner":              strings.Replace(fixtureManagedGitignore, "jbaruch/coding-policy", "example/another-policy", 1),
		"missing end":                strings.TrimSuffix(fixtureManagedGitignore, "# === end Tessl-generated artifacts ==="),
		"duplicate span":             fixtureManagedGitignore + "\n" + fixtureManagedGitignore,
		"historical additional rule": strings.Replace(historicalFFAGitignoreFixture, ".agents/\n", ".agents/\n/private/\n", 1),
		"historical changed rule":    strings.Replace(historicalFFAGitignoreFixture, ".agents/\n", "/.agents/\n", 1),
		"historical missing rule":    strings.Replace(historicalFFAGitignoreFixture, ".vscode/skills/tessl__*\n", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			root, opts := gitignoreProducer(t, block)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || report.Wrote {
					t.Fatalf("dry-run=%t: wanted refusal, got wrote=%t err=%v", dry, report.Wrote, err)
				}
				if len(report.Blockers) != 1 || report.Blockers[0].Path != ".gitignore" || !strings.Contains(report.Blockers[0].Reason, "Tessl ignore block") {
					t.Fatalf("wanted a block-specific .gitignore diagnostic, got %v", report.Blockers)
				}
				if !matches(before, treeAt(t, root)) {
					t.Fatal("refusal changed the source tree")
				}
				absent(t, root, ReceiptPath)
				absent(t, root, transactionPath)
			}
		})
	}
}

func TestCleanConversionPreservesOrdinaryGitignore(t *testing.T) {
	const ordinary = "# Outputs from `tessl install` are local.\n/fixtures/tessl.json\n/skills/check/data.txt\n!/.tessl/keep.txt\n"
	root, opts := gitignoreProducer(t, ordinary)
	report, err := Convert(opts)
	if err != nil || !report.Wrote {
		t.Fatalf("ordinary .gitignore blocked conversion: %v", err)
	}
	if got := read(t, root, ".gitignore"); got != ordinary {
		t.Fatalf("ordinary .gitignore was changed: %q", got)
	}
	for _, c := range report.Changes {
		if c.Path == ".gitignore" {
			t.Fatal("reported a change to ordinary .gitignore")
		}
	}
}

func TestStandaloneManagedGitignoreSharedRewrite(t *testing.T) {
	for _, tc := range []struct {
		name, suffix string
		noTail       bool
	}{
		{"folded parent open", "!/.AGENTS/\n/.Agents/cache/\n!/.Agents/fleet/**/kept\n" +
			"/.agents/[A-C][[:digit:]].txt\n/.agents/**/build\\ output\n/.agents\\/escaped\n" +
			"/**\\/leaf\n/.agents/***/stars\n/.agents/[x/]class\n/.agents/odd\r\r\n/.agents/[bogus\n", false},
		{"sensitive parent open", "!/.agents/\n/.AGENTS/\n/.agents/private/\n/.Agents/private/\n/.Agents/registry.lock/\n", false},
		{"divergent directory only", "!/.agents/\n/.agents/registry.lock\n!/.AGENTS/registry.lock/\n", false},
		{"both admitted by different rules", "!/.agents/\n!/.agents/registry.lock\n!/.AGENTS/REGISTRY.LOCK\n" +
			"/.agents/registry.lock/\n!/.AGENTS/REGISTRY.LOCK/\n", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := fixtureManagedGitignore + "\n" + tc.suffix
			root, opts := gitignoreProducer(t, original)
			if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
				t.Fatal(err)
			}
			// Standalone planning must not use the embedding process's Git config.
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "core.ignoreCase")
			t.Setenv("GIT_CONFIG_VALUE_0", "not-a-boolean")
			opts.DryRun = true
			preview, err := Convert(opts)
			if err != nil || preview.Wrote || read(t, root, ".gitignore") != original {
				t.Fatalf("standalone preview: wrote=%t err=%v", preview.Wrote, err)
			}
			absent(t, root, ReceiptPath)
			opts.DryRun = false
			applied, err := Convert(opts)
			if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
				t.Fatalf("standalone apply: wrote=%t err=%v", applied.Wrote, err)
			}
			after := read(t, root, ".gitignore")
			if retained := retainedFixtureRules("\n") + tc.suffix; !strings.HasPrefix(after, retained) || tc.noTail && after != retained {
				t.Fatalf("retained rules or no-tail decision differs:\n%s", after)
			}
			absent(t, root, ".git")
			for _, fold := range []string{"false", "true"} {
				for _, lockDir := range []bool{false, true} {
					t.Run(fmt.Sprintf("folded=%s/lock_dir=%t", fold, lockDir), func(t *testing.T) {
						compareStaging(t, original, after, fold, agentsDir, lockDir)
						if fold == "false" {
							// A separate checkout can represent the sensitive mixed-case
							// alias even on a host that folds directory names.
							compareStaging(t, original, after, fold, agentsAlias, lockDir)
						}
					})
				}
			}
		})
	}
}

func TestStandaloneManagedGitignoreGuardsSharedLockException(t *testing.T) {
	for _, tc := range []struct{ name, alias, blocker string }{
		{"terminal alias", ".agents/REGISTRY.LOCK", ".agents/REGISTRY.LOCK"},
		{"parent alias", ".Agents/registry.lock", ".Agents"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := fixtureManagedGitignore + "\n!/.agents/\n/.agents/registry.lock\n"
			root, opts := gitignoreProducer(t, original)
			put(t, root, agentsIgnoreFile, "!/REGISTRY.LOCK\n", 0o644)
			if tc.blocker == agentsAlias {
				if _, err := os.Stat(filepath.Join(root, agentsAlias)); err == nil {
					t.Skip("distinct alias and canonical directories require a case-sensitive filesystem")
				} else if !errors.Is(err, os.ErrNotExist) {
					t.Fatal(err)
				}
			}
			put(t, root, tc.alias, "synthetic\n", 0o644)
			producerGit(t, root, "config", "core.ignoreCase", "false")
			expectGitIgnore(t, root, agentsLockFile, true)
			producerGit(t, root, "config", "core.ignoreCase", "true")
			expectGitIgnore(t, root, agentsLockFile, false)
			// A separate parent has no nested rule to admit its alias.
			expectGitIgnore(t, root, tc.alias, tc.blocker == agentsAlias)
			if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
				t.Fatal(err)
			}
			reason := "case-insensitive ignore rules"
			if nativeIgnorePathExists(t, root, agentsLockFile) {
				reason = "restore the canonical path spelling"
			}
			expectManagedIgnoreRefusal(t, root, opts, tc.blocker, reason)
		})
	}
}

func retainedFixtureRules(eol string) string {
	var rules strings.Builder
	for line := range strings.SplitSeq(fixtureManagedGitignore, "\n") {
		if !strings.HasPrefix(line, "#") {
			rules.WriteString(line + eol)
		}
	}
	return rules.String()
}

func compareStaging(t *testing.T, original, after, fold, parent string, lockDir bool) {
	t.Helper()
	root, _ := gitignoreProducer(t, original)
	producerGit(t, root, "config", "core.ignoreCase", fold)
	lock := parent + "/" + agentsLockName
	for _, child := range []string{
		"custom", "cache/output", "dache/output", "private/output", "fleet/kept", "fleet/more/kept",
		"A1.txt", "d1.txt", "build output", "escaped", "leaf", "stars", "xclass", "odd", "odd\r",
	} {
		put(t, root, parent+"/"+child, "synthetic\n", 0o644)
	}
	put(t, root, "nested/.agents/cache/output", "synthetic\n", 0o644)
	if lockDir {
		put(t, root, lock+"/child", "synthetic\n", 0o644)
	} else {
		put(t, root, lock, "synthetic\n", 0o644)
	}
	staging := func() string {
		producerGit(t, root, "add", "--all")
		return producerGit(t, root, "ls-files", "-z", "--", parent, "nested")
	}
	before := staging()
	producerGit(t, root, "read-tree", "--empty")
	put(t, root, ".gitignore", after, 0o640)
	got := staging()
	want := before
	if parent == agentsDir && !lockDir {
		if !strings.Contains(got, lock+"\x00") {
			t.Fatal("ordinary git add did not stage the canonical lock")
		}
		if !strings.Contains(before, lock+"\x00") {
			got = strings.Replace(got, lock+"\x00", "", 1)
		}
	}
	if want != got {
		t.Fatalf("ordinary staging changed non-lock paths under %s: before=%q after=%q", parent, want, got)
	}
}

func TestManagedGitignorePreservesBOMAndBareCREOF(t *testing.T) {
	eol := "\r\n"
	suffix := "/unrelated\\ space   \r"
	original := "\xef\xbb\xbf" + strings.ReplaceAll(fixtureManagedGitignore, "\n", eol) + eol + suffix
	root, opts := gitignoreProducer(t, original)
	put(t, root, "unrelated space", "synthetic\n", 0o644)
	expectGitIgnore(t, root, "unrelated space", true)
	if report, err := Convert(opts); err != nil || !report.Wrote {
		t.Fatalf("conversion: wrote=%t err=%v", report.Wrote, err)
	}
	if want := "\xef\xbb\xbf" + retainedFixtureRules(eol) + suffix + "\n!/.agents/\r\n"; !strings.HasPrefix(read(t, root, ".gitignore"), want) {
		t.Fatal("conversion altered the original bytes or used the wrong boundary delimiter")
	}
	expectGitIgnore(t, root, "unrelated space", true)
}

func TestManagedGitignoreNestedWinner(t *testing.T) {
	for _, tc := range []struct {
		pattern string
		folded  bool
		block   bool
	}{
		{"/REGISTRY.LOCK", true, true},
		{"/REGISTRY.LOCK", false, false},
		{"/registry.lock", true, true},
		{"/registry.lock", false, true},
		{"!/registry.lock", true, false},
	} {
		for _, standalone := range []bool{false, true} {
			if standalone && !tc.folded {
				continue
			}
			t.Run(fmt.Sprintf("%s/folded=%t/standalone=%t", tc.pattern, tc.folded, standalone), func(t *testing.T) {
				suffix := "\n!/.agents/\n!/.agents/registry.lock\n"
				root, opts := gitignoreProducer(t, fixtureManagedGitignore+suffix)
				producerGit(t, root, "config", "core.ignoreCase", fmt.Sprint(tc.folded))
				put(t, root, agentsIgnoreFile, tc.pattern+"\n", 0o644)
				put(t, root, agentsLockFile, "synthetic\n", 0o644)
				expectGitIgnore(t, root, agentsLockFile, tc.block)
				if standalone {
					if err := os.RemoveAll(filepath.Join(root, ".git")); err != nil {
						t.Fatal(err)
					}
				}
				if tc.block {
					mode := fmt.Sprintf("with effective core.ignoreCase=%t", tc.folded)
					if standalone {
						// An exact rule wins in both modes. Standalone reports the sensitive mode first.
						mode = fmt.Sprintf("when tested with core.ignoreCase=%t", tc.pattern == "/REGISTRY.LOCK")
					}
					want := "line 1 excludes .agents/registry.lock " + mode + " and cannot be overridden from the root .gitignore. " +
						"Reconcile the rule in this nested ignore source, preserve unrelated ignore decisions, and rerun the dry-run"
					if blocker := expectManagedIgnoreRefusal(t, root, opts, agentsIgnoreFile, "line 1 excludes .agents/registry.lock"); blocker.Reason != want {
						t.Fatalf("nested recovery: got %q, want %q", blocker.Reason, want)
					}
				} else if report, err := Convert(opts); err != nil || !report.Wrote {
					t.Fatalf("conversion: wrote=%t err=%v", report.Wrote, err)
				}
			})
		}
	}
}

func TestManagedGitignoreLowerPrecedenceAndRollback(t *testing.T) {
	for _, phase := range []string{"stable", "validate", "commit"} {
		t.Run(phase, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n")
			const global = "excludes"
			const info = ".git/info/exclude"
			put(t, root, global, "/.agents/registry.lock\n", 0o644)
			put(t, root, info, "!/.agents/registry.lock/\n", 0o644)
			producerGit(t, root, "config", "core.excludesFile", global)
			put(t, root, agentsLockFile, "synthetic\n", 0o644)
			cmd := exec.Command("git", "check-ignore", "-q", "--", agentsLockFile)
			cmd.Dir = root
			if err := cmd.Run(); err != nil {
				t.Fatalf("Git did not use the configured global ignore: %v", err)
			}
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatal(err)
			}
			before := treeAt(t, root)
			report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == phase {
					put(t, root, info, "!/.agents/registry.lock\n", 0o644)
				}
				return nil
			}})
			if phase == "stable" {
				if err != nil || !report.Wrote {
					t.Fatalf("apply: wrote=%t err=%v", report.Wrote, err)
				}
				producerGit(t, root, "add", "--all")
				if got := producerGit(t, root, "ls-files", "--", agentsLockFile); got != agentsLockFile+"\n" {
					t.Fatalf("ordinary git add did not stage the canonical lock: %q", got)
				}
				return
			}
			var refusal *Error
			if report.Wrote || !errors.As(err, &refusal) || refusal.Code != "source_changed" || refusal.Path != ".gitignore" {
				t.Fatalf("changed exclude: wrote=%t err=%v", report.Wrote, err)
			}
			if !matches(before, treeAt(t, root)) || producerGit(t, root, "ls-files", "--stage") != "" {
				t.Fatal("rollback changed source or index")
			}
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
		})
	}
}

func TestTypedIgnoreMatcherAgainstGit(t *testing.T) {
	for _, folded := range []bool{false, true} {
		for _, dir := range []bool{false, true} {
			t.Run(fmt.Sprintf("folded=%t/lock_dir=%t", folded, dir), func(t *testing.T) {
				root, _ := gitignoreProducer(t, "")
				producerGit(t, root, "config", "core.ignoreCase", fmt.Sprint(folded))
				target := agentsLockFile
				if dir {
					target += "/child"
				}
				put(t, root, target, "synthetic\n", 0o644)
				for _, pattern := range []string{
					"\xef\xbb\xbf/.agents/registry.lock",
					"registry.lock  ", "registry.lock\r", "registry.lock\\ ", "registry.lock\\",
					"REGISTRY.LOCK", "\\Registry.lock", "[R]egistry.lock", "[R-S]egistry.lock",
					"[[:upper:]]egistry.lock", "[[:lower:]]egistry.lock", "[!A-Q]egistry.lock",
					"[]r]egistry.lock", "[r", "[[:bogus:]]egistry.lock", "r**y.lock",
					".agents[/]registry.lock", ".agents\\/registry.lock", ".agents//registry.lock",
					"/**/registry.lock", "/**\\/registry.lock", "/.agents/**\\/registry.lock",
					"/.agents/***/registry.lock", "/.agents/**/**/registry.lock",
					"/.agents/**", "/**", "/.agents/registry.lock/", "registry.lock\n!/.agents/registry.lock",
				} {
					put(t, root, ".gitignore", pattern, 0o640)
					mode := agentsIgnoreMode{folded: folded}
					rules := parseIgnoreRules(".gitignore", pattern)
					git := exec.Command("git", "check-ignore", "-q", "--", agentsLockFile)
					git.Dir = root
					err := git.Run()
					var exit *exec.ExitError
					if err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
						t.Fatalf("git check-ignore for %q: %v", pattern, err)
					}
					if got := mode.lock(rules, dir).ignored(); got != (err == nil) {
						t.Errorf("pattern %q: evaluator ignored=%t, Git ignored=%t", pattern, got, err == nil)
					}
				}
			})
		}
	}
}

func TestManagedGitignoreActiveIndexWinner(t *testing.T) {
	for _, pattern := range []string{"/registry.lock", "!/registry.lock"} {
		t.Run(pattern, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n!/.agents/registry.lock\n")
			put(t, root, agentsIgnoreFile, pattern+"\n", 0o644)
			producerGit(t, root, "add", "--", agentsIgnoreFile)
			producerGit(t, root, "update-index", "--skip-worktree", "--", agentsIgnoreFile)
			if err := os.Remove(filepath.Join(root, agentsIgnoreFile)); err != nil {
				t.Fatal(err)
			}
			put(t, root, agentsLockFile, "synthetic\n", 0o644)
			ignored := pattern[0] != '!'
			expectGitIgnore(t, root, agentsLockFile, ignored)
			if ignored {
				expectManagedIgnoreRefusal(t, root, opts, agentsIgnoreFile, "line 1 excludes .agents/registry.lock")
			} else if report, err := Convert(opts); err != nil || !report.Wrote {
				t.Fatalf("conversion: wrote=%t err=%v", report.Wrote, err)
			}
			absent(t, root, agentsIgnoreFile)
		})
	}
}

func TestManagedGitignoreUsesGitConfiguredPath(t *testing.T) {
	root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n")
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "target", "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "target", "child"), filepath.Join(outside, "link")); err != nil {
		t.Fatal(err)
	}
	put(t, outside, "target/excludes", "/.agents/registry.lock\n", 0o644)
	put(t, outside, "excludes", "/unrelated\n", 0o644)
	relative, err := filepath.Rel(root, outside)
	if err != nil {
		t.Fatal(err)
	}
	producerGit(t, root, "config", "core.excludesFile", relative+"/link/../excludes")
	put(t, root, agentsLockFile, "synthetic\n", 0o644)
	if report, err := Convert(opts); err != nil || !report.Wrote {
		t.Fatalf("conversion: wrote=%t err=%v", report.Wrote, err)
	}
	producerGit(t, root, "add", "--all")
	if got := producerGit(t, root, "ls-files", "--", agentsLockFile); got != agentsLockFile+"\n" {
		t.Fatalf("ordinary git add did not stage the canonical lock: %q", got)
	}
}
