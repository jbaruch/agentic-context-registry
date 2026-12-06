package producerconvert

import (
	"encoding/json"
	"errors"
	"os"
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
	assertExampleRetention(t, root, opts, example, "CHANGELOG.md): planned line", "fictional-west")
	if read(t, root, "CHANGELOG.md") == changelog || read(t, root, examplePublisherPath) != exampleFleetAfter {
		t.Fatal("retention prevented independent conversion changes")
	}
}

func TestEnvExampleRetentionWithReviewedChangelogArchive(t *testing.T) {
	const example = "TESSL_TOKEN=REPLACE_ME\nREGION=fictional-west\n"
	const name = "CHANGELOG.md"
	const heading = "## 1.2.2 — 2026-01-08\n\n"
	const excerpt = "The old publisher used `TESSL_TOKEN` in that release.\n"
	const wrapper = "\n" + archiveLabel + "\n\n```text\n" + excerpt + "```\n\n"
	for _, tc := range []struct {
		name, original, wantBlocker string
		reviewed                    bool
	}{
		{"reviewed after automatic archive", "## 1.2.3 — 2026-01-09\n\nAn old release used `tessl update`.\n\n" + heading + excerpt, "", true},
		{"unreviewed identical wrapper", heading + wrapper, "Tessl environment access", false},
		{"unreviewed lookalike reaches retention scan", heading + strings.ReplaceAll(wrapper, "TESSL_TOKEN", "tessl_token"), tokenSurvives, false},
		{"ordinary comment after reviewed wrapper", heading + excerpt + "\n<!-- tessl_token -->\n", "planned line 11: " + tokenSurvives, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, example)
			put(t, root, name, tc.original, 0o644)
			producerGit(t, root, "add", "--", name)
			if tc.reviewed {
				input, err := json.Marshal(map[string][]any{"edits": {
					map[string]any{"path": name, "sha256": strings.TrimPrefix(digest([]byte(tc.original)), "sha256:"),
						"replace": []map[string]string{{"before": excerpt, "after": wrapper}}},
				}})
				if err != nil {
					t.Fatal(err)
				}
				scratch := t.TempDir()
				put(t, scratch, "input.json", string(input), 0o600)
				opts.ConversionInput = filepath.Join(scratch, "input.json")
			}
			if tc.wantBlocker != "" {
				refusedBeforeWrites(t, root, opts, name, tc.wantBlocker)
				return
			}
			assertExampleRetention(t, root, opts, example, "reviewed historical changelog archive", "fictional-west")
			converted := read(t, root, name)
			if !strings.Contains(converted, "~~~text\nAn old release used `tessl update`.\n") ||
				!strings.HasSuffix(converted, heading+wrapper) || read(t, root, examplePublisherPath) != exampleFleetAfter {
				t.Fatal("retention did not preserve the exact reviewed archive and independent conversion changes")
			}
		})
	}
}

const excludedExampleInput = ".claude/skills/.gitignore"

