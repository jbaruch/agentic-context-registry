package producerconvert

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/fleettest"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// ffaCaller is frequent-flyer-advocate 142babbb .github/workflows/publish.yml,
// byte-identical; provenance is in cmd/acr/fixture-provenance.md.
func ffaCaller(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "..", "cmd", "acr", "testdata", "ffa-142babbb-publish.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func fleetFixture(t *testing.T, workflow string) (string, Options) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	put(t, root, ".tessl-plugin/plugin.json", `{"name":"jbaruch/frequent-flyer-advocate","version":"0.9.40","description":"Trips","author":{"name":"Author"},"license":"MIT","skills":["skills/track"]}`+"\n", 0o644)
	put(t, root, "skills/track/SKILL.md", "# Track\nTrack flights.\n", 0o644)
	put(t, root, "CHANGELOG.md", "# Changelog\n\n## 0.9.40 — 2026-11-01\n\n- Earlier change\n", 0o644)
	put(t, root, ".github/scripts/pre-publish-gate.sh", "#!/usr/bin/env bash\nset -euo pipefail\npython3 -m unittest discover -s tests\n", 0o755)
	put(t, root, ".github/workflows/publish.yml", workflow, 0o644)
	// 0.9.40 is Tessl-released (manifest and CHANGELOG), so the first ACR release takes the next version.
	return root, Options{PackageRoot: root, Repository: "https://github.com/jbaruch/frequent-flyer-advocate", PackageVersion: "0.9.41"}
}

// The frozen FFA caller after translation: only the publisher reference, the
// forwarded secret (with its comment), the review-only input and the new
// acr-version differ.
func ffaTranslated(t *testing.T) string {
	t.Helper()
	want := ffaCaller(t)
	for _, edit := range [][2]string{
		{"jbaruch/coding-policy/.github/workflows/publish-plugin.yml@af116ebf18a7c46a672bf176064908736bc8ac28", "jbaruch/agentic-context-registry/.github/workflows/publish-from-branch.yml@" + fleetPublisherPin},
		{"    # Forward only the token the reusable workflow declares (not `inherit`).\n    secrets:\n      TESSL_TOKEN: ${{ secrets.TESSL_TOKEN }}\n", ""},
		{"      skill-review-credit-outage: skip\n", ""},
		{"      pre-publish-script: .github/scripts/pre-publish-gate.sh", "      pre-publish-script: .github/scripts/pre-publish-gate.sh\n      acr-version: '" + fleetPublisherPin + "'\n"},
	} {
		if strings.Count(want, edit[0]) != 1 {
			t.Fatalf("frozen caller lacks %q", edit[0])
		}
		want = strings.Replace(want, edit[0], edit[1], 1)
	}
	return want
}

