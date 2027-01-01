package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/dependencytest"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
)

// Let the hook make its normal delivery decision, then wait for publication
// before the next journey step reads the state or starts another session.
func journeySessionScript(t *testing.T, hook string) string {
	t.Helper()
	body, err := os.ReadFile(hook)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Replace(string(body), "deliver(earlier=False)", "deliver(earlier=False)\n    os.read(read, 1)", 1)
}

func TestDeferredUpdateNoticeAfterProjectChange(t *testing.T) {
	github := newJourneyGitHub(t)
	project := newJourneyProject(t, github)
	v1 := newJourneySmallPackage(t, "example/design", "1.0.0")
	v2 := newJourneySmallPackage(t, "example/design", "2.0.0")
	github.SeedRelease(v1.fullName, v1.tag, v1.commit, v1.archive)
	project.run(0, "install", v1.source, "--agent", "codex", "--freshness", "outdated", "--non-interactive")
	github.SeedRelease(v2.fullName, v2.tag, v2.commit, v2.archive)
	bin := t.TempDir()
	reverify2Put(t, bin, "acr", "#!/usr/bin/env bash\nset -euo pipefail\nexec "+adapter.SingleQuote(os.Args[0])+" -- \"$@\"\n", 0755)
	t.Setenv("ACR_BIN", filepath.Join(bin, "acr"))
	t.Setenv(journeySubprocessEndpoint, github.Endpoint())
	hook := nativeHookExecutable(".codex", "jbaruch/agentic-context-registry", "freshness-session-start", "session-start.sh")
	args := []string{"-c", journeySessionScript(t, project.path(hook)), project.path(hook), "--policy", "outdated"}
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	reader.Close()
	defer writer.Close()
	opening := exec.Command("/bin/bash", args...)
	opening.Stdout = writer
	if err := opening.Run(); err != nil {
		t.Fatal(err)
	}
	runSession := func() string {
		t.Helper()
		out, detail, status := runACR(t, "/bin/bash", args, os.Environ())
		if status != 0 || detail != "" {
			t.Fatalf("session exited %d: %s, %s", status, out, detail)
		}
		return out
	}
	throttle := project.run(0, "freshness", "run", "--policy", "outdated", "--json")
	if result := journeyResult(t, throttle.stdout); result["throttled"] != true || result["lastOutcome"] != "ok" {
		t.Fatalf("first session did not save a successful check: %s", throttle.output())
	}
	// A later edit does not erase what the first check found.
	declaration := readProjectFile(t, project, dependency.ProjectFilename)
	reverify2Put(t, project.root, dependency.ProjectFilename, declaration+"\n# project edit\n", 0644)
	github.ResetRequests()
	// Contention silences only the current check.
	store := freshness.Store{BaseDirectory: project.stateHome}
	lock, err := store.TryLock(project.root)
	if err != nil {
		t.Fatal(err)
	}
	busy := runSession()
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(busy, "From an earlier session's check.") || !strings.Contains(busy, "freshness_outdated:") {
		t.Fatalf("session with deferred update = %q", busy)
	}
	if out := runSession(); out != "" {
		t.Fatalf("repeat session = %q", out)
	}
	if requests := github.Requests(); len(requests) != 0 {
		t.Fatalf("sessions within the throttle window fetched %v", requests)
	}
}

func TestCLIGitHubOfflineRetry(t *testing.T) {
	const projectName = "#design"
	github := newJourneyGitHub(t)
	pkg := newJourneySmallPackage(t, "example/design", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	repoPath := "/repos/" + pkg.fullName
	commitPath := repoPath + "/commits/refs/tags/" + pkg.tag
	archivePath := repoPath + "/tarball/" + pkg.commit

	// Route the default acr executable through the composed CLI for recovery.
	bin := t.TempDir()
	reverify2Put(t, bin, "acr", "#!/bin/sh\nexec "+adapter.SingleQuote(os.Args[0])+" -- \"$@\"\n", 0o755)
	t.Setenv("ACR_BIN", "")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(journeySubprocessEndpoint, github.Endpoint())
	for _, tc := range []struct {
		name, requested, timeoutPath, command, releasePath string
	}{
		{"latest tag lookup", "latest", commitPath, "outdated --json", "/releases/latest"},
		{"latest archive", "latest", archivePath, "install --dry-run", "/releases/latest"},
		{"exact tag lookup", pkg.tag, commitPath, "install --dry-run", "/releases/tags/" + pkg.tag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			project := newJourneyProject(t, github)
			t.Chdir(project.root)
			project.root = project.path(projectName)
			reverify2Put(t, project.root, "agents.yaml",
				"schemaVersion: 2\nagents: [codex]\ndependencies:\n  - source: "+pkg.source+"\n    requested: "+tc.requested+"\n", 0o644)
			before := project.snapshot()
			var timeouts int
			transport := selectedInstallTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == tc.timeoutPath {
					timeouts++
					return nil, context.DeadlineExceeded
				}
				return github.Transport().RoundTrip(r)
			})
			client := dependency.NewGitHubClient(dependency.WithHTTPClient(&http.Client{Transport: transport}))
			var stderr bytes.Buffer
			status := runWith(client, strings.NewReader(""), io.Discard, &stderr,
				[]string{"freshness", "run", "--policy", "install", "--project", projectName})
			message := strings.TrimSpace(stderr.String())
			_, advice, ok := strings.Cut(message, "with `")
			retry := strings.TrimSuffix(advice, "`.")
			if status != 1 || timeouts != 1 || !strings.HasPrefix(message, "freshness_offline: Freshness could not reach GitHub.") ||
				!ok || !strings.HasPrefix(retry, "acr "+tc.command+" --project ") {
				t.Fatalf("exit %d, timeouts %d, stderr %q", status, timeouts, message)
			}
			github.ResetRequests()
			stdout, detail, status := runACR(t, "/bin/sh", []string{"-c", retry}, os.Environ())
			const api = "GET https://api.github.com"
			if tc.command == "install --dry-run" && (!strings.Contains(stdout, "install would update dependency state") || !strings.Contains(stdout, "Realization would apply")) {
				t.Errorf("retry %q did not preview both steps: %q", retry, stdout)
			}
			if got := github.Requests(); status != 0 || !slices.Contains(got, api+repoPath+tc.releasePath) || !slices.Contains(got, api+commitPath) {
				t.Fatalf("retry %q: exit %d, requests %v, stdout %q, stderr %q", retry, status, got, stdout, detail)
			}
			if tc.command == "outdated --json" && slices.Contains(github.Requests(), api+archivePath) {
				t.Fatalf("metadata retry downloaded the package: %v", github.Requests())
			}
			project.assertUnchanged(before, "offline freshness and manual retry")
		})
	}
}

// stateJourneys covers the commands that read or move an installed project's
// dependency state: list, outdated, update, the rollback choices, resume,
// uninstall and the session-start freshness policy.
func stateJourneys() []journeyCase {
	return []journeyCase{
		{leaf: "install", name: "hold-versus-pin", kind: journeySuccess, run: journeyHoldVersusPin},
		{leaf: "install", name: "argument-forms-and-spaced-path", kind: journeySuccess, run: journeyArgumentForms},
		{leaf: "list", name: "mixed-dependencies", kind: journeySuccess, run: journeyListSuccess},
		{leaf: "list", name: "malformed-state", kind: journeyRefusal, run: journeyListRefusals},
		{leaf: "outdated", name: "current-newer-and-pinned", kind: journeySuccess, run: journeyOutdatedSuccess},
		{leaf: "outdated", name: "malformed-state", kind: journeyRefusal, run: journeyOutdatedRefusals},
		{leaf: "update", name: "target-all-and-dry-run", kind: journeySuccess, run: journeyUpdateSuccess},
		{leaf: "update", name: "undeclared-source", kind: journeyRefusal, run: journeyUpdateRefusals},
		{leaf: "resume", name: "barrier-lifecycle", kind: journeySuccess, run: journeyResumeSuccess},
		{leaf: "resume", name: "unheld-and-undeclared", kind: journeyRefusal, run: journeyResumeRefusals},
		{leaf: "uninstall", name: "sibling-last-and-repeat", kind: journeySuccess, run: journeyUninstallSuccess},
		{leaf: "uninstall", name: "repeat-and-modified-output", kind: journeyRefusal, run: journeyUninstallRefusals},
		{leaf: "prepare-exclusion", name: "matching-owner", kind: journeySuccess, run: journeyReconcileExclusionSuccess},
		{leaf: "prepare-exclusion", name: "non-owner", kind: journeyRefusal, run: journeyPrepareExclusionRefusal},
		{leaf: "reconcile-exclusion", name: "removed-owner", kind: journeySuccess, run: journeyReconcileExclusionSuccess},
		{leaf: "reconcile-exclusion", name: "wrong-digest", kind: journeyRefusal, run: journeyReconcileExclusionRefusal},
		{leaf: "freshness run", name: "policies-and-throttle", kind: journeySuccess, run: journeyFreshnessSuccess},
		{leaf: "freshness run", name: "unknown-policy", kind: journeyRefusal, run: journeyFreshnessRefusals},
	}
}

