package publishapp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestPublishFromBranchWorkflowContract(t *testing.T) {
	t.Parallel()
	contents, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "publish-from-branch.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		On struct {
			WorkflowCall struct {
				Inputs map[string]struct {
					Type     string `yaml:"type"`
					Required bool   `yaml:"required"`
					Default  any    `yaml:"default"`
				} `yaml:"inputs"`
			} `yaml:"workflow_call"`
		} `yaml:"on"`
		Permissions map[string]string `yaml:"permissions"`
		Concurrency map[string]any    `yaml:"concurrency"`
		Jobs        map[string]struct {
			RunsOn string `yaml:"runs-on"`
			Steps  []struct {
				Uses string            `yaml:"uses"`
				Run  string            `yaml:"run"`
				Env  map[string]string `yaml:"env"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(contents, &workflow); err != nil {
		t.Fatal(err)
	}
	inputs := workflow.On.WorkflowCall.Inputs
	if len(inputs) != 5 || !inputs["acr-version"].Required || inputs["acr-version"].Default != nil ||
		inputs["stamp-changelog"].Type != "boolean" || inputs["stamp-changelog"].Default != false ||
		inputs["pre-publish-script"].Default != "" || inputs["python-version"].Default != "" ||
		inputs["runner-labels"].Type != "string" || inputs["runner-labels"].Default != `["ubuntu-latest"]` {
		t.Fatalf("inputs = %#v", inputs)
	}
	// The fleet publisher's own permissions and concurrency, nothing more.
	if !reflect.DeepEqual(workflow.Permissions, map[string]string{"contents": "write", "id-token": "write"}) {
		t.Fatalf("permissions = %#v", workflow.Permissions)
	}
	if !reflect.DeepEqual(workflow.Concurrency, map[string]any{"group": "publish-plugin-${{ github.repository }}", "cancel-in-progress": false}) {
		t.Fatalf("concurrency = %#v", workflow.Concurrency)
	}
	if workflow.Jobs["publish"].RunsOn != "${{ fromJSON(inputs.runner-labels) }}" {
		t.Fatalf("runs-on = %q", workflow.Jobs["publish"].RunsOn)
	}
	pinned := regexp.MustCompile(`^[^@]+@[0-9a-f]{40}$`)
	runs := 0
	for _, step := range workflow.Jobs["publish"].Steps {
		if step.Uses != "" && !pinned.MatchString(step.Uses) {
			t.Errorf("action is not SHA-pinned: %q", step.Uses)
		}
		if strings.Contains(step.Run, "publish-from-branch.py") {
			runs++
			if step.Env["GH_TOKEN"] != "${{ github.token }}" {
				t.Errorf("publish env = %#v", step.Env)
			}
		}
	}
	if runs != 1 || !strings.Contains(string(contents), `rev-parse HEAD)" != "${ACR_VERSION}"`) {
		t.Fatal("workflow must verify the fetched ACR commit and run the release script once")
	}
	raw := string(contents)
	if strings.Contains(raw, "pull_request") || strings.Contains(raw, "secrets") {
		t.Fatal("workflow exposes a forbidden trigger or secrets")
	}
}

// branchRun is one checkout of a bare remote, ready for the release script.
type branchRun struct {
	t       *testing.T
	remote  string
	work    string
	scratch string
	env     []string
}

func branchGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = dir
	command.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Dev", "GIT_AUTHOR_EMAIL=dev@example.test", "GIT_COMMITTER_NAME=Dev", "GIT_COMMITTER_EMAIL=dev@example.test", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, output)
	}
	return strings.TrimSpace(string(output))
}

const stubACR = `#!/bin/sh
set -eu
version=$(sed -n 's/^version: *"\{0,1\}\([0-9.]*\).*/\1/p' agent-plugin.yaml)
echo "$1 $(git rev-parse HEAD) $(git tag --points-at HEAD | tr '\n' ' ')" >> "$STUB_LOG"
if [ "$1" = validate ]; then
  printf '{"ok":true,"result":{"name":"example/demo","version":"%s"}}\n' "${STUB_VERSION:-$version}"
else
  printf '{"ok":true,"result":{"tag":"v%s"}}\n' "$version"
fi
`