func refusedBeforeWrites(t *testing.T, root string, opts Options, name, reason string) {
	t.Helper()
	before := treeAt(t, root)
	for _, dry := range []bool{true, false} {
		opts.DryRun = dry
		report, err := Convert(opts)
		var refusal *Error
		if !errors.As(err, &refusal) || refusal.Code != "unsupported_semantic_conversion" || report.Wrote {
			t.Fatalf("unproven workflow accepted: %+v %v", report, err)
		}
		found := false
		for _, blocker := range report.Blockers {
			if blocker.Path == name && strings.Contains(blocker.Reason, reason) {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing blocker %s %q: %+v", name, reason, report.Blockers)
		}
		if !matches(before, treeAt(t, root)) {
			t.Fatal("refusal changed source")
		}
		absent(t, root, ReceiptPath)
	}
}

func TestFleetPublisherSupportsConvertedSchema(t *testing.T) {
	root, opts := fleetFixture(t, ffaCaller(t))
	put(t, root, ".tesslignore", "skills/track/local.txt\n", 0o644)
	put(t, root, "skills/track/local.txt", "excluded\n", 0o644)
	if _, err := Convert(opts); err != nil {
		t.Fatal(err)
	}
	value, err := manifest.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	workflow := read(t, root, ".github/workflows/publish.yml")
	if value.SchemaVersion != 4 || !strings.Contains(workflow, "publish-from-branch.yml@"+fleetPublisherPin+"\n") ||
		!strings.Contains(workflow, "acr-version: '"+fleetPublisherPin+"'\n") {
		t.Fatalf("expected a pinned publisher for a schema-4 exclude, got schema %d and workflow:\n%s", value.SchemaVersion, workflow)
	}
	validate := exec.Command("go", "run", "./cmd/acr", "validate", root, "--json")
	validate.Dir = fleettest.Checkout(t, fleetPublisherPin)
	if output, err := validate.CombinedOutput(); err != nil {
		t.Fatalf("publisher %s rejected the converted manifest: %v\n%s", fleetPublisherPin, err, output)
	}
}

func TestFleetCallerTranslation(t *testing.T) {
	root, opts := fleetFixture(t, ffaCaller(t))
	report, err := Convert(opts)
	if err != nil || !report.Wrote || len(report.Blockers) != 0 {
		t.Fatalf("convert=%+v %v", report, err)
	}
	if got := read(t, root, ".github/workflows/publish.yml"); got != ffaTranslated(t) {
		t.Fatalf("translated caller:\n%s", got)
	}
	absent(t, root, ".tessl-plugin/plugin.json")
	absent(t, root, publishWorkflowPath)
	if report.Version != "0.9.41" || !strings.Contains(read(t, root, "agent-plugin.yaml"), "\nversion: 0.9.41\n") {
		t.Fatalf("first ACR version %s:\n%s", report.Version, read(t, root, "agent-plugin.yaml"))
	}
	notes := strings.Join(report.Notes, "\n")
	for _, want := range []string{"original triggers, permissions, CHANGELOG stamping and auto-bump", "--package-version", "skill review are not carried over", "skill-review-credit-outage is removed"} {
		if !strings.Contains(notes, want) {
			t.Fatalf("notes lack %q: %s", want, notes)
		}
	}

	// A secrets: inherit caller, the fleet's documented form, translates the
	// same way, and an explicit auto-bump is dropped as the default it is.
	inherit := strings.Replace(ffaCaller(t), "    secrets:\n      TESSL_TOKEN: ${{ secrets.TESSL_TOKEN }}\n", "    secrets: inherit\n", 1)
	inherit = strings.Replace(inherit, "      stamp-changelog: true\n", "      stamp-changelog: true\n      publish-mode: auto-bump\n", 1)
	root, opts = fleetFixture(t, inherit)
	if report, err := Convert(opts); err != nil || !report.Wrote {
		t.Fatalf("inherit=%+v %v", report, err)
	}
	if got := read(t, root, ".github/workflows/publish.yml"); got != ffaTranslated(t) {
		t.Fatalf("inherit caller:\n%s", got)
	}
}

// The fleet commits each published version back to the manifest and auto-bumps
// past the registry's latest, so a first ACR release at or below the manifest
// version or a CHANGELOG release heading would reuse a Tessl version.
func TestFleetFirstReleaseCannotReuseTesslVersion(t *testing.T) {
	for name, test := range map[string]struct{ version, changelog, released string }{
		"manifest-version":          {version: "", released: "0.9.40"},
		"explicit-manifest-version": {version: "0.9.40", released: "0.9.40"},
		"below-manifest":            {version: "0.9.39", released: "0.9.40"},
		"below-changelog-heading":   {version: "0.9.41", changelog: "# Changelog\n\n## [0.9.43] - 2026-11-20\n\n## 0.9.40 — 2026-11-01\n", released: "0.9.43"},
	} {
		t.Run(name, func(t *testing.T) {
			root, opts := fleetFixture(t, ffaCaller(t))
			opts.PackageVersion = test.version
			if test.changelog != "" {
				put(t, root, "CHANGELOG.md", test.changelog, 0o644)
			}
			refusedBeforeWrites(t, root, opts, ".github/workflows/publish.yml", "would reuse Tessl-released version "+test.released+":")
		})
	}
	root, opts := fleetFixture(t, ffaCaller(t))
	opts.PackageVersion = "0.9.44"
	put(t, root, "CHANGELOG.md", "# Changelog\n\n## [0.9.43] - 2026-11-20\n", 0o644)
	if report, err := Convert(opts); err != nil || !report.Wrote || report.Version != "0.9.44" {
		t.Fatalf("above every release=%+v %v", report, err)
	}
}

func TestFleetSiblingJobSurvivesByteForByte(t *testing.T) {
	sibling := "  test:\n    # independent\n    runs-on: ubuntu-latest\n    steps:\n      - run: ./tests/run.sh\n"
	for name, workflow := range map[string]string{
		"after":  ffaCaller(t) + "\n" + sibling,
		"before": strings.Replace(ffaCaller(t), "jobs:\n", "jobs:\n"+sibling, 1),
	} {
		t.Run(name, func(t *testing.T) {
			root, opts := fleetFixture(t, workflow)
			if report, err := Convert(opts); err != nil || !report.Wrote {
				t.Fatalf("convert=%+v %v", report, err)
			}
			got := read(t, root, ".github/workflows/publish.yml")
			if !strings.Contains(got, sibling) || !strings.Contains(got, "publish-from-branch.yml@"+fleetPublisherPin) {
				t.Fatalf("sibling lost:\n%s", got)
			}
		})
	}
}

func TestFleetUnprovenShapesRefuseBeforeWrites(t *testing.T) {
	ffa := ffaCaller(t)
	edit := func(from, to string) string {
		if !strings.Contains(ffa, from) {
			t.Fatalf("fixture lacks %q", from)
		}
		return strings.Replace(ffa, from, to, 1)
	}
	for _, tc := range []struct{ name, workflow, reason string }{
		// Stamping and auto-bump: only literal inputs with proven meaning.
		{"stamp-expression", edit("stamp-changelog: true", "stamp-changelog: ${{ github.ref == 'refs/heads/main' }}"), "must be a one-line literal"},
		{"stamp-string", edit("stamp-changelog: true", "stamp-changelog: 'true'"), "literal boolean"},
		{"publish-mode-as-is", edit("      stamp-changelog: true\n", "      stamp-changelog: true\n      publish-mode: as-is\n"), "only the default auto-bump"},
		{"publish-mode-expression", edit("      stamp-changelog: true\n", "      stamp-changelog: true\n      publish-mode: ${{ inputs.mode }}\n"), "must be a one-line literal"},
		// Branch-dependent conditions and job options.
		{"job-if", edit("  publish:\n", "  publish:\n    if: github.ref == 'refs/heads/main'\n"), "conditions or options"},
		{"job-needs", edit("  publish:\n", "  publish:\n    needs: test\n"), "conditions or options"},
		{"tag-trigger", edit("    branches:\n      - main\n", "    tags: ['v*']\n"), "push to named branches"},
		{"pull-request-trigger", edit("on:\n", "on:\n  pull_request:\n"), "no proven translation"},
		{"dependent-job", ffa + "\n  after:\n    needs: publish\n    runs-on: ubuntu-latest\n    steps:\n      - run: echo done\n", "depends on fleet job"},
		// Flow-style YAML that line edits cannot prove.
		{"flow-jobs", "on:\n  push:\n    branches: [main]\npermissions: {contents: write, id-token: write}\njobs: {publish: {uses: jbaruch/coding-policy/.github/workflows/publish-plugin.yml@af116ebf18a7c46a672bf176064908736bc8ac28, with: {stamp-changelog: true}}, test: {runs-on: ubuntu-latest, steps: [{run: ./t.sh}]}}\n", "block-style jobs"},
		{"flow-job", "on:\n  push:\n    branches: [main]\npermissions: {contents: write, id-token: write}\njobs:\n  publish: {uses: jbaruch/coding-policy/.github/workflows/publish-plugin.yml@af116ebf18a7c46a672bf176064908736bc8ac28, with: {stamp-changelog: true}}\n", "conditions or options"},
		{"flow-with", ffa[:strings.Index(ffa, "    with:\n")] + "    with: {stamp-changelog: true}\n", "block-style with map"},
		// OIDC capability the fleet run had.
		{"no-id-token", edit("  id-token: write\n", ""), "id-token: write"},
		{"read-contents", edit("  contents: write\n", "  contents: read\n"), "contents: write"},
		// Pre-publish effects need a committed script.
		{"missing-script", edit(".github/scripts/pre-publish-gate.sh", ".github/scripts/absent.sh"), "committed regular file"},
		{"script-expression", edit(".github/scripts/pre-publish-gate.sh", "${{ vars.GATE }}"), "one-line literal"},
		// Unread contract revisions, inputs and secrets.
		{"other-revision", edit("@af116ebf18a7c46a672bf176064908736bc8ac28", "@main"), "reviewed revision"},
		{"unknown-input", edit("      stamp-changelog: true\n", "      stamp-changelog: true\n      skills-dir: plugins\n"), "skills-dir has no proven translation"},
		{"extra-secret", edit("      TESSL_TOKEN: ${{ secrets.TESSL_TOKEN }}\n", "      TESSL_TOKEN: ${{ secrets.TESSL_TOKEN }}\n      OTHER: ${{ secrets.OTHER }}\n"), "beyond TESSL_TOKEN"},
		{"workflow-env", edit("jobs:\n", "env:\n  A: b\njobs:\n"), "unknown workflow-level logic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := fleetFixture(t, tc.workflow)
			refusedBeforeWrites(t, root, opts, ".github/workflows/publish.yml", tc.reason)
		})
	}
}