// journeyMixedProject installs one latest dependency, one tag pin, and one
// held rollback, each through the ordinary commands.
func journeyMixedProject(t *testing.T, github *journeyGitHub) (*journeyProject, *journeyPackage, *journeyPackage, *journeyPackage) {
	t.Helper()
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	beta := newJourneySmallPackage(t, "example/beta", "1.0.0")
	gammaV1 := newJourneySmallPackage(t, "example/gamma", "1.0.0")
	gammaV2 := newJourneySmallPackage(t, "example/gamma", "2.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	github.SeedRelease(beta.fullName, beta.tag, beta.commit, beta.archive)
	github.SeedRelease(gammaV1.fullName, gammaV1.tag, gammaV1.commit, gammaV1.archive)
	github.SeedRelease(gammaV2.fullName, gammaV2.tag, gammaV2.commit, gammaV2.archive)

	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "install", alpha.source, "--non-interactive")
	project.run(0, "install", beta.source+"@"+beta.tag, "--non-interactive")
	project.run(0, "install", gammaV2.source, "--non-interactive")
	project.run(0, "install", gammaV1.source+"@"+gammaV1.tag, "--hold", "--non-interactive")
	return project, alpha, beta, gammaV1
}

// journeyListSuccess proves list reports the state on disk, in both formats,
// without reaching the network.
func journeyListSuccess(t *testing.T) int {
	github := newJourneyGitHub(t)
	project, alpha, beta, gamma := journeyMixedProject(t, github)
	settled := project.snapshot()
	github.ResetRequests()

	text := project.run(0, "list")
	for _, source := range []string{alpha.source, beta.source, gamma.source} {
		if !strings.Contains(text.stdout, source) {
			t.Errorf("acr list = %q, want it to name %s", text.stdout, source)
		}
	}
	if !strings.Contains(text.stdout, "held") {
		t.Errorf("acr list = %q, want the held row marked", text.stdout)
	}
	structured := project.run(0, "list", "--json")
	result := journeyResult(t, structured.stdout)
	rows, ok := result["dependencies"].([]any)
	if !ok || len(rows) != 3 {
		t.Fatalf("acr list --json dependencies = %#v, want three rows", result["dependencies"])
	}
	state := loadJourneyState(t, project)
	if len(state.Lock.Dependencies) != len(rows) {
		t.Fatalf("acr list --json reported %d rows for %d locked dependencies", len(rows), len(state.Lock.Dependencies))
	}
	if requests := github.Requests(); len(requests) != 0 {
		t.Fatalf("acr list reached the network: %v", requests)
	}
	project.assertUnchanged(settled, "acr list")

	empty := newJourneyProject(t, github)
	emptyRun := empty.run(0, "list")
	if !strings.Contains(strings.ToLower(emptyRun.stdout), "no dependencies") {
		t.Fatalf("acr list on an empty project = %q", emptyRun.stdout)
	}
	emptyJSON := empty.run(0, "list", "--json")
	dependencies, ok := journeyResult(t, emptyJSON.stdout)["dependencies"].([]any)
	if !ok || len(dependencies) != 0 || emptyJSON.stderr != "" {
		t.Fatalf("list on an empty project: stdout=%q stderr=%q", emptyJSON.stdout, emptyJSON.stderr)
	}
	return len(rows) + 1
}

func journeyListRefusals(t *testing.T) int {
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, "agents.yaml", "schemaVersion: [broken\n", 0o644)
	before := project.snapshot()

	run := project.run(1, "list")
	if strings.Contains(strings.ToLower(run.stdout), "no dependencies") {
		t.Fatalf("acr list certified a malformed project as empty: %q", run.output())
	}
	if !strings.Contains(run.stderr, "agents.yaml") {
		t.Fatalf("acr list refusal = %q, want it to name the invalid file", run.stderr)
	}
	project.assertUnchanged(before, "acr list on a malformed project")
	return 1
}

// journeyOutdatedSuccess proves outdated distinguishes a checked-current row
// from a genuinely newer one, and never asks about a pin.
func journeyOutdatedSuccess(t *testing.T) int {
	github := newJourneyGitHub(t)
	alphaV1 := newJourneyPackage(t, "example/alpha", "1.0.0")
	alphaV2 := newJourneyPackage(t, "example/alpha", "2.0.0")
	beta := newJourneySmallPackage(t, "example/beta", "1.0.0")
	github.SeedRelease(alphaV1.fullName, alphaV1.tag, alphaV1.commit, alphaV1.archive)
	github.SeedRelease(beta.fullName, beta.tag, beta.commit, beta.archive)

	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "install", alphaV1.source, "--non-interactive")
	project.run(0, "install", beta.source+"@"+beta.tag, "--non-interactive")
	settled := project.snapshot()

	github.ResetRequests()
	current := project.run(0, "outdated")
	if strings.TrimSpace(current.stdout) != "All dependencies tracking 'latest' are current." {
		t.Fatalf("acr outdated with nothing newer = %q", current.stdout)
	}
	if github.RequestCount("/repos/example/alpha/releases/latest") != 1 {
		t.Fatalf("acr outdated did not check latest exactly once: %v", github.Requests())
	}
	if github.RequestCount("/repos/example/beta/releases/latest") != 0 {
		t.Fatalf("acr outdated checked latest for a pinned dependency: %v", github.Requests())
	}

	github.SeedRelease(alphaV2.fullName, alphaV2.tag, alphaV2.commit, alphaV2.archive)
	newer := project.run(0, "outdated")
	if !strings.Contains(newer.stdout, alphaV1.source+" "+alphaV1.tag+" -> "+alphaV2.tag+"\nRun "+cli.ProjectCommand(project.root, "acr", "update", alphaV1.source)) {
		t.Fatalf("acr outdated = %q, want it to report the actionable row", newer.stdout)
	}
	structured := project.run(0, "outdated", "--json")
	result := journeyResult(t, structured.stdout)
	rows, ok := result["outdated"].([]any)
	if !ok || len(rows) != 1 {
		t.Fatalf("acr outdated --json outdated = %#v, want one actionable row", result["outdated"])
	}
	row, ok := rows[0].(map[string]any)
	if !ok || row["source"] != alphaV1.source || row["latestTag"] != alphaV2.tag || row["currentTag"] != alphaV1.tag {
		t.Fatalf("acr outdated --json row = %#v, want %s moving %s -> %s", rows[0], alphaV1.source, alphaV1.tag, alphaV2.tag)
	}
	project.assertUnchanged(settled, "acr outdated")
	command, ok := row["updateCommand"].(string)
	if !ok || !strings.HasSuffix(strings.TrimSpace(newer.stdout), "Run "+command) {
		t.Fatal(row)
	}
	before := loadJourneyState(t, project)
	if out, code := runPrintedRepair(t, project.composedClient(), command); code != 0 {
		t.Fatal(out)
	}
	after := loadJourneyState(t, project)
	if journeyLock(t, after, alphaV1.source).Commit != alphaV2.commit || !reflect.DeepEqual(journeyLock(t, before, beta.source), journeyLock(t, after, beta.source)) {
		t.Fatal(after.Lock)
	}

	// An all-pinned project says so instead of certifying currency.
	pinned := newJourneyProject(t, github)
	pinned.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	pinned.run(0, "install", beta.source+"@"+beta.tag, "--non-interactive")
	pinnedRun := pinned.run(0, "outdated")
	if strings.TrimSpace(pinnedRun.stdout) != "No dependencies track 'latest'.\nEvery declaration is pinned or vendored." {
		t.Fatalf("acr outdated on an all-pinned project = %q", pinnedRun.stdout)
	}
	empty := newJourneyProject(t, github)
	emptyBefore := empty.snapshot()
	nothing := empty.run(0, "outdated")
	if strings.TrimSpace(nothing.stdout) != "No dependencies declared.\nNothing to check." {
		t.Fatalf("outdated on an empty project: %s", nothing.output())
	}
	empty.assertUnchanged(emptyBefore, "outdated on an empty project")
	return len(rows) + 2
}