func newBranchRun(t *testing.T) *branchRun {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Fatal("python3 >= 3.9 is required: ", err)
	}
	base := t.TempDir()
	run := &branchRun{t: t, remote: filepath.Join(base, "remote.git"), work: filepath.Join(base, "work"), scratch: base}
	branchGit(t, base, "init", "--quiet", "--bare", "-b", "main", run.remote)
	branchGit(t, base, "init", "--quiet", "-b", "main", run.work)
	run.write("agent-plugin.yaml", "schemaVersion: 1\nname: example/demo\nversion: 1.2.3\n")
	run.write("CHANGELOG.md", "# Changelog\n\n## 1.2.3 — 2026-11-01\n\n- Earlier\n")
	run.write(".gitignore", "build/\n")
	run.write("gate.sh", "#!/usr/bin/env bash\nset -euo pipefail\n${GATE:-true}\n")
	branchGit(t, run.work, "add", "-A")
	branchGit(t, run.work, "commit", "--quiet", "-m", "Initial")
	branchGit(t, run.work, "remote", "add", "origin", run.remote)
	branchGit(t, run.work, "push", "--quiet", "origin", "main")
	bin := filepath.Join(base, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "acr"), []byte(stubACR), 0o755); err != nil {
		t.Fatal(err)
	}
	run.env = []string{"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"), "HOME=" + base, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
		"STUB_LOG=" + filepath.Join(base, "acr.log"), "GITHUB_REF_TYPE=branch", "GITHUB_REF_NAME=main", "GH_TOKEN=fixture-value", "STAMP_CHANGELOG=false", "PRE_PUBLISH_SCRIPT=gate.sh"}
	return run
}

func (run *branchRun) write(name, body string) {
	run.t.Helper()
	filename := filepath.Join(run.work, name)
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		run.t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(body), 0o644); err != nil {
		run.t.Fatal(err)
	}
}

// merge lands a PR as GitHub's merge commit does and pushes it.
func (run *branchRun) merge(number, title string) {
	run.t.Helper()
	branchGit(run.t, run.work, "checkout", "--quiet", "-b", "pr"+number)
	run.write("skills/"+number+".md", title+"\n")
	branchGit(run.t, run.work, "add", "-A")
	branchGit(run.t, run.work, "commit", "--quiet", "-m", title)
	branchGit(run.t, run.work, "checkout", "--quiet", "main")
	branchGit(run.t, run.work, "merge", "--quiet", "--no-ff", "pr"+number, "-m", "Merge pull request #"+number+" from dev/pr"+number+"\n\n"+title)
	branchGit(run.t, run.work, "push", "--quiet", "origin", "main")
}

// pinnedDay and pinnedClock run the release script with its UTC clock fixed
// one second before midnight, so a day rollover mid-test cannot change the
// stamped CHANGELOG date.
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

func (run *branchRun) script(want int, extra ...string) (map[string]string, string) {
	run.t.Helper()
	script, err := filepath.Abs(filepath.Join("..", "..", "scripts", "publish-from-branch.py"))
	if err != nil {
		run.t.Fatal(err)
	}
	command := exec.Command("python3", "-I", "-c", pinnedClock, script)
	command.Dir = run.work
	command.Env = append(append(append([]string{}, run.env...), "GITHUB_SHA="+branchGit(run.t, run.work, "rev-parse", "HEAD")), extra...)
	var stdout, stderr strings.Builder
	command.Stdout, command.Stderr = &stdout, &stderr
	err = command.Run()
	code := 0
	if exitError, ok := err.(*exec.ExitError); ok {
		code = exitError.ExitCode()
	} else if err != nil {
		run.t.Fatal(err)
	}
	if code != want {
		run.t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, want, stdout.String(), stderr.String())
	}
	var result map[string]string
	if want == 0 {
		if err := json.Unmarshal([]byte(stdout.String()), &result); err != nil {
			run.t.Fatalf("result %q: %v", stdout.String(), err)
		}
	}
	return result, stderr.String()
}

