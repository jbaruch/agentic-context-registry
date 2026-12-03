package producerconvert

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const examplePublisherPath = ".github/workflows/release.yml"
const exampleForward = "    secrets:\n      TESSL_TOKEN: ${{ secrets.TESSL_TOKEN }}\n"
const exampleFleet = `name: Publish synthetic package
on:
  push:
    branches: [main]
permissions:
  contents: write
  id-token: write
jobs:
  release:
    uses: jbaruch/coding-policy/.github/workflows/publish-plugin.yml@af116ebf18a7c46a672bf176064908736bc8ac28
` + exampleForward + `    with:
      stamp-changelog: true
`

const exampleFleetAfter = `name: Publish synthetic package
on:
  push:
    branches: [main]
permissions:
  contents: write
  id-token: write
jobs:
  release:
    uses: jbaruch/agentic-context-registry/.github/workflows/publish-from-branch.yml@a20ca68f30357d98a532024306889df8830ff8cf
    with:
      stamp-changelog: true
      acr-version: 'a20ca68f30357d98a532024306889df8830ff8cf'
`

const examplePatch = `name: Publish synthetic patch
on:
  push:
    branches: [main]
jobs:
  release:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4
      - uses: tesslio/patch-version-publish@v1
        with:
          token: ${{ secrets.TESSL_TOKEN }}
`

func exampleProducer(t *testing.T, workflow, example string) (string, Options) {
	t.Helper()
	root, opts := gitignoreProducer(t, "# Synthetic checkout metadata\n")
	producerGit(t, root, "config", "core.autocrlf", "false")
	opts.PackageVersion = "1.2.4"
	if workflow != "" {
		put(t, root, examplePublisherPath, workflow, 0o644)
	}
	if example != "" {
		put(t, root, envExample, example, 0o640)
	}
	producerGit(t, root, "add", "--all")
	return root, opts
}

func TestEnvExampleRetirement(t *testing.T) {
	for _, tc := range []struct{ name, workflow, before, after string }{
		{"fleet LF", exampleFleet, "# Sample\nREGION=fictional-west\nTESSL_TOKEN=\nMODE='fictional-demo' # comment\n", "# Sample\nREGION=fictional-west\nMODE='fictional-demo' # comment\n"},
		{"fleet CRLF", exampleFleet, "# Sample\r\nREGION=fictional-west\r\nTESSL_TOKEN=REPLACE_ME\r\nMODE='fictional-demo' # comment\r\n", "# Sample\r\nREGION=fictional-west\r\nMODE='fictional-demo' # comment\r\n"},
		{"fleet EOF", exampleFleet, "# Sample\nREGION=fictional-west\nTESSL_TOKEN=REPLACE_ME", "# Sample\nREGION=fictional-west\n"},
		{"patch keeps empty file", examplePatch, "TESSL_TOKEN=", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := exampleProducer(t, tc.workflow, tc.before)
			// Fresh conversion and replay must leave untracked protected paths opaque.
			if err := os.Symlink("nonexistent-synthetic-target", filepath.Join(root, ".env.local")); err != nil {
				t.Fatal(err)
			}
			opts.DryRun = true
			preview, err := Convert(opts)
			if err != nil || preview.Wrote || !preview.DryRun {
				t.Fatalf("preview flags or error: wrote=%t dry=%t err=%v blockers=%+v", preview.Wrote, preview.DryRun, err, preview.Blockers)
			}
			assertExample(t, root, tc.before)
			if read(t, root, examplePublisherPath) != tc.workflow {
				t.Fatal("preview changed publisher")
			}
			absent(t, root, ReceiptPath)
			assertExampleReport(t, preview, "fictional-west", "fictional-demo", "REPLACE_ME")
			opts.DryRun = false
			applied, err := Convert(opts)
			if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) {
				t.Fatalf("apply did not match preview: wrote=%t err=%v", applied.Wrote, err)
			}
			assertExampleReport(t, applied, "fictional-west", "fictional-demo", "REPLACE_ME")
			assertExample(t, root, tc.after)
			if tc.workflow == examplePatch {
				absent(t, root, examplePublisherPath)
				if data := read(t, root, publishWorkflowPath); !strings.Contains(data, "/publish-package.yml@") || strings.Contains(data, "TESSL_TOKEN") {
					t.Fatal("replacement tag publisher does not match contract")
				}
			} else if read(t, root, examplePublisherPath) != exampleFleetAfter {
				t.Fatal("fleet publisher did not replace the exact binding")
			}
			if link, err := os.Readlink(filepath.Join(root, ".env.local")); err != nil || link != "nonexistent-synthetic-target" {
				t.Fatalf("protected synthetic path changed: %q %v", link, err)
			}
			// A new index member alone must not affect #217's receipt replay.
			producerGit(t, root, "add", "--force", "--", ".env.local")
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				replayed, err := Convert(opts)
				if err != nil || !replayed.Current || replayed.Wrote || len(replayed.Changes) != 0 {
					t.Fatalf("receipt replay: current=%t wrote=%t changes=%d err=%v", replayed.Current, replayed.Wrote, len(replayed.Changes), err)
				}
			}
		})
	}
}