func journeyOutdatedRefusals(t *testing.T) int {
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, "agents.yaml", "schemaVersion: [broken\n", 0o644)
	before := project.snapshot()

	run := project.run(1, "outdated")
	if strings.Contains(run.output(), "are current") {
		t.Fatalf("acr outdated certified a malformed project: %q", run.output())
	}
	project.assertUnchanged(before, "acr outdated on a malformed project")
	return 1
}

// journeyUpdateSuccess proves update moves exactly the rows it was asked to
// move and predicts the same move without writing anything.
func journeyUpdateSuccess(t *testing.T) int {
	github := newJourneyGitHub(t)
	alphaV1 := newJourneyPackage(t, "example/alpha", "1.0.0")
	alphaV2 := newJourneyPackage(t, "example/alpha", "2.0.0")
	betaV1 := newJourneySmallPackage(t, "example/beta", "1.0.0")
	betaV2 := newJourneySmallPackage(t, "example/beta", "2.0.0")
	gamma := newJourneySmallPackage(t, "example/gamma", "1.0.0")
	github.SeedRelease(alphaV1.fullName, alphaV1.tag, alphaV1.commit, alphaV1.archive)
	github.SeedRelease(betaV1.fullName, betaV1.tag, betaV1.commit, betaV1.archive)
	github.SeedRelease(gamma.fullName, gamma.tag, gamma.commit, gamma.archive)

	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "install", alphaV1.source, "--non-interactive")
	project.run(0, "install", betaV1.source, "--non-interactive")
	project.run(0, "install", gamma.source+"@"+gamma.tag, "--non-interactive")
	project.run(0, "realize")

	github.SeedRelease(alphaV2.fullName, alphaV2.tag, alphaV2.commit, alphaV2.archive)
	github.SeedRelease(betaV2.fullName, betaV2.tag, betaV2.commit, betaV2.archive)

	settled := project.snapshot()
	dry := project.run(0, "update", alphaV1.source, "--dry-run", "--json")
	dryResult := journeyResult(t, dry.stdout)
	if dryResult["changed"] != true {
		t.Fatalf("acr update --dry-run result = %#v, want the change it would make", dryResult)
	}
	project.assertUnchanged(settled, "acr update --dry-run")

	project.run(0, "update", alphaV1.source)
	moved := lockedCommits(t, project)
	if moved[alphaV2.source] != alphaV2.commit {
		t.Fatalf("targeted update did not advance alpha: %v", moved)
	}
	if moved[betaV1.source] != betaV1.commit {
		t.Fatalf("targeted update moved beta: %v", moved)
	}

	project.run(0, "update")
	all := lockedCommits(t, project)
	if all[betaV2.source] != betaV2.commit {
		t.Fatalf("acr update did not advance every eligible row: %v", all)
	}
	if all[gamma.source] != gamma.commit {
		t.Fatalf("acr update moved a pinned dependency: %v", all)
	}
	project.run(0, "realize")
	assertProjectFile(t, project, nativeSkillDirectory(".codex", alphaV2.fullName, "advocate")+"/references/guide.md",
		alphaV2.body(t, "skills/advocate/references/guide.md"), 0o644)
	assertProjectFile(t, project, nativeHookExecutable(".codex", betaV2.fullName, "session-start", "session-start.sh"),
		betaV2.body(t, "hooks/session-start.sh"), 0o755)

	stable := project.snapshot()
	project.run(0, "update")
	project.assertUnchanged(stable, "a repeated acr update")
	return 2
}

func journeyUpdateRefusals(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "install", alpha.source, "--non-interactive")
	before := project.snapshot()

	run := project.run(2, "update", "github:example/absent", "--json")
	failure := journeyError(t, run.stderr)
	if failure["code"] != cli.CodeDependencyNotDeclared {
		t.Fatalf("acr update on an undeclared source = %#v, want %s", failure, cli.CodeDependencyNotDeclared)
	}
	project.assertUnchanged(before, "an update refusal")
	return 1
}

// journeyResumeSuccess walks a rollback hold from the choice that created it
// to the explicit resume that ends it.
func journeyResumeSuccess(t *testing.T) int {
	github := newJourneyGitHub(t)
	v1 := newJourneyPackage(t, "example/alpha", "1.0.0")
	v2 := newJourneyPackage(t, "example/alpha", "2.0.0")
	v3 := newJourneyPackage(t, "example/alpha", "3.0.0")
	beta := newJourneySmallPackage(t, "example/beta", "1.0.0")
	github.SeedRelease(v1.fullName, v1.tag, v1.commit, v1.archive)
	github.SeedRelease(v2.fullName, v2.tag, v2.commit, v2.archive)
	github.SeedRelease(beta.fullName, beta.tag, beta.commit, beta.archive)

	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "install", v1.source, "--non-interactive")
	project.run(0, "install", beta.source+"@"+beta.tag, "--non-interactive")

	// The rollback needs an explicit choice; without one it refuses.
	unchosen := project.run(2, "install", v1.source+"@"+v1.tag, "--non-interactive", "--json")
	if journeyError(t, unchosen.stderr)["code"] != "downgrade_choice_required" {
		t.Fatalf("a rollback without a choice = %q", unchosen.stderr)
	}

	project.run(0, "install", v1.source+"@"+v1.tag, "--hold", "--non-interactive")
	held := loadJourneyState(t, project)
	declaration := findDeclaration(t, held, v1.source)
	if declaration.Requested != "latest" || declaration.Hold == nil {
		t.Fatalf("hold declaration = %#v, want latest behind a hold", declaration)
	}
	if declaration.Hold.Pin != v1.tag || declaration.Hold.Rejected != v2.tag {
		t.Fatalf("hold = %#v, want pin %s behind barrier %s", declaration.Hold, v1.tag, v2.tag)
	}
	if commit := lockedCommits(t, project)[v1.source]; commit != v1.commit {
		t.Fatalf("held lock = %s, want the known-good %s", commit, v1.commit)
	}
	project.run(0, "realize")
	assertProjectFile(t, project, nativeSkillDirectory(".codex", v1.fullName, "advocate")+"/references/guide.md",
		v1.body(t, "skills/advocate/references/guide.md"), 0o644)

	// A hold survives reconcile and update, and a release beyond the barrier
	// names the only command that can cross it.
	settled := project.snapshot()
	project.run(0, "install", "--non-interactive")
	project.run(0, "update")
	project.assertUnchanged(settled, "a reconcile and update against a held dependency")

	github.SeedRelease(v3.fullName, v3.tag, v3.commit, v3.archive)
	beyond := project.run(0, "outdated")
	if !strings.Contains(beyond.stdout, "acr resume "+v1.source) {
		t.Fatalf("acr outdated beyond the barrier = %q, want it to name the resume command", beyond.stdout)
	}
	project.run(0, "install", "--non-interactive")
	if commit := lockedCommits(t, project)[v1.source]; commit != v1.commit {
		t.Fatalf("a reconcile crossed the barrier to %s", commit)
	}

	dry := project.run(0, "resume", v1.source, "--dry-run")
	if !strings.Contains(dry.stdout, v1.source) {
		t.Fatalf("acr resume --dry-run = %q", dry.stdout)
	}
	project.assertUnchanged(settled, "acr resume --dry-run")

	project.run(0, "resume", v1.source)
	resumed := loadJourneyState(t, project)
	if resumedDeclaration := findDeclaration(t, resumed, v1.source); resumedDeclaration.Hold != nil {
		t.Fatalf("resume left a hold: %#v", resumedDeclaration.Hold)
	}
	if commit := lockedCommits(t, project)[v1.source]; commit != v3.commit {
		t.Fatalf("resume locked %s, want the newest %s", commit, v3.commit)
	}
	if commit := lockedCommits(t, project)[beta.source]; commit != beta.commit {
		t.Fatalf("resume moved the pinned sibling to %s", commit)
	}
	project.run(0, "realize")
	assertProjectFile(t, project, nativeSkillDirectory(".codex", v3.fullName, "advocate")+"/references/guide.md",
		v3.body(t, "skills/advocate/references/guide.md"), 0o644)
	project.run(0, "check")
	return 3
}