// Routing reads decoded uses values; comments and strings never select a translator.
func TestPublisherRoutingIgnoresCommentsAndStrings(t *testing.T) {
	t.Run("fleet-with-patch-comment", func(t *testing.T) {
		root, opts := fleetFixture(t, strings.Replace(ffaCaller(t), "jobs:\n", "# Formerly tesslio/patch-version-publish@v1\njobs:\n", 1))
		if report, err := Convert(opts); err != nil || !report.Wrote {
			t.Fatalf("convert=%+v %v", report, err)
		}
		if got := read(t, root, ".github/workflows/publish.yml"); !strings.Contains(got, "publish-from-branch.yml@"+fleetPublisherPin) {
			t.Fatalf("fleet translator not selected:\n%s", got)
		}
		absent(t, root, publishWorkflowPath)
	})
	t.Run("patch-with-fleet-comment", func(t *testing.T) {
		root, opts := fixture(t)
		put(t, root, ".github/workflows/publish.yml", "# Not jbaruch/coding-policy/.github/workflows/publish-plugin.yml@af116ebf18a7c46a672bf176064908736bc8ac28\n"+fixturePublisher+independentTestJob, 0o644)
		if report, err := Convert(opts); err != nil || !report.Wrote {
			t.Fatalf("convert=%+v %v", report, err)
		}
		if read(t, root, publishWorkflowPath) != publishWorkflow {
			t.Fatal("patch translator not selected")
		}
	})
	t.Run("strings-only", func(t *testing.T) {
		workflow := "on:\n  push:\n    branches: [main]\njobs:\n  note:\n    runs-on: ubuntu-latest\n    env:\n      A: jbaruch/coding-policy/.github/workflows/publish-plugin.yml@af116ebf18a7c46a672bf176064908736bc8ac28\n      B: tesslio/patch-version-publish@v1\n    steps:\n      - run: echo note\n"
		root, opts := fleetFixture(t, workflow)
		refusedBeforeWrites(t, root, opts, ".github/workflows/publish.yml", "not the recognized standalone publisher")
	})
	t.Run("both", func(t *testing.T) {
		root, opts := fleetFixture(t, ffaCaller(t)+"\n  legacy:\n    runs-on: ubuntu-latest\n    steps:\n      - uses: tesslio/patch-version-publish@v1\n")
		refusedBeforeWrites(t, root, opts, ".github/workflows/publish.yml", "not the recognized standalone publisher")
	})
}