func TestEnvExampleProofIncludesPlannedChangelogArchive(t *testing.T) {
	const example = "TESSL_TOKEN=REPLACE_ME\nREGION=fictional-west\n"
	const changelog = "## 1.2.3 — 2026-01-09\n\nAn old release used `tessl update`.\n"
	root, opts := exampleProducer(t, exampleFleet, example)
	put(t, root, "CHANGELOG.md", changelog, 0o644)
	producerGit(t, root, "add", "--", "CHANGELOG.md")

	// The archive's text fence is inert for migration, but fenced material
	// is outside the narrower inventory proof for placeholder retirement.
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		if err == nil || report.Wrote || len(report.Blockers) != 1 ||
			report.Blockers[0].Path != "CHANGELOG.md" || len(report.Blockers[0].Lines) != 0 ||
			!strings.HasPrefix(report.Blockers[0].Reason, "planned line ") || !strings.HasSuffix(report.Blockers[0].Reason, inputUnknown) {
			t.Fatalf("dry=%t: expected the planned archive to block retirement, got err=%v blockers=%+v", dry, err, report.Blockers)
		}
		assertExample(t, root, example)
		if read(t, root, "CHANGELOG.md") != changelog || read(t, root, examplePublisherPath) != exampleFleet {
			t.Fatal("refusal changed the changelog or publisher")
		}
		absent(t, root, ReceiptPath)
	}
}

func assertExample(t *testing.T, root, want string) {
	t.Helper()
	if read(t, root, envExample) != want {
		t.Fatal("example bytes differ")
	}
	info, err := os.Stat(filepath.Join(root, envExample))
	if err != nil || info.Mode().Perm() != 0o640 {
		t.Fatalf("example mode not preserved: %v %v", info, err)
	}
}

func assertExampleReport(t *testing.T, report Report, hidden ...string) {
	t.Helper()
	count := 0
	for _, change := range report.Changes {
		if change.Path == envExample {
			count++
			if change.Operation != "modify" || !change.Redacted || change.BeforeMode != 0o640 || change.AfterMode != 0o640 {
				t.Fatal("example report lost operation, redaction or mode")
			}
			if change.Before != "" || change.After != "" || change.Diff != "" {
				t.Fatal("example report retained content or diff")
			}
		}
	}
	data, err := json.Marshal(report)
	text := FormatText(report)
	if err != nil || count != 1 || !strings.Contains(text, "modify .env.example") {
		t.Fatalf("example report does not describe exactly one edit: count=%d err=%v", count, err)
	}
	if !strings.Contains(text, "Environment example content omitted.") || strings.Contains(text, "Reviewed replacement content omitted.") {
		t.Fatal("example report did not identify automatic retirement redaction")
	}
	for _, value := range hidden {
		if strings.Contains(string(data), value) || strings.Contains(text, value) {
			t.Fatal("report revealed an example value")
		}
	}
}