func TestEnvExampleRetainedWithExcludedTrackedInput(t *testing.T) {
	const marker = "fictional-example-value"
	const example = "# Sample\r\nTESSL_TOKEN=REPLACE_ME\r\nMODE=" + marker
	root, opts := exampleProducer(t, exampleFleet, example)
	put(t, root, excludedExampleInput, "# Synthetic consumer ignores\n", 0o644)
	producerGit(t, root, "add", "--force", "--", excludedExampleInput)
	// The index is regular but the live path is not. It must not be inspected
	// or changed, even to match its staged blob.
	excludedPath := filepath.Join(root, excludedExampleInput)
	if err := os.Remove(excludedPath); err != nil {
		t.Fatal(err)
	}
	const target = "nonexistent-synthetic-target"
	if err := os.Symlink(target, excludedPath); err != nil {
		t.Fatal(err)
	}

	opts.DryRun = true
	preview, err := Convert(opts)
	if err != nil || preview.Wrote || !preview.DryRun || len(preview.Blockers) != 0 {
		t.Fatalf("preview did not allow retention: wrote=%t dry=%t err=%v blockers=%+v", preview.Wrote, preview.DryRun, err, preview.Blockers)
	}
	assertExample(t, root, example)
	if read(t, root, examplePublisherPath) != exampleFleet {
		t.Fatal("preview changed the publisher")
	}
	absent(t, root, ReceiptPath)
	opts.DryRun = false
	applied, err := Convert(opts)
	if err != nil || !applied.Wrote || !reflect.DeepEqual(preview.Changes, applied.Changes) ||
		!reflect.DeepEqual(preview.PublishedFiles, applied.PublishedFiles) {
		t.Fatalf("apply did not match preview: wrote=%t err=%v", applied.Wrote, err)
	}
	for _, report := range []Report{preview, applied} {
		for _, change := range report.Changes {
			if change.Path == envExample || change.Path == excludedExampleInput {
				t.Fatal("retention unexpectedly planned a file edit")
			}
		}
		for _, name := range report.PublishedFiles {
			if name == envExample || name == excludedExampleInput {
				t.Fatal("retention unexpectedly changed publication scope")
			}
		}
		data, err := json.Marshal(report)
		for _, output := range []string{FormatText(report), string(data)} {
			if err != nil || !strings.Contains(output, "excluded from inspection") ||
				!strings.Contains(output, "in .env.example unchanged") ||
				strings.Contains(output, marker) || strings.Contains(output, "REPLACE_ME") {
				t.Fatal("report did not communicate retention without example values")
			}
		}
	}
	assertExample(t, root, example)
	if read(t, root, examplePublisherPath) != exampleFleetAfter {
		t.Fatal("retention prevented the publisher replacement")
	}
	if link, err := os.Readlink(excludedPath); err != nil || link != target {
		t.Fatalf("excluded path changed: %v", err)
	}
	absent(t, root, ".tessl-plugin/plugin.json")
	if replay, err := Convert(opts); err != nil || !replay.Current || replay.Wrote || len(replay.Changes) != 0 {
		t.Fatalf("retained example did not permit inert replay: current=%t wrote=%t err=%v", replay.Current, replay.Wrote, err)
	}
}

func TestEnvExampleExclusionDoesNotHideOtherBlockers(t *testing.T) {
	for _, tc := range []struct{ name, file, body, reason string }{
		{"independent example blocker", envExample, "TESSL_TOKEN=\nTESSL_PATH=synthetic-other\n", "unrelated example entries"},
		{"surviving reference", "support.yaml", "key: \"\\x54ESSL_TOKEN\"\n", tokenSurvives},
		{"independent workflow blocker", ".github/workflows/test.yml", "jobs:\n  test:\n    env:\n      KEY: ${{ secrets.TESSL_TOKEN }}\n", "not the recognized standalone publisher"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, "TESSL_TOKEN=\n")
			put(t, root, excludedExampleInput, "# Synthetic ignores\n", 0o644)
			producerGit(t, root, "add", "--force", "--", excludedExampleInput)
			if tc.body != "" {
				put(t, root, tc.file, tc.body, 0o640)
				producerGit(t, root, "add", "--", tc.file)
			}
			refusedBeforeWrites(t, root, opts, tc.file, tc.reason)
		})
	}
}

func TestEnvExampleUnavailableIndex(t *testing.T) {
	const example = "TESSL_TOKEN=\n"
	const support = "support.yaml"
	for _, tc := range []struct {
		name, body string
		blocked    bool
	}{
		{"known reference blocks", "key: \"\\x54ESSL_TOKEN\"\n", true},
		{"no known reference retains", "key: synthetic\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			put(t, dir, envExample, example, 0o640)
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			file := func(body string, mode uint32) fileState {
				data := []byte(body)
				return fileState{Content: data, Digest: digest(data), Mode: mode}
			}
			exampleState, supportState := file(example, 0o640), file(tc.body, 0o644)
			plan := Plan{
				before: tree{envExample: exampleState, support: supportState, examplePublisherPath: file(exampleFleet, 0o644)},
				after:  tree{envExample: exampleState, support: supportState},
			}
			plan.change(examplePublisherPath, []byte(exampleFleetAfter), 0o644)
			plan.retireExample(root, func([]byte) (int, bool) { return 0, true }, nil,
				[]publisherBinding{{workflow: examplePublisherPath, job: "release", field: "secrets"}},
				exampleHistoricalChangelog{}, func(*os.Root) ([]byte, error) {
					return nil, errors.New("synthetic index evidence unavailable")
				})
			if tc.blocked {
				blockers := plan.Report.Blockers
				if len(blockers) != 1 || blockers[0].Path != support || blockers[0].Reason != tokenSurvives ||
					!reflect.DeepEqual(blockers[0].Lines, []int{1}) {
					t.Fatalf("expected a blocker at %s:1, got %+v", support, blockers)
				}
			} else if len(plan.Report.Blockers) != 0 || len(plan.Report.Notes) != 1 ||
				!strings.Contains(plan.Report.Notes[0], "in .env.example unchanged") ||
				!strings.Contains(plan.Report.Notes[0], "cannot verify the Git index") {
				t.Fatalf("expected retention for unavailable evidence, got %+v", plan.Report)
			}
			if len(plan.changes) != 1 || plan.changes[0].Path != examplePublisherPath ||
				plan.after[envExample].Digest != exampleState.Digest {
				t.Fatal("unavailable evidence must not schedule an example change")
			}
		})
	}
}