func journeyResumeRefusals(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	project.run(0, "install", alpha.source, "--non-interactive")
	before := project.snapshot()

	undeclared := project.run(2, "resume", "github:example/absent", "--json")
	if undeclared.stdout != "" {
		t.Errorf("resume refusal stdout = %q, want empty", undeclared.stdout)
	}
	if command := journeyEnvelope(t, undeclared.stderr)["command"]; command != "resume" {
		t.Errorf("resume refusal command = %v, want resume", command)
	}
	if journeyError(t, undeclared.stderr)["code"] != cli.CodeDependencyNotDeclared {
		t.Fatalf("resume of an undeclared source = %q", undeclared.stderr)
	}
	unheld := project.run(1, "resume", alpha.source, "--json")
	if journeyError(t, unheld.stderr)["code"] == "" {
		t.Fatalf("resume of an unheld dependency = %q", unheld.stderr)
	}
	project.assertUnchanged(before, "a resume refusal")
	return 2
}

// journeyUninstallSuccess proves removal prunes exactly one package: its own
// outputs disappear, the sibling and the operator's own files survive, and the
// last removal works with no remote at all.
func journeyUninstallSuccess(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	beta := newJourneySmallPackage(t, "example/beta", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	github.SeedRelease(beta.fullName, beta.tag, beta.commit, beta.archive)

	project := newJourneyProject(t, github)
	reverify2Put(t, project.root, "notes.md", "# Operator notes\n", 0o644)
	verify8GitCommit(t, project.root)
	project.run(0, "init", "--agent", "claude-code", "--freshness", "none", "--non-interactive")
	project.run(0, "install", alpha.source, "--non-interactive")
	project.run(0, "install", beta.source, "--non-interactive")
	project.run(0, "realize")

	owned := []string{
		nativeSkillDirectory(".claude", alpha.fullName, "advocate") + "/SKILL.md",
		nativeSkillDirectory(".claude", alpha.fullName, "advocate") + "/references/guide.md",
		nativeSkillDirectory(".claude", alpha.fullName, "advocate") + "/scripts/check.sh",
		nativeHookExecutable(".claude", alpha.fullName, "session-start", "session-start.sh"),
	}
	survivors := []string{nativeHookExecutable(".claude", beta.fullName, "session-start", "session-start.sh")}
	for _, path := range append(append([]string(nil), owned...), survivors...) {
		if _, err := os.Lstat(project.path(path)); err != nil {
			t.Fatalf("fixture is incomplete: %v", err)
		}
	}

	dry := project.run(0, "uninstall", alpha.source, "--dry-run")
	if !strings.Contains(dry.stdout, alpha.source) {
		t.Fatalf("acr uninstall --dry-run = %q", dry.stdout)
	}
	settled := project.snapshot()
	project.run(0, "uninstall", alpha.source, "--dry-run")
	project.assertUnchanged(settled, "acr uninstall --dry-run")

	project.run(0, "uninstall", alpha.source)
	removed := 0
	for _, path := range owned {
		assertProjectAbsent(t, project, path)
		removed++
	}
	for _, path := range survivors {
		assertProjectFile(t, project, path, beta.body(t, "hooks/session-start.sh"), 0o755)
	}
	assertProjectFile(t, project, "notes.md", "# Operator notes\n", 0o644)
	state := loadJourneyState(t, project)
	if len(state.Project.Dependencies) != 1 || state.Project.Dependencies[0].Source != beta.source {
		t.Fatalf("uninstall left %#v, want beta alone", state.Project.Dependencies)
	}

	// The last dependency comes out with no remote reachable at all.
	offline := &journeyProject{t: t, root: project.root, stateHome: project.stateHome}
	offline.run(0, "uninstall", beta.source)
	final := loadJourneyState(t, offline)
	if len(final.Project.Dependencies) != 0 || len(final.Lock.Dependencies) != 0 {
		t.Fatalf("the last uninstall left %#v", final)
	}
	assertProjectFile(t, project, "notes.md", "# Operator notes\n", 0o644)
	exclude := readProjectFile(t, project, gitExcludePath)
	if strings.Contains(exclude, nativeArtifactName(alpha.fullName, "advocate")) {
		t.Fatalf(".git/info/exclude still lists a removed generated path: %s", exclude)
	}
	return removed
}

func journeyUninstallRefusals(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)
	project := journeyConsumer(t, github, alpha, "claude-code")

	undeclared := project.run(2, "uninstall", "github:example/absent", "--json")
	if journeyError(t, undeclared.stderr)["code"] != cli.CodeDependencyNotDeclared {
		t.Fatalf("uninstall of an undeclared source = %q", undeclared.stderr)
	}

	// A hand-edited package output is a conflict, not something to overwrite.
	tampered := nativeSkillDirectory(".claude", alpha.fullName, "advocate") + "/SKILL.md"
	reverify2Put(t, project.root, tampered, "# Edited by the operator\n", 0o644)
	before := project.snapshot()
	conflict := project.run(4, "uninstall", alpha.source, "--json")
	if journeyError(t, conflict.stderr)["code"] != "realization_conflict" {
		t.Fatalf("uninstall over an edited output = %q, want realization_conflict", conflict.stderr)
	}
	project.assertUnchanged(before, "a refused uninstall")
	assertProjectFile(t, project, tampered, "# Edited by the operator\n", 0o644)
	return 2
}

