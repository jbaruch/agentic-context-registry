package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// fleetPin is the merged ACR commit the shipped CLI pins translated callers to.
const fleetPin = "1a80595d89fba49b5bae626f8b537633216d816d"

// pinnedDay and pinnedClock run the release script with its UTC clock fixed
// one second before midnight, so a day rollover mid-test cannot change the
// stamped CHANGELOG dates.
const pinnedDay = "2026-11-20"

const pinnedClock = `import datetime, runpy, sys
class Pinned(datetime.datetime):
    @classmethod
    def now(cls, tz=None):
        return cls(2026, 11, 20, 23, 59, 59, tzinfo=datetime.timezone.utc).astimezone(tz)
datetime.datetime = Pinned
sys.argv = sys.argv[1:]
runpy.run_path(sys.argv[0], run_name="__main__")
`

// A shallow CI checkout may lack the publisher object. Fetch only the
// workflow's exact pin into the disposable clone in that case.
func fleetPublisherCheckout(t *testing.T) string {
	t.Helper()
	publisher := t.TempDir()
	source, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	journeyGit(t, publisher, "clone", "--quiet", "--shared", "--no-checkout", source, ".")
	if exec.Command("git", "-C", publisher, "cat-file", "-e", fleetPin+"^{commit}").Run() != nil {
		journeyGit(t, publisher, "fetch", "--quiet", "--depth=1", "https://github.com/jbaruch/agentic-context-registry.git", fleetPin)
	}
	journeyGit(t, publisher, "checkout", "--quiet", "--detach", fleetPin)
	return publisher
}