func TestEnvExampleRequiresPublisherProof(t *testing.T) {
	for _, tc := range []struct{ name, workflow string }{
		{"no publisher", ""},
		{"unsupported publisher", strings.Replace(exampleFleet, "af116ebf18a7c46a672bf176064908736bc8ac28", "main", 1)},
		{"inherited secrets", strings.Replace(exampleFleet, exampleForward, "    secrets: inherit\n", 1)},
		{"no explicit mapping", strings.Replace(exampleFleet, exampleForward, "", 1)},
		{"output collision", examplePatch},
		{"untracked publisher", exampleFleet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := exampleProducer(t, tc.workflow, "TESSL_TOKEN=\nOTHER=synthetic\n")
			wantPath, wantReason := envExample, "no accepted publisher replacement"
			switch tc.name {
			case "output collision":
				put(t, root, publishWorkflowPath, "name: Already present\n", 0o644)
				wantPath, wantReason = publishWorkflowPath, "output already exists"
			case "unsupported publisher":
				wantPath, wantReason = examplePublisherPath, "must be pinned"
			case "untracked publisher":
				producerGit(t, root, "rm", "--cached", "--", examplePublisherPath)
				wantReason = "must belong to a tracked publisher"
			}
			refusedBeforeWrites(t, root, opts, wantPath, wantReason)
		})
	}

	root, opts := exampleProducer(t, strings.Replace(exampleFleet, exampleForward, "    secrets: inherit\n", 1), "OTHER=synthetic\n")
	producerGit(t, root, "rm", "--cached", "--", envExample)
	report, err := Convert(opts)
	if err != nil || !report.Wrote || read(t, root, examplePublisherPath) != exampleFleetAfter {
		t.Fatalf("publisher without matching assignment changed behavior: %v, %+v", err, report.Blockers)
	}
	assertExample(t, root, "OTHER=synthetic\n")
}

func TestEnvExampleRefusesNonCanonicalAssignments(t *testing.T) {
	for _, tc := range []struct{ name, body, reason, hidden string }{
		{"custom", "TESSL_TOKEN=synthetic-custom-value\n", "not a canonical placeholder", "synthetic-custom-value"},
		{"duplicate", "TESSL_TOKEN=\nTESSL_TOKEN=REPLACE_ME\n", "duplicate", "REPLACE_ME"},
		{"duplicate custom", "TESSL_TOKEN=\nTESSL_TOKEN=synthetic-duplicate\n", tokenSurvives, "synthetic-duplicate"},
		{"export", "export TESSL_TOKEN=REPLACE_ME\n", "not a canonical placeholder", "REPLACE_ME"},
		{"interpolation", "TESSL_TOKEN=${SYNTHETIC_SOURCE}\n", "not a canonical placeholder", "SYNTHETIC_SOURCE"},
		{"continuation", "TESSL_TOKEN=\\\nsynthetic-multiline\n", "ambiguous example syntax", "synthetic-multiline"},
		{"enclosed", "OTHER='synthetic-multiline\nTESSL_TOKEN=\n'\n", "ambiguous example syntax", "synthetic-multiline"},
		{"other Tessl setting", "TESSL_TOKEN=\nTESSL_PATH=synthetic-other\n", "unrelated example entries", "synthetic-other"},
		{"nonliteral remainder", "TESSL_TOKEN=\nOTHER=$synthetic_lookup\n", inputUnknown, "synthetic_lookup"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, tc.body)
			refusedBeforeWrites(t, root, opts, envExample, tc.reason)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				text, jsonErr := json.Marshal(report)
				if jsonErr != nil || strings.Contains(string(text), tc.hidden) ||
					strings.Contains(FormatText(report), tc.hidden) || strings.Contains(err.Error(), tc.hidden) {
					t.Fatal("refusal disclosed a candidate value")
				}
			}
		})
	}
}