// journeyFreshnessSuccess proves each session-start policy does what it
// promises, that the throttle window opens and closes where the policy says it
// does, and that the generated wrapper is a real executable hook.
//
// The composed stack reads the journey's own clock. Throttling is a claim about
// elapsed time, and a journey that let the machine's clock supply that time
// would pass because the suite is fast rather than because the window holds.
func journeyFreshnessSuccess(t *testing.T) int {
	github := newJourneyGitHub(t)
	v1 := newJourneyPackage(t, "example/alpha", "1.0.0")
	v2 := newJourneyPackage(t, "example/alpha", "2.0.0")
	github.SeedRelease(v1.fullName, v1.tag, v1.commit, v1.archive)

	clock := newJourneyClock()
	project := newJourneyProject(t, github)
	project.useClock(clock)
	project.run(0, "init", "--agent", "codex", "--freshness", "outdated", "--non-interactive")
	project.run(0, "install", v1.source, "--non-interactive")
	project.run(0, "realize")

	// The realized project carries the ACR session-start wrapper.
	wrapper := ".codex/hooks/" + nativeArtifactName("jbaruch/agentic-context-registry", "freshness-session-start") + "/session-start.sh"
	body := readProjectFile(t, project, wrapper)
	if !strings.Contains(body, "freshness run") {
		t.Fatalf("generated wrapper = %q, want the throttled freshness invocation", body)
	}
	if info, err := os.Stat(project.path(wrapper)); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("generated wrapper mode = %v, %v", info, err)
	}
	// The selected policy reaches the wrapper as the registered argument
	// vector, not as a literal inside the generated script.
	registration := readProjectFile(t, project, ".codex/config.toml")
	if !strings.Contains(registration, "--policy") || !strings.Contains(registration, "outdated") {
		t.Fatalf(".codex/config.toml = %q, want the policy in the hook arguments", registration)
	}

	// policy none reaches no network and writes no machine state.
	github.ResetRequests()
	settled := project.snapshot()
	none := project.run(0, "freshness", "run", "--policy", "none", "--json")
	if journeyResult(t, none.stdout)["policy"] != "none" {
		t.Fatalf("freshness run --policy none = %q", none.stdout)
	}
	if requests := github.Requests(); len(requests) != 0 {
		t.Fatalf("policy none reached the network: %v", requests)
	}
	project.assertUnchanged(settled, "acr freshness run --policy none")

	// policy outdated reports the newer release and changes nothing. The clock
	// stands still, so this attempt fixes the start of the throttle window.
	github.SeedRelease(v2.fullName, v2.tag, v2.commit, v2.archive)
	github.ResetRequests()
	outdated := project.run(0, "freshness", "run", "--policy", "outdated", "--json")
	if !strings.Contains(outdated.output(), v2.tag) {
		t.Fatalf("freshness run --policy outdated = %q, want it to name %s", outdated.output(), v2.tag)
	}
	if journeyResult(t, outdated.stdout)["throttled"] == true {
		t.Fatalf("the first attempt of a window was throttled: %q", outdated.stdout)
	}
	if len(github.Requests()) == 0 {
		t.Fatal("the first attempt of a window made no remote check")
	}
	project.assertUnchanged(settled, "acr freshness run --policy outdated")

	// One second short of the window, the same policy is throttled and reaches
	// nothing. The clock is moved on purpose; nothing here sleeps.
	clock.Advance(freshness.Window - time.Second)
	github.ResetRequests()
	throttled := project.run(0, "freshness", "run", "--policy", "outdated", "--json")
	if journeyResult(t, throttled.stdout)["throttled"] != true {
		t.Fatalf("an attempt at Window-1s = %q, want it throttled", throttled.stdout)
	}
	if requests := github.Requests(); len(requests) != 0 {
		t.Fatalf("a throttled attempt reached the network: %v", requests)
	}
	project.assertUnchanged(settled, "a throttled acr freshness run")

	// One second later the window has closed: the same policy checks again, and
	// the answer is the live one rather than a replayed notice.
	clock.Advance(time.Second)
	github.ResetRequests()
	expired := project.run(0, "freshness", "run", "--policy", "outdated", "--json")
	if journeyResult(t, expired.stdout)["throttled"] == true {
		t.Fatalf("an attempt at Window = %q, want the window to have closed", expired.stdout)
	}
	if len(github.Requests()) == 0 {
		t.Fatal("the attempt at Window made no remote check")
	}
	if !strings.Contains(expired.output(), v2.tag) {
		t.Fatalf("the attempt at Window = %q, want it to name %s", expired.output(), v2.tag)
	}
	project.assertUnchanged(settled, "acr freshness run at the window boundary")

	// The recorded attempt is the injected instant, so the throttle state a
	// later session reads is the one this journey set rather than the wall
	// clock's opinion of when the test ran.
	assertFreshnessCheckedAt(t, project, clock.Now())

	// A policy change is not throttled, and install reconciles for real.
	github.ResetRequests()
	install := project.run(0, "freshness", "run", "--policy", "install", "--json")
	if journeyResult(t, install.stdout)["throttled"] == true {
		t.Fatalf("a changed policy was throttled: %q", install.stdout)
	}
	assertNoCredentialLeak(t, install)
	if commit := lockedCommits(t, project)[v1.source]; commit != v2.commit {
		t.Fatalf("freshness install left the lock at %s, want %s", commit, v2.commit)
	}
	assertProjectFile(t, project, nativeSkillDirectory(".codex", v2.fullName, "advocate")+"/references/guide.md",
		v2.body(t, "skills/advocate/references/guide.md"), 0o644)
	project.run(0, "check")
	return 5
}

// assertFreshnessCheckedAt reads the machine-local throttle state the runner
// wrote and holds its recorded instant against the clock the journey set.
func assertFreshnessCheckedAt(t *testing.T, project *journeyProject, want time.Time) {
	t.Helper()
	store := freshness.Store{BaseDirectory: project.stateHome}
	state, usable, err := store.Read(project.root)
	if err != nil || !usable {
		t.Fatalf("read the freshness state: usable %t, %v", usable, err)
	}
	if !state.LastCheckedAt.Equal(want.UTC()) {
		t.Fatalf("recorded attempt = %s, want the injected %s", state.LastCheckedAt, want.UTC())
	}
}

func journeyFreshnessRefusals(t *testing.T) int {
	project := newJourneyProject(t, nil)
	before := project.snapshot()

	run := project.run(2, "freshness", "run", "--policy", "sometimes")
	if !strings.Contains(run.stderr, "sometimes") {
		t.Fatalf("freshness run --policy sometimes = %q", run.stderr)
	}
	missingValue := project.run(2, "freshness", "run", "--policy")
	if !strings.Contains(missingValue.stderr, "--policy") {
		t.Fatalf("freshness run --policy without a value = %q", missingValue.stderr)
	}
	extra := project.run(2, "freshness", "run", "twice")
	if !strings.Contains(extra.stderr, "usage") {
		t.Fatalf("freshness run with an extra operand = %q", extra.stderr)
	}
	project.assertUnchanged(before, "a freshness refusal")
	return 3
}

func lockedCommits(t *testing.T, project *journeyProject) map[string]string {
	t.Helper()
	commits := map[string]string{}
	for _, locked := range loadJourneyState(t, project).Lock.Dependencies {
		commits[locked.Source] = locked.Commit
	}
	return commits
}

func findDeclaration(t *testing.T, state dependency.State, source string) dependency.Declaration {
	t.Helper()
	for _, declaration := range state.Project.Dependencies {
		if declaration.Source == source {
			return declaration
		}
	}
	t.Fatalf("project declares no %s", source)
	return dependency.Declaration{}
}