// TestFleetCallerConvertsAndPublishesEndToEnd converts the frozen
// frequent-flyer-advocate 142babbb caller (testdata, provenance in
// fixture-provenance.md) over synthetic package history, then runs the
// translated workflow's release script with the shipped publisher against a
// bare remote and the fixture GitHub. Tessl-era files besides the workflow
// are synthetic: only the caller was frozen.
func TestFleetCallerConvertsAndPublishesEndToEnd(t *testing.T) {
	const target = "jbaruch/frequent-flyer-advocate"
	frozen, err := os.ReadFile(filepath.Join("testdata", "ffa-142babbb-publish.yml"))
	if err != nil {
		t.Fatal(err)
	}
	binary := journeyBuiltBinary(t)
	publisher := fleetPublisherCheckout(t)
	bin := t.TempDir()
	// Route the pinned CLI's GitHub requests to the same local release fixture.
	bridge, err := os.ReadFile(filepath.Join("testdata", "fleet_github.go"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(publisher, "cmd", "acr", "fleet_github.go"), bridge, 0o644); err != nil {
		t.Fatal(err)
	}
	build := exec.Command("go", "build", "-o", filepath.Join(bin, "acr"), "./cmd/acr")
	build.Dir = publisher
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build publisher %s: %v\n%s", fleetPin, err, output)
	}
	github := newJourneyGitHub(t)
	project := newJourneyProject(t, github)
	base := t.TempDir()
	remote, root := filepath.Join(base, "remote.git"), filepath.Join(base, "ffa")
	journeyGit(t, base, "init", "--quiet", "--bare", "-b", "main", remote)
	journeyGit(t, base, "init", "--quiet", "-b", "main", root)
	files := map[string]string{
		".tessl-plugin/plugin.json":           `{"name":"jbaruch/frequent-flyer-advocate","version":"0.9.40","description":"Frequent flyer advocacy","author":{"name":"Baruch"},"license":"MIT","skills":["skills/track"]}` + "\n",
		"skills/track/SKILL.md":               "---\nname: track\ndescription: Track status-qualifying flights.\n---\n# Track\n",
		".tesslignore":                        "skills/track/local.txt\n",
		"skills/track/local.txt":              "excluded\n",
		"CHANGELOG.md":                        "# Changelog\n\n## 0.9.40 — 2026-11-10\n\n- Earlier fix (#55)\n",
		".gitignore":                          "__pycache__/\n",
		"tests/test_track.py":                 "import unittest\n\n\nclass Track(unittest.TestCase):\n    def test_ok(self):\n        self.assertTrue(True)\n",
		".github/scripts/pre-publish-gate.sh": "#!/usr/bin/env bash\nset -euo pipefail\npython3 -m unittest discover -s tests -q\n",
		".github/workflows/publish.yml":       string(frozen),
	}
	for name, body := range files {
		filename := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	journeyGit(t, root, "add", "-A")
	journeyGit(t, root, "commit", "--quiet", "-m", "Tessl-era plugin")
	journeyGit(t, root, "remote", "add", "origin", remote)

	// Convert through the shipped CLI. The manifest and CHANGELOG show 0.9.40
	// as Tessl-released, so keeping it as the first ACR version is refused
	// before any write.
	journeyGit(t, root, "checkout", "--quiet", "-b", "acr")
	migrate := []string{"migrate", "tessl-plugin", root, "--acr-only", "--repository", "https://github.com/" + target, "--json"}
	stdout, stderr, exit := hostileRunBinary(t, binary, project.stateHome, strings.NewReader(""), migrate...)
	if exit == 0 || !strings.Contains(stderr, "would reuse Tessl-released version 0.9.40") || journeyGit(t, root, "status", "--porcelain") != "" {
		t.Fatalf("migrate reusing 0.9.40 exit=%d status=%q\n%s", exit, journeyGit(t, root, "status", "--porcelain"), stderr)
	}
	stdout, stderr, exit = hostileRunBinary(t, binary, project.stateHome, strings.NewReader(""), append(migrate, "--package-version", "0.9.41")...)
	if exit != 0 || journeyResult(t, stdout)["wrote"] != true {
		t.Fatalf("migrate exit=%d\n%s\n%s", exit, stdout, stderr)
	}
	// Keep the exclude fixture on the highest schema the converter emits.
	converted, err := manifest.Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if converted.SchemaVersion != 4 {
		t.Fatalf("expected schema 4 for the converted exclude, got %d", converted.SchemaVersion)
	}
	want := string(frozen)
	for _, edit := range [][2]string{
		{"jbaruch/coding-policy/.github/workflows/publish-plugin.yml@af116ebf18a7c46a672bf176064908736bc8ac28", "jbaruch/agentic-context-registry/.github/workflows/publish-from-branch.yml@" + fleetPin},
		{"    # Forward only the token the reusable workflow declares (not `inherit`).\n    secrets:\n      TESSL_TOKEN: ${{ secrets.TESSL_TOKEN }}\n", ""},
		{"      skill-review-credit-outage: skip\n", ""},
		{"pre-publish-gate.sh", "pre-publish-gate.sh\n      acr-version: '" + fleetPin + "'\n"},
	} {
		want = strings.Replace(want, edit[0], edit[1], 1)
	}
	translated, err := os.ReadFile(filepath.Join(root, ".github/workflows/publish.yml"))
	if err != nil || string(translated) != want {
		t.Fatalf("translated caller %v:\n%s", err, translated)
	}
	journeyGit(t, root, "add", "-A")
	journeyGit(t, root, "commit", "--quiet", "-m", "Convert to ACR")
	journeyGit(t, root, "checkout", "--quiet", "main")
	journeyGit(t, root, "merge", "--quiet", "--no-ff", "acr", "-m", "Merge pull request #57 from jbaruch/acr\n\nMigrate publication to ACR")
	journeyGit(t, root, "push", "--quiet", "origin", "main")

	// The translated job's inputs drive the release script, as the workflow does.
	script := filepath.Join(publisher, "scripts", "publish-from-branch.py")
	github.AttachRemote(target, remote)
	publish := func() map[string]string {
		t.Helper()
		source := journeyGit(t, root, "rev-parse", "HEAD")
		command := exec.Command("python3", "-I", "-c", pinnedClock, script)
		command.Dir = root
		command.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			journeySubprocessEndpoint+"="+github.Endpoint(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GITHUB_REF_TYPE=branch", "GITHUB_REF_NAME=main", "GITHUB_SHA="+source,
			"STAMP_CHANGELOG=true", "PRE_PUBLISH_SCRIPT=.github/scripts/pre-publish-gate.sh")
		output, err := command.Output()
		if err != nil {
			var detail []byte
			if exitError, ok := err.(*exec.ExitError); ok {
				detail = exitError.Stderr
			}
			t.Fatalf("release script: %v\n%s\n%s", err, output, detail)
		}
		var result map[string]string
		if err := json.Unmarshal(output, &result); err != nil {
			t.Fatalf("result %q: %v", output, err)
		}
		commit := result["commit"]
		if parent := journeyGit(t, root, "rev-parse", commit+"^"); parent != source {
			t.Fatalf("bookkeeping parent %s, want %s", parent, source)
		}
		if author := journeyGit(t, root, "log", "-1", "--format=%an", commit); author != "github-actions[bot]" {
			t.Fatalf("bookkeeping author %s", author)
		}
		for _, name := range strings.Fields(journeyGit(t, root, "diff", "--name-only", source, commit)) {
			if name != "CHANGELOG.md" && name != "agent-plugin.yaml" {
				t.Fatalf("bookkeeping changed %s", name)
			}
		}
		if journeyGit(t, remote, "rev-parse", "refs/heads/main") != commit || journeyGit(t, remote, "rev-parse", "refs/tags/"+result["tag"]+"^{commit}") != commit {
			t.Fatalf("remote does not hold %v", result)
		}
		journeyGit(t, root, "merge", "--quiet", "--ff-only", commit)
		return result
	}
	// First ACR release: no v* tag yet, so the migrated manifest version, the
	// one the fleet's auto-bump would publish after Tessl's 0.9.40.
	first := publish()
	if first["tag"] != "v0.9.41" {
		t.Fatalf("first=%v", first)
	}
	if changelog := journeyGit(t, root, "show", first["commit"]+":CHANGELOG.md"); changelog != "# Changelog\n\n## 0.9.41 — "+pinnedDay+"\n\n- Migrate publication to ACR (#57)\n\n## 0.9.40 — 2026-11-10\n\n- Earlier fix (#55)" {
		t.Fatalf("first changelog:\n%s", changelog)
	}

	// The next merge auto-bumps from the tag and stamps only its own change.
	journeyGit(t, root, "checkout", "--quiet", "-b", "next")
	if err := os.WriteFile(filepath.Join(root, "skills/track/SKILL.md"), []byte("---\nname: track\ndescription: Track status-qualifying flights and segments.\n---\n# Track\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	journeyGit(t, root, "commit", "--quiet", "-am", "Track segments")
	journeyGit(t, root, "checkout", "--quiet", "main")
	journeyGit(t, root, "merge", "--quiet", "--no-ff", "next", "-m", "Merge pull request #58 from jbaruch/next\n\nTrack segments")
	journeyGit(t, root, "push", "--quiet", "origin", "main")
	second := publish()
	if second["tag"] != "v0.9.42" {
		t.Fatalf("second=%v", second)
	}
	if manifest := journeyGit(t, root, "show", second["commit"]+":agent-plugin.yaml"); !strings.Contains(manifest, "\nversion: 0.9.42\n") {
		t.Fatalf("manifest:\n%s", manifest)
	}
	if changelog := journeyGit(t, root, "show", second["commit"]+":CHANGELOG.md"); !strings.HasPrefix(changelog, "# Changelog\n\n## 0.9.42 — "+pinnedDay+"\n\n- Track segments (#58)\n\n## 0.9.41 — "+pinnedDay+"\n\n- Migrate publication to ACR (#57)\n\n## 0.9.40 — 2026-11-10\n") {
		t.Fatalf("second changelog:\n%s", changelog)
	}

	releases := github.Repository(target).Releases
	if len(releases) != 2 {
		t.Fatalf("releases=%+v", releases)
	}
	for index, result := range []map[string]string{first, second} {
		release := releases[index]
		if release.Draft || release.Tag != result["tag"] || release.Target != result["commit"] || len(release.Assets) != 3 {
			t.Fatalf("release %d=%+v, want %v", index, release, result)
		}
	}
}