func TestEnvExampleRefusesSurvivingOrIndeterminateUse(t *testing.T) {
	for _, tc := range []struct{ name, file, content, reason string }{
		{"workflow", ".github/workflows/test.yml", "jobs:\n  test:\n    env:\n      KEY: ${{ secrets.TESSL_TOKEN }}\n", "not the recognized standalone publisher"},
		{"retained job", examplePublisherPath, exampleFleet + "  test:\n    runs-on: ubuntu-latest\n    env:\n      KEY: ${{ secrets.TESSL_TOKEN }}\n", "translated fleet workflow still contains"},
		{"configuration", "service.conf", "REGION=synthetic\nOTHER=${TESSL_TOKEN}\n", "Tessl environment access"},
		{"script", "script.sh", "#!/bin/sh\nprintf '%s' \"$TESSL_TOKEN\"\n", "Tessl environment access"},
		{"computed", ".github/workflows/test.yml", "jobs:\n  test:\n    env:\n      KEY: ${{ secrets[format('{0}_{1}', 'TESSL', 'TOKEN')] }}\n", tokenUnknown},
		{"retained forwarding", examplePublisherPath, exampleFleet + "  test:\n    uses: other/synthetic/.github/workflows/check.yml@v1\n    secrets: 'inherit'\n", tokenUnknown},
		{"whole context", ".github/workflows/test.yml", "jobs:\n  test:\n    env:\n      KEY: ${{ toJSON(secrets) }}\n", tokenUnknown},
		{"indirect shell", "script.sh", "#!/bin/bash\nkey=USER\nprintf '%s' \"${!key}\"\n", tokenUnknown},
		{"shell eval", "script.sh", "#!/bin/sh\ncommand eval \"$lookup\"\n", tokenUnknown},
		{"dynamic process lookup", "script.py", "import os\nvalue = os.getenv(computed_key)\n", tokenUnknown},
		{"aliased process lookup", "script.py", "from os import environ as values\nvalue = values[computed_key]\n", tokenUnknown},
		{"opaque retained job", examplePublisherPath, exampleFleet + "  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: |\n          python3 -c \"import os; getattr(os, 'get' + 'env')('TES' + 'SL_TOKEN')\"\n", inputUnknown},
		{"opaque configuration", "service.yaml", "template: >-\n  {{ lookup('en' ~ 'v', 'TES' ~ 'SL_TOKEN') }}\n", inputUnknown},
		{"opaque Markdown", "guide.md", "# Synthetic guide\n\n```python\nimport os\ngetattr(os, 'get' + 'env')('TES' + 'SL_TOKEN')\n```\n", inputUnknown},
		{"escaped configuration", "service.yaml", "key: \"\\x54ESSL_TOKEN\"\n", tokenSurvives},
		{"tagged configuration", "service.yaml", "key: !!binary c3ludGhldGljCg==\n", "tagged input cannot be inspected"},
		{"opaque input", "doc.bin", "hello\x00world\n", "not inspectable UTF-8"},
		{"generated manifest", ".tessl-plugin/plugin.json", `{"name":"upstream/orbit","version":"1.2.3","description":"synthetic TESSL_TOKEN reference","rules":["rules/guide.md"]}`, tokenSurvives},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, "TESSL_TOKEN=\n")
			put(t, root, tc.file, tc.content, 0o644)
			producerGit(t, root, "add", "--", tc.file)
			wantPath := tc.file
			if tc.name == "generated manifest" {
				wantPath = "agent-plugin.yaml"
			}
			refusedBeforeWrites(t, root, opts, wantPath, tc.reason)
			if tc.name != "opaque input" {
				opts.DryRun = true
				report, _ := Convert(opts)
				for _, blocker := range report.Blockers {
					if blocker.Path == wantPath && (len(blocker.Lines) != 0 || strings.Contains(blocker.Reason, "planned line")) {
						return
					}
				}
				t.Fatal("no actionable location for surviving or indeterminate use")
			}
		})
	}
}

func TestEnvExampleRefusesComputedProcessLookup(t *testing.T) {
	const script = "import os\nprint(getattr(os, 'get' + 'env')('TES' + 'SL_TOKEN'))\n"
	const marker = "synthetic-process-marker"
	for _, name := range []string{"consumer.py", "consumer.txt", "consumer"} {
		t.Run(name, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, "TESSL_TOKEN=\n")
			put(t, root, name, script, 0o644)
			producerGit(t, root, "add", "--", name)
			cmd := exec.Command("python3", "-I", "-S", name)
			cmd.Dir = root
			cmd.Env = []string{"TESSL_TOKEN=" + marker}
			if out, err := cmd.Output(); err != nil || string(out) != marker+"\n" {
				t.Fatalf("synthetic computed lookup did not return the injected marker: %v", err)
			}
			refusedBeforeWrites(t, root, opts, name, inputUnknown)
		})
	}
}