// journeyHoldVersusPin proves the two rollback choices are different
// decisions: a hold keeps requesting latest behind a barrier, a pin leaves
// latest behind for good, and asking for both at once is a usage error.
func journeyHoldVersusPin(t *testing.T) int {
	github := newJourneyGitHub(t)
	v1 := newJourneyPackage(t, "example/alpha", "1.0.0")
	v2 := newJourneyPackage(t, "example/alpha", "2.0.0")
	github.SeedRelease(v1.fullName, v1.tag, v1.commit, v1.archive)
	github.SeedRelease(v2.fullName, v2.tag, v2.commit, v2.archive)

	newProject := func() *journeyProject {
		project := newJourneyProject(t, github)
		project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
		project.run(0, "install", v1.source, "--non-interactive")
		if commit := lockedCommits(t, project)[v1.source]; commit != v2.commit {
			t.Fatalf("fixture locked %s, want the newest %s", commit, v2.commit)
		}
		return project
	}

	held := newProject()
	held.run(0, "install", v1.source+"@"+v1.tag, "--hold", "--non-interactive")
	heldState := loadJourneyState(t, held)
	heldDeclaration := findDeclaration(t, heldState, v1.source)
	if heldDeclaration.Requested != "latest" || heldDeclaration.Hold == nil || heldDeclaration.Hold.Rejected != v2.tag {
		t.Fatalf("--hold declaration = %#v, want latest behind the rejected %s", heldDeclaration, v2.tag)
	}
	if commit := lockedCommits(t, held)[v1.source]; commit != v1.commit {
		t.Fatalf("--hold locked %s, want the known-good %s", commit, v1.commit)
	}
	held.run(0, "realize")
	assertProjectFile(t, held, nativeSkillDirectory(".codex", v1.fullName, "advocate")+"/references/guide.md",
		v1.body(t, "skills/advocate/references/guide.md"), 0o644)

	pinned := newProject()
	pinned.run(0, "install", v1.source+"@"+v1.tag, "--pin", "--non-interactive")
	pinnedDeclaration := findDeclaration(t, loadJourneyState(t, pinned), v1.source)
	if pinnedDeclaration.Requested != v1.tag || pinnedDeclaration.Hold != nil {
		t.Fatalf("--pin declaration = %#v, want a permanent pin and no hold", pinnedDeclaration)
	}
	if commit := lockedCommits(t, pinned)[v1.source]; commit != v1.commit {
		t.Fatalf("--pin locked %s, want %s", commit, v1.commit)
	}
	// A pin does not move when latest does.
	settled := pinned.snapshot()
	pinned.run(0, "install", "--non-interactive")
	pinned.run(0, "update")
	pinned.assertUnchanged(settled, "a reconcile and update against a pinned dependency")

	// The two choices are mutually exclusive, and asking for both writes
	// nothing.
	refused := newProject()
	before := refused.snapshot()
	both := refused.run(2, "install", v1.source+"@"+v1.tag, "--hold", "--pin", "--non-interactive")
	if !strings.Contains(both.stderr, "--hold") || !strings.Contains(both.stderr, "--pin") {
		t.Fatalf("--hold --pin = %q, want it to name both flags", both.stderr)
	}
	refused.assertUnchanged(before, "a refused rollback choice")
	return 3
}

// journeyArgumentForms proves the parser accepts the shapes a shell produces:
// flags before or after operands, the -- delimiter, an inline flag value, and
// a project path containing a space.
func journeyArgumentForms(t *testing.T) int {
	github := newJourneyGitHub(t)
	alpha := newJourneyPackage(t, "example/alpha", "1.0.0")
	github.SeedRelease(alpha.fullName, alpha.tag, alpha.commit, alpha.archive)

	spaced := filepath.Join(t.TempDir(), "my project")
	if err := os.MkdirAll(spaced, 0o755); err != nil {
		t.Fatal(err)
	}
	project := newJourneyProject(t, github)
	project.root = spaced

	project.run(0, "init", "--agent=codex", "--freshness=none", "--non-interactive")
	// Flags ahead of the operand, and the delimiter that ends flag parsing.
	project.runExact(0, "install", "--non-interactive", "--project", spaced, "--", alpha.source)
	locked := loadJourneyState(t, project).Lock.Dependencies
	if len(locked) != 1 || locked[0].Commit != alpha.commit {
		t.Fatalf("locked %#v, want %s installed from a path containing a space", locked, alpha.commit)
	}
	project.run(0, "realize")
	assertProjectFile(t, project, nativeSkillDirectory(".codex", alpha.fullName, "advocate")+"/SKILL.md",
		alpha.body(t, "skills/advocate/SKILL.md"), 0o644)
	project.run(0, "check")
	return len(locked) + 1
}

func TestListAndOutdatedRestoreMissingLocks(t *testing.T) {
	for _, policy := range []string{"exact", "latest", "held"} {
		t.Run("Tessl "+policy, func(t *testing.T) {
			registry := newTesslJourneyRegistry(t)
			registry.pages[""] = tesslStablePage("1.2.3")
			github := newInProcessJourneyGitHub(t)
			project := newJourneyProject(t, github)
			project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
			request := tesslFixtureSource + "@latest"
			if policy == "exact" {
				request = tesslFixturePin
				// A targeted Tessl install must also reconstruct an ordinary sibling.
				pkg := newJourneySmallPackage(t, "example/alpha", "1.0.0")
				github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
				project.run(0, "install", pkg.source, "--lock-only")
			}
			project.run(0, "install", request, "--lock-only")
			if policy == "held" {
				registry.seedVersion(t, "1.0.0")
				project.run(0, "install", tesslFixtureSource+"@1.0.0", "--hold", "--lock-only")
			}
			checkPrintedLockRepair(t, project, project.composedClient())
		})
	}
	t.Run("GitHub latest pinned and held", func(t *testing.T) {
		project, _, _, _ := journeyMixedProject(t, newInProcessJourneyGitHub(t))
		checkPrintedLockRepair(t, project, project.composedClient())
	})
	t.Run("npm and skills-sh", func(t *testing.T) {
		project := newJourneyProject(t, nil)
		npm := newJourneyNPMRegistry(t)
		npm.seed("1.2.0", journeyPlainArchive(t, "package", journeyNPMFiles(journeyNPMName, "1.2.0", "support")))
		remote := &skillFixture{Remote: dependencytest.NewRemote(), t: t, tip: strings.Repeat("a", 40)}
		ffaRun(t, remote, project.root, 0, "install", skillSource, "--agent", "codex", "--freshness", "none", "--non-interactive")
		ffaRun(t, remote, project.root, 0, "install", "skills-sh:acme/demo#other@"+remote.tip, "--lock-only")
		ffaRun(t, remote, project.root, 0, "install", journeyNPMSource+"@1.2.0", "--lock-only")
		checkPrintedLockRepair(t, project, remote)
	})
}

func checkPrintedLockRepair(t *testing.T, project *journeyProject, remote dependency.Remote) {
	t.Helper()
	t.Chdir(t.TempDir())
	before := loadJourneyState(t, project)
	if err := os.Remove(project.path(dependency.LockFilename)); err != nil {
		t.Fatal(err)
	}
	report := ffaRun(t, remote, project.root, 0, "list")
	if got := ffaRun(t, remote, project.root, 0, "outdated"); got != report {
		t.Fatalf("list: %s; outdated: %s", report, got)
	}
	if len(before.Project.Dependencies) == 1 && before.Project.Dependencies[0].Source == tesslFixtureSource && strings.Contains(report, "also updates") {
		t.Fatal(report)
	}
	var command string
	for _, line := range strings.Split(strings.TrimSpace(report), "\n") {
		var found bool
		if strings.Contains(line, "explicitly run `") {
			command, found = printedTesslInstall(t, line), true
		} else {
			_, command, found = strings.Cut(line, "To repair, run ")
		}
		if found {
			if output, exit := runPrintedRepair(t, remote, command); exit != 0 {
				t.Fatal(output)
			}
		}
	}
	after := loadJourneyState(t, project)
	for _, want := range before.Lock.Dependencies {
		got := journeyLock(t, after, want.Source)
		if got.Requested != want.Requested || got.ContentHash != want.ContentHash || !reflect.DeepEqual(got.Hold, want.Hold) {
			t.Errorf("recovery %q changed %+v to %+v", command, want, got)
		}
	}
	for _, command := range []string{"list", "outdated"} {
		if got := ffaRun(t, remote, project.root, 0, command); strings.Contains(got, "acr install") || strings.Contains(got, "not locked") {
			t.Fatalf("after repair: %s", got)
		}
	}
}

func printedTesslInstall(t *testing.T, message string) string {
	t.Helper()
	_, rest, found := strings.Cut(message, "explicitly run `")
	command, _, closed := strings.Cut(rest, "` to establish one")
	if !found || !closed {
		t.Fatal(message)
	}
	return command
}

// Let the shell interpret the quoting exactly as printed.
func printedArgs(t *testing.T, command string) []string {
	t.Helper()
	args, err := exec.Command("sh", "-c", "acr() { printf '%s\\0' \"$@\"; }; "+command).Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(args), "\x00"), "\x00")
}

func runPrintedRepair(t *testing.T, remote dependency.Remote, command string) (string, int) {
	t.Helper()
	var output bytes.Buffer
	code := runWith(remote, strings.NewReader(""), &output, &output, printedArgs(t, command))
	return output.String(), code
}