func assertExampleRetention(t *testing.T, root string, opts Options, example, reason string, hidden ...string) {
	t.Helper()
	examplePath := filepath.Join(root, envExample)
	before, err := os.Stat(examplePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		if err != nil || report.Wrote == dry || len(report.Blockers) != 0 {
			t.Fatalf("retention failed: dry=%t wrote=%t err=%v blockers=%+v", dry, report.Wrote, err, report.Blockers)
		}
		for _, change := range report.Changes {
			if change.Path == envExample {
				t.Fatal("retention planned an example edit")
			}
		}
		output := FormatText(report)
		if !strings.Contains(output, "in .env.example unchanged") || !strings.Contains(output, reason) {
			t.Fatalf("missing retention reason %q", reason)
		}
		for _, value := range hidden {
			if strings.Contains(output, value) {
				t.Fatal("retention disclosed an example value")
			}
		}
		after, err := os.Stat(examplePath)
		if err != nil || after.Mode() != before.Mode() || read(t, root, envExample) != example {
			t.Fatalf("retention changed the example bytes or mode: %v", err)
		}
		if dry {
			absent(t, root, ReceiptPath)
		}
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
			if wantPath == envExample {
				assertExampleRetention(t, root, opts, "TESSL_TOKEN=\nOTHER=synthetic\n", wantReason)
				return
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
		{"bare mention", "# Sample\nTESSL_TOKEN\nMODE=synthetic-other\n", "cannot isolate", "synthetic-other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, tc.body)
			if tc.name == "nonliteral remainder" || tc.name == "bare mention" {
				assertExampleRetention(t, root, opts, tc.body, tc.reason, tc.hidden)
				return
			}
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

func TestEnvExampleSurvivingOrIndeterminateUse(t *testing.T) {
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
			const example = "TESSL_TOKEN=\n"
			root, opts := exampleProducer(t, exampleFleet, example)
			put(t, root, tc.file, tc.content, 0o644)
			producerGit(t, root, "add", "--", tc.file)
			wantPath := tc.file
			if tc.name == "generated manifest" {
				wantPath = "agent-plugin.yaml"
			}
			if tc.reason == inputUnknown || tc.reason == tokenUnknown && !workflowYAML(tc.file) ||
				tc.name == "opaque input" || tc.name == "tagged configuration" {
				assertExampleRetention(t, root, opts, example, tc.reason)
				return
			}
			refusedBeforeWrites(t, root, opts, wantPath, tc.reason)
			if workflowYAML(tc.file) {
				// Reuse the same workflow without a cleanup candidate. The
				// independent check must refuse both preview and apply.
				withoutExample, opts := exampleProducer(t, exampleFleet, "")
				put(t, withoutExample, tc.file, tc.content, 0o644)
				refusedBeforeWrites(t, withoutExample, opts, wantPath, tc.reason)
				retainedExample, opts := exampleProducer(t, exampleFleet, "# Sample\nTESSL_TOKEN\n")
				put(t, retainedExample, tc.file, tc.content, 0o644)
				refusedBeforeWrites(t, retainedExample, opts, wantPath, tc.reason)
			}
			opts.DryRun = true
			report, _ := Convert(opts)
			for _, blocker := range report.Blockers {
				if blocker.Path == wantPath && (len(blocker.Lines) != 0 || strings.Contains(blocker.Reason, "planned line")) {
					return
				}
			}
			t.Fatal("no actionable location for surviving or indeterminate use")
		})
	}
}

func TestSurvivingWorkflowReferenceWithoutExample(t *testing.T) {
	const workflow = ".github/workflows/test.yml"
	// Lowercase references reach the decoded-scalar check without the earlier
	// uppercase Tessl environment classifier claiming the workflow.
	for _, tc := range []struct{ name, content, reason string }{
		{"direct key", "    env:\n      tessl_token: synthetic\n      OTHER: tessl_token\n", tokenSurvives},
		{"escaped direct value", "    steps:\n      - run: \": \\x74essl_token\"\n", tokenSurvives},
		{"earlier expression", "    env:\n      FIRST: ${{ toJSON(secrets) }}\n      tessl_token: synthetic\n", tokenUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, "")
			put(t, root, workflow, "jobs:\n  test:\n    runs-on: ubuntu-latest\n"+tc.content, 0o644)
			producerGit(t, root, "add", "--", workflow)
			before := treeAt(t, root)
			for _, dry := range []bool{true, false} {
				opts.DryRun = dry
				report, err := Convert(opts)
				var refusal *Error
				if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || report.Wrote {
					t.Fatalf("dry-run=%t: expected refusal without writes, got %+v, %v", dry, report, err)
				}
				if blockers := report.Blockers; len(blockers) != 1 || blockers[0].Path != workflow ||
					blockers[0].Reason != tc.reason || !reflect.DeepEqual(blockers[0].Lines, []int{5}) {
					t.Fatalf("dry-run=%t: expected only %s:5 with reason %q, got %+v", dry, workflow, tc.reason, blockers)
				}
				if !matches(before, treeAt(t, root)) {
					t.Fatalf("dry-run=%t: refusal changed source", dry)
				}
				absent(t, root, ReceiptPath)
			}
		})
	}
}