func (run *branchRun) remoteRef(ref string) string {
	run.t.Helper()
	command := exec.Command("git", "--git-dir", run.remote, "rev-parse", "--verify", "--quiet", ref)
	output, _ := command.Output()
	return strings.TrimSpace(string(output))
}

func (run *branchRun) published() []string {
	data, err := os.ReadFile(filepath.Join(run.scratch, "acr.log"))
	if err != nil {
		return nil
	}
	var publishes []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, "publish ") {
			publishes = append(publishes, strings.TrimSpace(line))
		}
	}
	return publishes
}

func TestPublishFromBranchBumpsStampsCommitsTagsAndPublishes(t *testing.T) {
	t.Parallel()
	run := newBranchRun(t)
	// The Tessl-era bookkeeping commit bounds the first stamp, as in the fleet.
	run.write("CHANGELOG.md", "# Changelog\n\n## 1.2.3 — 2026-11-01\n\n- Earlier\n- Polish\n")
	command := exec.Command("git", "commit", "--quiet", "-am", "Stamp 1.2.3")
	command.Dir = run.work
	command.Env = append(os.Environ(), "GIT_AUTHOR_NAME=github-actions[bot]", "GIT_AUTHOR_EMAIL=bot@example.test", "GIT_COMMITTER_NAME=github-actions[bot]", "GIT_COMMITTER_EMAIL=bot@example.test")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("bot commit: %v %s", err, output)
	}
	branchGit(t, run.work, "tag", "v1.2.3")
	branchGit(t, run.work, "push", "--quiet", "origin", "main", "v1.2.3")
	run.merge("41", "Add tracker")
	run.merge("42", "Fix letter fit")
	gateLog := filepath.Join(run.scratch, "gate.log")
	run.write("gate.sh", "#!/usr/bin/env bash\nset -euo pipefail\necho \"$(pwd -P) $(git rev-parse HEAD) token=${GH_TOKEN:-unset}\" > "+gateLog+"\nmkdir -p build && echo out > build/report.txt\n")
	branchGit(t, run.work, "commit", "--quiet", "-am", "Gate logs its context")
	branchGit(t, run.work, "push", "--quiet", "origin", "main")
	source := branchGit(t, run.work, "rev-parse", "HEAD")

	result, _ := run.script(0, "STAMP_CHANGELOG=true")

	commit := result["commit"]
	if result["tag"] != "v1.2.4" || result["version"] != "1.2.4" || run.remoteRef("refs/heads/main") != commit || run.remoteRef("refs/tags/v1.2.4^{commit}") != commit {
		t.Fatalf("result=%v remote main=%s", result, run.remoteRef("refs/heads/main"))
	}
	if parent := branchGit(t, run.work, "rev-parse", commit+"^"); parent != source {
		t.Fatalf("bookkeeping parent %s, want run commit %s", parent, source)
	}
	if author := branchGit(t, run.work, "log", "-1", "--format=%an <%ae>|%s", commit); author != "github-actions[bot] <github-actions[bot]@users.noreply.github.com>|Bump example/demo to 1.2.4" {
		t.Fatalf("bookkeeping commit = %s", author)
	}
	if files := branchGit(t, run.work, "diff", "--name-only", source, commit); files != "CHANGELOG.md\nagent-plugin.yaml" {
		t.Fatalf("bookkeeping changed %q", files)
	}
	if manifest := branchGit(t, run.work, "show", commit+":agent-plugin.yaml"); !strings.HasSuffix(manifest, "\nversion: 1.2.4") {
		t.Fatalf("manifest = %q", manifest)
	}
	wantLog := "# Changelog\n\n## 1.2.4 — " + pinnedDay + "\n\n- Add tracker (#41)\n- Fix letter fit (#42)\n- Gate logs its context\n\n## 1.2.3 — 2026-11-01\n\n- Earlier\n- Polish"
	if changelog := branchGit(t, run.work, "show", commit+":CHANGELOG.md"); changelog != wantLog {
		t.Fatalf("changelog:\n%s", changelog)
	}
	if publishes := run.published(); len(publishes) != 1 || publishes[0] != "publish "+commit+" v1.2.4" {
		t.Fatalf("publishes = %q", publishes)
	}
	gate, err := os.ReadFile(gateLog)
	if err != nil {
		t.Fatal(err)
	}
	work, err := filepath.EvalSymlinks(run.work)
	if err != nil {
		t.Fatal(err)
	}
	if string(gate) != work+" "+source+" token=unset\n" {
		t.Fatalf("gate context %q, want cwd, run commit and no token", gate)
	}

	// The next push stamps only what landed after the bookkeeping commit.
	run.merge("43", "Next change")
	result, _ = run.script(0, "STAMP_CHANGELOG=true")
	if result["tag"] != "v1.2.5" {
		t.Fatalf("second result = %v", result)
	}
	if changelog := branchGit(t, run.work, "show", result["commit"]+":CHANGELOG.md"); !strings.HasPrefix(changelog, "# Changelog\n\n## 1.2.5 — "+pinnedDay+"\n\n- Next change (#43)\n\n## 1.2.4") {
		t.Fatalf("second changelog:\n%s", changelog)
	}
}