func TestEnvExampleRequiresCompleteTrackedInputs(t *testing.T) {
	for _, tc := range []struct{ name, path, reason string }{
		{"untracked example", envExample, "requires a tracked .env.example"},
		{"executable example", envExample, "non-executable regular example"},
		{"special example mode", envExample, "file mode that cannot be preserved"},
		{"missing input", "support.txt", "tracked bytes are missing"},
		{"staged bytes differ", "support.txt", "differ from the admitted checkout input"},
		{"protected input", ".env.synthetic", "protected tracked path"},
		{"no usable index", envExample, "cannot match the Git index"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, "TESSL_TOKEN=\n")
			switch tc.name {
			case "untracked example":
				producerGit(t, root, "rm", "--cached", "--", envExample)
			case "executable example":
				if err := os.Chmod(filepath.Join(root, envExample), 0o750); err != nil {
					t.Fatal(err)
				}
			case "special example mode":
				if err := os.Chmod(filepath.Join(root, envExample), os.ModeSticky|0o640); err != nil {
					t.Fatal(err)
				}
			case "missing input", "staged bytes differ":
				put(t, root, tc.path, "synthetic index bytes\n", 0o644)
				producerGit(t, root, "add", "--", tc.path)
				if tc.name == "missing input" {
					if err := os.Remove(filepath.Join(root, tc.path)); err != nil {
						t.Fatal(err)
					}
				} else {
					put(t, root, tc.path, "synthetic worktree bytes\n", 0o644)
				}
			case "protected input":
				// A staged symlink with no target requires no protected-file read.
				if err := os.Symlink("nonexistent-synthetic-target", filepath.Join(root, tc.path)); err != nil {
					t.Fatal(err)
				}
				producerGit(t, root, "add", "--force", "--", tc.path)
			case "no usable index":
				if err := os.Remove(filepath.Join(root, ".git", "index")); err != nil {
					t.Fatal(err)
				}
			}
			refusedBeforeWrites(t, root, opts, tc.path, tc.reason)
		})
	}
}

func TestEnvExampleRefusesSymlinkOrPublishedExample(t *testing.T) {
	t.Run("symlink", func(t *testing.T) {
		root, opts := exampleProducer(t, exampleFleet, "")
		exampleTarget := filepath.Join(t.TempDir(), "synthetic.txt")
		if err := os.WriteFile(exampleTarget, []byte("TESSL_TOKEN=\n"), 0o640); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(exampleTarget, filepath.Join(root, envExample)); err != nil {
			t.Fatal(err)
		}
		producerGit(t, root, "add", "--", envExample)
		for _, dry := range []bool{true, false} {
			opts.DryRun = dry
			report, err := Convert(opts)
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "unsafe_path" || refusal.Path != envExample || report.Wrote {
				t.Fatalf("symlink refusal: wrote=%t err=%v", report.Wrote, err)
			}
			absent(t, root, ReceiptPath)
		}
	})
	t.Run("published", func(t *testing.T) {
		root, opts := exampleProducer(t, exampleFleet, "---\nalwaysApply: true\n---\nTESSL_TOKEN=\n")
		const plugin = ".tessl-plugin/plugin.json"
		put(t, root, plugin, `{"name":"upstream/orbit","version":"1.2.3","rules":{"sample":{"rules":".env.example"}}}`, 0o644)
		producerGit(t, root, "add", "--", plugin)
		refusedBeforeWrites(t, root, opts, envExample, "outside the published inventory")
	})
}