// The patch translator's line removal is refused when a flow-style jobs map
// would lose or corrupt an independent job.
func TestPatchTranslatorFlowStyleJobs(t *testing.T) {
	flow := "name: Publish\npermissions:\n  contents: write\non:\n  push:\n    branches: [main]\njobs: {publish: {runs-on: ubuntu-latest, steps: [{uses: actions/checkout@v4}, {uses: tesslio/patch-version-publish@v1, with: {token: '${{ secrets.TESSL_TOKEN }}', path: plugins/orbit}}]}, test: {runs-on: ubuntu-latest, steps: [{run: ./tests/run.sh}]}}\n"
	if out, _, err := translateWorkflow([]byte(flow), "plugins/orbit"); err == nil {
		t.Fatalf("flow-style jobs accepted: %s", out)
	}
	root, opts := fixture(t)
	put(t, root, ".github/workflows/publish.yml", flow, 0o644)
	refusedBeforeWrites(t, root, opts, ".github/workflows/publish.yml", "unsupported Tessl workflow")
	// Block style keeps the sibling job byte for byte.
	out, _, err := translateWorkflow([]byte(fixturePublisher+independentTestJob), "plugins/orbit")
	if err != nil || !strings.HasSuffix(string(out), "jobs:\n"+independentTestJob) {
		t.Fatalf("block sibling=%s %v", out, err)
	}
}