func TestPublishFromBranchVersionSources(t *testing.T) {
	t.Parallel()
	t.Run("first-publish-keeps-manifest", func(t *testing.T) {
		t.Parallel()
		run := newBranchRun(t)
		source := branchGit(t, run.work, "rev-parse", "HEAD")
		result, _ := run.script(0)
		// Nothing to bump or stamp: the run commit itself is tagged, as the fleet does.
		if result["tag"] != "v1.2.3" || result["commit"] != source || run.remoteRef("refs/tags/v1.2.3^{commit}") != source || run.remoteRef("refs/heads/main") != source {
			t.Fatalf("result=%v", result)
		}
	})
	t.Run("manifest-ahead", func(t *testing.T) {
		t.Parallel()
		run := newBranchRun(t)
		branchGit(t, run.work, "tag", "v1.2.3")
		branchGit(t, run.work, "tag", "release-9.9.9")
		run.write("agent-plugin.yaml", "schemaVersion: 1\nname: example/demo\nversion: \"2.0.0\" # bumped\n")
		branchGit(t, run.work, "commit", "--quiet", "-am", "Major")
		branchGit(t, run.work, "push", "--quiet", "origin", "main", "--tags")
		if result, _ := run.script(0); result["tag"] != "v2.0.0" {
			t.Fatalf("result=%v", result)
		}
	})
}