func TestEnvExampleIndexDriftAbortsApply(t *testing.T) {
	for _, phase := range []string{"validate", "commit"} {
		t.Run(phase, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, "TESSL_TOKEN=\n")
			put(t, root, "consumer.sh", "#!/bin/bash\nprintf '%s' \"${!key}\"\n", 0o644)
			opts.DryRun = true
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatalf("prepare: %v %+v", err, plan.Report.Blockers)
			}
			report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == phase {
					producerGit(t, root, "add", "--", "consumer.sh")
				}
				return nil
			}})
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "source_changed" || !strings.Contains(refusal.Reason, "Git index evidence") || report.Wrote {
				t.Fatalf("index drift did not stop apply: wrote=%t err=%v", report.Wrote, err)
			}
			assertExample(t, root, "TESSL_TOKEN=\n")
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
			absent(t, root, "agent-plugin.yaml")
			if read(t, root, examplePublisherPath) != exampleFleet {
				t.Fatal("index drift left a publisher edit on disk")
			}
		})
	}
}

func TestEnvExampleRefusesAlternateIndex(t *testing.T) {
	root, opts := exampleProducer(t, exampleFleet, "TESSL_TOKEN=\n")
	index := copyExampleIndex(t, root)
	const protected = ".env.synthetic"
	if err := os.Symlink("nonexistent-synthetic-target", filepath.Join(root, protected)); err != nil {
		t.Fatal(err)
	}
	producerGit(t, root, "add", "--force", "--", protected)
	refusedBeforeWrites(t, root, opts, protected, "protected tracked path")
	t.Setenv("GIT_INDEX_FILE", index)
	if producerGit(t, root, "ls-files", "--", protected) != "" {
		t.Fatal("alternate index must hide the protected path")
	}
	refusedBeforeWrites(t, root, opts, envExample, "unset GIT_INDEX_FILE")
}

func TestEnvExampleIndexOverrideAfterPlanningAbortsApply(t *testing.T) {
	for _, phase := range []string{"validate", "commit"} {
		t.Run(phase, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, "TESSL_TOKEN=\n")
			index := copyExampleIndex(t, root)
			plan, err := Prepare(opts)
			if err != nil {
				t.Fatalf("prepare: %v %+v", err, plan.Report.Blockers)
			}
			report, err := plan.apply(transactionHooks{Before: func(at, _ string) error {
				if at == phase {
					t.Setenv("GIT_INDEX_FILE", index)
				}
				return nil
			}})
			var refusal *Error
			if !errors.As(err, &refusal) || refusal.Code != "source_changed" || !strings.Contains(refusal.Reason, "unset GIT_INDEX_FILE") || report.Wrote {
				t.Fatalf("index override did not stop apply: wrote=%t err=%v", report.Wrote, err)
			}
			assertExample(t, root, "TESSL_TOKEN=\n")
			absent(t, root, ReceiptPath)
			absent(t, root, transactionPath)
			absent(t, root, "agent-plugin.yaml")
			if read(t, root, examplePublisherPath) != exampleFleet {
				t.Fatal("index override left a publisher edit on disk")
			}
		})
	}
}

func copyExampleIndex(t *testing.T, root string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(t.TempDir(), "alternate-index")
	if err := os.WriteFile(name, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return name
}

func TestEnvExampleUsesLinkedWorktreeIndex(t *testing.T) {
	root, opts := exampleProducer(t, exampleFleet, "TESSL_TOKEN=\n")
	producerGit(t, root, "-c", "user.name=Synthetic", "-c", "user.email=fixture@example.invalid", "commit", "-qm", "Create synthetic producer")
	linked := filepath.Join(t.TempDir(), "linked")
	producerGit(t, root, "worktree", "add", "--detach", linked, "HEAD")
	const protected = ".env.synthetic"
	if err := os.Symlink("nonexistent-synthetic-target", filepath.Join(root, protected)); err != nil {
		t.Fatal(err)
	}
	producerGit(t, root, "add", "--force", "--", protected)
	refusedBeforeWrites(t, root, opts, protected, "protected tracked path")
	opts.PackageRoot = linked
	if report, err := Convert(opts); err != nil || !report.Wrote {
		t.Fatalf("linked checkout did not use its own index: wrote=%t err=%v", report.Wrote, err)
	}
	if read(t, linked, envExample) != "" {
		t.Fatal("linked checkout did not retire the placeholder")
	}
	assertExample(t, root, "TESSL_TOKEN=\n")
}