func TestSurvivingWorkflowReferenceWithOtherBlockedWorkflow(t *testing.T) {
	root, opts := exampleProducer(t, exampleFleet, "")
	const review = ".github/workflows/review.yml"
	const test = ".github/workflows/test.yml"
	put(t, root, review, "jobs:\n  review:\n    steps:\n      - run: tessl review\n", 0o644)
	put(t, root, test, "jobs:\n  test:\n    env:\n      KEY: ${{ secrets.tessl_token }}\n", 0o644)
	refusedBeforeWrites(t, root, opts, test, tokenSurvives)
}

func TestEnvExampleRetainsOnUnprovenProcessInput(t *testing.T) {
	const script = "import os\nprint(getattr(os, 'get' + 'env')('TES' + 'SL_TOKEN'))\n"
	const example = "TESSL_TOKEN=\n"
	for _, name := range []string{"consumer.py", "consumer.txt", "consumer"} {
		t.Run(name, func(t *testing.T) {
			root, opts := exampleProducer(t, exampleFleet, example)
			put(t, root, name, script, 0o644)
			producerGit(t, root, "add", "--", name)
			assertExampleRetention(t, root, opts, example, inputUnknown)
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
			case "no usable index":
				if err := os.Remove(filepath.Join(root, ".git", "index")); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "executable example" {
				refusedBeforeWrites(t, root, opts, tc.path, tc.reason)
			} else {
				assertExampleRetention(t, root, opts, "TESSL_TOKEN=\n", tc.reason)
			}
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
	t.Setenv("GIT_INDEX_FILE", index)
	if producerGit(t, root, "ls-files", "--", protected) != "" {
		t.Fatal("alternate index must hide the protected path")
	}
	assertExampleRetention(t, root, opts, "TESSL_TOKEN=\n", "unset GIT_INDEX_FILE")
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
	opts.DryRun = true
	if report, err := Convert(opts); err != nil || report.Wrote || !strings.Contains(FormatText(report), "excluded from inspection") {
		t.Fatalf("primary checkout did not retain the example: wrote=%t err=%v", report.Wrote, err)
	}
	opts.PackageRoot = linked
	opts.DryRun = false
	if report, err := Convert(opts); err != nil || !report.Wrote {
		t.Fatalf("linked checkout did not use its own index: wrote=%t err=%v", report.Wrote, err)
	}
	if read(t, linked, envExample) != "" {
		t.Fatal("linked checkout did not retire the placeholder")
	}
	assertExample(t, root, "TESSL_TOKEN=\n")
}