func TestListOutdatedMixedLocalRepairs(t *testing.T) {
	for _, scenario := range []string{"fresh machine without lock", "two authorizations", "edited", "renamed", "sibling collision"} {
		t.Run(scenario, func(t *testing.T) {
			github := newInProcessJourneyGitHub(t)
			project, alpha, _, _ := journeyMixedProject(t, github)
			remote := project.composedClient()
			addLocal := func(name string) string {
				dir := project.path(name)
				if err := os.Mkdir(dir, 0700); err != nil {
					t.Fatal(err)
				}
				pkg := newJourneySmallPackage(t, "local/"+name, "1.0.0")
				if err := dependency.ExtractPackageArchive(pkg.archive, dir); err != nil {
					t.Fatal(err)
				}
				project.run(0, "install", "file:"+name)
				return dir
			}
			dir := addLocal("first")
			authorizations := 0
			switch scenario {
			case "fresh machine without lock":
				if err := os.Remove(project.path(dependency.LockFilename)); err != nil {
					t.Fatal(err)
				}
				authorizations = 1
			case "two authorizations":
				addLocal("second")
				authorizations = 2
			case "edited":
				if err := os.WriteFile(filepath.Join(dir, "rules/sibling.md"), []byte("Edited rule.\n"), 0644); err != nil {
					t.Fatal(err)
				}
			case "sibling collision":
				if err := os.WriteFile(filepath.Join(dir, "agent-plugin.yaml"), []byte(journeySmallManifest("example/beta", "1.0.0")), 0644); err != nil {
					t.Fatal(err)
				}
				authorizations = 1
			case "renamed":
				if err := os.WriteFile(filepath.Join(dir, "agent-plugin.yaml"), []byte(journeySmallManifest("local/renamed", "1.0.0")), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if authorizations > 0 {
				t.Setenv("ACR_STATE_HOME", t.TempDir())
			}
			next := newJourneyPackage(t, alpha.fullName, "2.0.0")
			github.SeedRelease(next.fullName, next.tag, next.commit, next.archive)
			t.Chdir(t.TempDir())
			before := loadJourneyState(t, project)
			report := ffaRun(t, remote, project.root, 0, "list")
			if got := ffaRun(t, remote, project.root, 0, "outdated"); got != report {
				t.Fatal(got)
			}
			advice, _, _ := strings.Cut(report, "\n\n")
			for _, format := range []string{"list", "outdated"} {
				out := project.run(0, format, "--json").stdout
				notices := journeyResult(t, out)["notices"].([]any)
				if notices[0].(map[string]any)["message"] != strings.TrimSpace(advice) {
					t.Fatal(out)
				}
			}
			for _, name := range []string{"first", "second"}[:authorizations] {
				if !strings.Contains(report, "local directory \""+name+"\" is not authorized on this machine") {
					t.Fatal(report)
				}
			}
			_, command, ok := strings.Cut(strings.TrimSpace(advice), "also updates packages tracking latest. To repair, run ")
			if !ok {
				t.Fatal(report)
			}
			var authorize string
			if authorizations > 0 {
				_, rest, found := strings.Cut(report, "To authorize and refresh this directory, run ")
				if !found {
					t.Fatal(report)
				}
				authorize, _, _ = strings.Cut(rest, "\n")
			}
			if scenario == "sibling collision" {
				alias := filepath.Join(t.TempDir(), "alias")
				if err := os.Symlink(dir, alias); err != nil {
					t.Fatal(err)
				}
				paths := []string{"first", dir, alias, "first/"}
				if _, err := os.Stat(project.path("FIRST")); err == nil {
					paths = append(paths, "FIRST") // Case-insensitive filesystem.
				} else if !os.IsNotExist(err) {
					t.Fatal(err)
				}
				for _, path := range paths {
					snapshot := project.snapshot()
					out, code := runPrintedRepair(t, remote, cli.ProjectCommand(project.root, "acr", "install", "file:"+path, "--lock-only"))
					project.assertUnchanged(snapshot, "manifest name collision")
					if code != 1 || !strings.Contains(out, "local/first") || !strings.Contains(out, "example/beta") || !strings.Contains(out, "Restore the original package name") {
						t.Errorf("%q: %s", path, out)
					}
				}
				return
			}
			for i := 0; i < authorizations; i++ {
				out, code := runPrintedRepair(t, remote, authorize)
				if code != 0 {
					t.Fatal(out)
				}
				if i+1 < authorizations {
					_, rest, found := strings.Cut(out, "To authorize and refresh this directory, run ")
					authorize, _, _ = strings.Cut(rest, "\n")
					if !found || !strings.Contains(authorize, "file:second") || strings.Contains(out, "acr realize") {
						t.Fatal(out)
					}
				} else if scenario == "two authorizations" {
					_, rest, found := strings.Cut(out, "Run `")
					realize, _, _ := strings.Cut(rest, "`")
					if !found || !strings.HasPrefix(realize, "acr realize --project ") {
						t.Fatal(out)
					}
					if output, exit := runPrintedRepair(t, remote, realize); exit != 0 {
						t.Fatal(output)
					}
				}
				state := loadJourneyState(t, project)
				for _, old := range before.Lock.Dependencies {
					if got := journeyLock(t, state, old.Source); !reflect.DeepEqual(got, old) {
						t.Fatalf("authorization changed %s", old.Source)
					}
				}
				if scenario == "fresh machine without lock" && len(state.Lock.Dependencies) != 1 {
					t.Fatal(state.Lock)
				}
			}
			out, code := runPrintedRepair(t, remote, command)
			if scenario == "renamed" {
				if code != 1 || !strings.Contains(out, "manifest identifies") || !strings.Contains(out, "Restore the original package name") || !reflect.DeepEqual(before, loadJourneyState(t, project)) {
					t.Fatal(out)
				}
				return
			}
			if code != 0 {
				t.Fatal(out)
			}
			after := loadJourneyState(t, project)
			if len(after.Lock.Dependencies) != len(before.Project.Dependencies) || journeyLock(t, after, alpha.source).Commit != next.commit {
				t.Fatal(after.Lock)
			}
			for _, old := range before.Lock.Dependencies {
				if old.Source != alpha.source && old.Kind != dependency.ResolutionLocal && !reflect.DeepEqual(old, journeyLock(t, after, old.Source)) {
					t.Fatalf("changed sibling %s", old.Source)
				}
			}
			ffaRun(t, remote, project.root, 0, "check")
		})
	}
}

func executeReportedStep(t *testing.T, project *journeyProject, report, expected string) string {
	t.Helper()
	start := strings.Index(report, expected)
	if start < 0 {
		t.Fatalf("missing command %q in:\n%s", expected, report)
	}
	command, _, _ := strings.Cut(report[start:], "\n")
	command, _, _ = strings.Cut(command, "`")
	if command != expected {
		t.Fatalf("unexpected command %q, want %q", command, expected)
	}
	out, code := runPrintedRepair(t, project.composedClient(), command)
	if code != 0 {
		t.Fatalf("%s: exit %d: %s", expected, code, out)
	}
	return out
}

func TestInstallUndeclaredTesslIfMissing(t *testing.T) {
	for _, sibling := range []bool{false, true} {
		t.Run(fmt.Sprint(sibling), func(t *testing.T) {
			t.Chdir(t.TempDir())
			newTesslJourneyRegistry(t)
			project := newJourneyProject(t, nil)
			project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
			if sibling {
				dir := t.TempDir()
				if err := dependency.ExtractPackageArchive(newJourneySmallPackage(t, "local/sibling", "1.0.0").archive, dir); err != nil {
					t.Fatal(err)
				}
				project.run(0, "install", "file:"+dir)
				reverify2Put(t, dir, "rules/sibling.md", "Edited rule.\n", 0644)
			}
			out := project.run(1, "install", tesslFixturePin, "--if-missing").output()
			if !strings.Contains(out, tesslFixturePin+" has no content pin") || strings.Contains(out, "local files changed") {
				t.Fatal(out)
			}
			pinned := executeReportedStep(t, project, out, cli.ProjectCommand(project.root, "acr", "install", tesslFixturePin, "--lock-only"))
			if sibling {
				executeReportedStep(t, project, pinned, cli.ProjectCommand(project.root, "acr", "install"))
			} else {
				executeReportedStep(t, project, pinned, cli.ProjectCommand(project.root, "acr", "realize"))
			}
			_, retry, ok := strings.Cut(strings.TrimSpace(out), "Then retry: ")
			if !ok || retry != cli.ProjectCommand(project.root, "acr", "install", "--if-missing")+" -- "+tesslFixturePin {
				t.Fatal(out)
			}
			if result, code := runPrintedRepair(t, project.composedClient(), retry); code != 0 {
				t.Fatal(result)
			}
			project.run(0, "check")
		})
	}
	t.Run("lock-only", func(t *testing.T) {
		newTesslJourneyRegistry(t)
		project := newJourneyProject(t, nil)
		project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
		out := project.run(1, "install", tesslFixturePin, "--if-missing", "--lock-only").output()
		if strings.Contains(out, "Then retry:") {
			t.Fatal(out)
		}
		pinned := executeReportedStep(t, project, out, cli.ProjectCommand(project.root, "acr", "install", tesslFixturePin, "--lock-only"))
		executeReportedStep(t, project, pinned, cli.ProjectCommand(project.root, "acr", "realize"))
		project.run(0, "check")
	})
}

func TestInstallReleaseReplacingAbsentLocal(t *testing.T) {
	t.Chdir(t.TempDir())
	github := newInProcessJourneyGitHub(t)
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	release := newJourneySmallPackage(t, "example/release", "1.0.0")
	github.SeedRelease(release.fullName, release.tag, release.commit, release.archive)
	for _, pkg := range []*journeyPackage{release, newJourneySmallPackage(t, "local/sibling", "1.0.0")} {
		dir := project.path(filepath.Base(pkg.fullName))
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := dependency.ExtractPackageArchive(pkg.archive, dir); err != nil {
			t.Fatal(err)
		}
		project.run(0, "install", "file:"+filepath.Base(dir))
	}
	if err := os.Rename(project.path("release"), project.path("moved")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	out := project.run(1, "install", release.source, "--non-interactive").output()
	if strings.Contains(out, "Restore the local directory") {
		t.Fatal(out)
	}
	executeReportedStep(t, project, out, cli.ProjectCommand(project.root, "acr", "install", "file:sibling", "--lock-only"))
	_, retry, ok := strings.Cut(strings.TrimSpace(out), "Then retry: ")
	if !ok || retry != cli.ProjectCommand(project.root, "acr", "install", "--non-interactive")+" -- "+release.source {
		t.Fatal(out)
	}
	if result, code := runPrintedRepair(t, project.composedClient(), retry); code != 0 {
		t.Fatal(result)
	}
	if got := journeyLock(t, loadJourneyState(t, project), release.source); got.Kind != dependency.ResolutionRelease {
		t.Fatal(got)
	}
	project.run(0, "check")
}

func TestUninstallSharedOnlyEditedLocal(t *testing.T) {
	t.Chdir(t.TempDir())
	project := newJourneyProject(t, nil)
	reverify2Put(t, project.root, "agents.yaml", "schemaVersion: 7\nagents: [grok]\nsharedSkills: true\nfreshness: none\n", 0644)
	var sibling string
	for _, name := range []string{"first", "second"} {
		dir := t.TempDir()
		reverify2Put(t, dir, "agent-plugin.yaml", "schemaVersion: 1\nname: local/"+name+"\nversion: 1.0.0\nsource:\n  repository: https://github.com/local/"+name+"\nartifacts:\n  skills:\n    - id: demo\n      path: skills/demo\n", 0644)
		reverify2Put(t, dir, "skills/demo/SKILL.md", "# Demo\n", 0644)
		project.run(0, "install", "file:"+dir)
		sibling = dir
	}
	state := loadJourneyState(t, project)
	state.Project.Agents = nil
	if err := dependency.WriteState(project.root, state); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"install", "update"} {
		t.Run(command, func(t *testing.T) {
			out := project.run(0, command, "--lock-only").stdout
			executeReportedStep(t, project, out, cli.ProjectCommand(project.root, "acr", "realize"))
		})
	}
	reverify2Put(t, sibling, "skills/demo/SKILL.md", "Edited.\n", 0644)
	out := project.run(0, "uninstall", "github:local/first", "--lock-only").stdout
	executeReportedStep(t, project, out, cli.ProjectCommand(project.root, "acr", "install"))
	executeReportedStep(t, project, out, cli.ProjectCommand(project.root, "acr", "realize"))
	assertProjectAbsent(t, project, ".agents/skills/acr__local__first__demo/SKILL.md")
	project.run(0, "check")
}

func TestCheckOfflineWithUnauthorizedLocal(t *testing.T) {
	t.Chdir(t.TempDir())
	github := newInProcessJourneyGitHub(t)
	project := newJourneyProject(t, github)
	project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	pkg := newJourneySmallPackage(t, "example/remote", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	project.run(0, "install", pkg.source)
	dir := t.TempDir()
	if err := dependency.ExtractPackageArchive(newJourneySmallPackage(t, "aaa/local", "1.0.0").archive, dir); err != nil {
		t.Fatal(err)
	}
	project.run(0, "install", "file:"+dir)
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	project.github = nil
	out := project.run(1, "check").stderr
	if !strings.Contains(out, "local_source_unauthorized") || !strings.Contains(out, pkg.source) || !strings.Contains(out, "offline") {
		t.Fatal(out)
	}
	project.github = github
	// Once connectivity returns, use the directory authorization printed by check.
	result := executeReportedStep(t, project, out, cli.ProjectCommand(project.root, "acr", "install", "file:"+dir, "--lock-only"))
	executeReportedStep(t, project, result, cli.ProjectCommand(project.root, "acr", "realize"))
	project.run(0, "check")
}

func TestLockedPackageVersionRepair(t *testing.T) {
	github := newInProcessJourneyGitHub(t)
	pkg := newJourneySmallPackage(t, "owner/widget", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	for _, ref := range []string{pkg.tag, pkg.commit, "latest", "held"} {
		t.Run(ref, func(t *testing.T) {
			p := newJourneyProject(t, github)
			p.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
			requested := ref
			if ref == "held" {
				requested = "latest"
				next := newJourneySmallPackage(t, "owner/widget", "1.1.0")
				github.SeedRelease(next.fullName, next.tag, next.commit, next.archive)
				p.run(0, "install", pkg.source)
				p.run(0, "install", pkg.source+"@"+pkg.tag, "--hold")
			} else {
				p.run(0, "install", pkg.source+"@"+ref)
			}
			lock := readProjectText(t, p.root, dependency.LockFilename)
			writeProjectText(t, p.root, dependency.LockFilename, strings.Replace(lock, "packageVersion: 1.0.0", "packageVersion: 9.0.0", 1))

			report := p.run(1, "realize").stderr
			command := printedCommand.FindStringSubmatch(report)
			if command == nil || !strings.Contains(report, "restore the reviewed "+dependency.LockFilename+" or remove its "+cli.DiagnosticToken(pkg.source)+" row") {
				t.Fatal(report)
			}
			state := loadJourneyState(t, p)
			state.Lock.Dependencies = nil
			if err := dependency.WriteState(p.root, state); err != nil {
				t.Fatal(err)
			}
			if output, code := runPrintedRepair(t, p.composedClient(), command[1]); code != 0 {
				t.Fatal(output)
			}
			if got := journeyLock(t, loadJourneyState(t, p), pkg.source); got.PackageVersion != pkg.version || got.Requested != requested {
				t.Fatalf("repaired lock = %+v", got)
			}
		})
	}
}