func TestPublishFromBranchRefusesBeforeRemoteWrites(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		setup  func(*branchRun) []string
		reason string
	}{
		{"tag-ref", func(*branchRun) []string { return []string{"GITHUB_REF_TYPE=tag", "GITHUB_REF_NAME=v1.2.3"} }, "is not a branch"},
		{"superseded", func(run *branchRun) []string {
			other := filepath.Join(run.scratch, "other")
			branchGit(run.t, run.scratch, "clone", "--quiet", run.remote, other)
			branchGit(run.t, other, "commit", "--quiet", "--allow-empty", "-m", "Newer push")
			branchGit(run.t, other, "push", "--quiet", "origin", "main")
			return nil
		}, "supersedes this run"},
		{"dirty", func(run *branchRun) []string { run.write("stray.txt", "x\n"); return nil }, "uncommitted changes before"},
		{"gate-fails", func(*branchRun) []string { return []string{"GATE=false"} }, "pre-publish script gate.sh failed"},
		{"gate-edits-tracked", func(*branchRun) []string { return []string{"GATE=eval echo x >> CHANGELOG.md"} }, "CHANGELOG.md"},
		{"gate-creates-unignored", func(*branchRun) []string { return []string{"GATE=touch generated.json"} }, "generated.json"},
		{"validate-disagrees", func(*branchRun) []string { return []string{"STUB_VERSION=9.9.9"} }, "did not report the computed version"},
		{"two-versions", func(run *branchRun) []string {
			run.write("agent-plugin.yaml", "schemaVersion: 1\nname: example/demo\nversion: 1.2.3\nversion: 1.2.4\n")
			branchGit(run.t, run.work, "commit", "--quiet", "-am", "Ambiguous")
			branchGit(run.t, run.work, "push", "--quiet", "origin", "main")
			return nil
		}, "exactly one top-level version"},
		{"stamp-without-changelog", func(run *branchRun) []string {
			branchGit(run.t, run.work, "rm", "--quiet", "CHANGELOG.md")
			branchGit(run.t, run.work, "commit", "--quiet", "-m", "Drop changelog")
			branchGit(run.t, run.work, "push", "--quiet", "origin", "main")
			return []string{"STAMP_CHANGELOG=true"}
		}, "CHANGELOG.md is missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			run := newBranchRun(t)
			branchGit(t, run.work, "tag", "v1.2.3")
			branchGit(t, run.work, "push", "--quiet", "origin", "v1.2.3")
			extra := tc.setup(run)
			main := run.remoteRef("refs/heads/main")
			_, stderr := run.script(1, extra...)
			if !strings.Contains(stderr, "refused") || !strings.Contains(stderr, tc.reason) {
				t.Fatalf("stderr = %s", stderr)
			}
			if run.remoteRef("refs/heads/main") != main || run.remoteRef("refs/tags/v1.2.4") != "" || len(run.published()) != 0 {
				t.Fatal("refusal changed the remote or published")
			}
		})
	}
}

func TestPublishFromBranchConcurrentRemoteChanges(t *testing.T) {
	t.Parallel()
	t.Run("branch-moved", func(t *testing.T) {
		t.Parallel()
		run := newBranchRun(t)
		branchGit(t, run.work, "tag", "v1.2.3")
		branchGit(t, run.work, "push", "--quiet", "origin", "v1.2.3")
		other := filepath.Join(run.scratch, "other")
		branchGit(t, run.scratch, "clone", "--quiet", run.remote, other)
		// The gate runs after the freshness check; a push landing meanwhile is
		// rejected as a non-fast-forward, so nothing is tagged or published.
		_, stderr := run.script(2, "GATE=eval git -C "+other+" -c user.name=Racer -c user.email=racer@example.test commit --quiet --allow-empty -m Race && git -C "+other+" push --quiet origin main")
		if !strings.Contains(stderr, "failed") || run.remoteRef("refs/tags/v1.2.4") != "" || len(run.published()) != 0 {
			t.Fatalf("stderr=%s", stderr)
		}
		if subject := branchGit(t, other, "log", "-1", "--format=%s", "origin/main"); subject != "Race" {
			t.Fatalf("remote main overwritten: %s", subject)
		}
	})
	t.Run("tag-created", func(t *testing.T) {
		t.Parallel()
		run := newBranchRun(t)
		branchGit(t, run.work, "tag", "v1.2.3")
		branchGit(t, run.work, "push", "--quiet", "origin", "v1.2.3")
		initial := branchGit(t, run.work, "rev-parse", "HEAD")
		_, stderr := run.script(2, "GATE=git push --quiet origin "+initial+":refs/tags/v1.2.4")
		if run.remoteRef("refs/tags/v1.2.4^{commit}") != initial || len(run.published()) != 0 {
			t.Fatalf("existing tag moved or published: %s", stderr)
		}
	})
}
