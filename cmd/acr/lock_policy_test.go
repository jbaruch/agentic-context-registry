package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

const (
	lockIgnoreBlock = "# BEGIN ACR LOCK POLICY\n/registry.lock\n# END ACR LOCK POLICY\n"
	lockCommitBlock = "# BEGIN ACR LOCK POLICY\n!/registry.lock\n# END ACR LOCK POLICY\n"
)

// newLockPolicyProject is a journey project inside its own Git checkout,
// isolated from the machine's Git configuration.
func newLockPolicyProject(t *testing.T) *journeyProject {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	return newGitJourneyProject(t)
}

// lockCommittable reports whether Git offers the lock for staging.
func lockCommittable(t *testing.T, project *journeyProject) bool {
	t.Helper()
	return strings.Contains(journeyGit(t, project.root, "status", "--porcelain", "-uall"), dependency.LockFilename)
}

func TestInitWritesTheLockRuleForItsPolicy(t *testing.T) {
	project := newLockPolicyProject(t)

	run := project.run(0, "init", "--agent", "codex", "--freshness", "outdated", "--non-interactive")
	if run.stderr != "" {
		t.Fatalf("init reported: %s", run.stderr)
	}
	if got := readProjectFile(t, project, ".agents/.gitignore"); got != lockCommitBlock {
		t.Fatalf(".agents/.gitignore = %q, want %q", got, lockCommitBlock)
	}
	if !lockCommittable(t, project) {
		t.Fatal("freshness outdated left the lock ignored")
	}

	before := project.snapshot()
	project.run(0, "init", "--non-interactive")
	project.assertUnchanged(before, "init with the rule already current")

	project.run(0, "init", "--freshness", "install", "--non-interactive")
	if got := readProjectFile(t, project, ".agents/.gitignore"); got != lockIgnoreBlock {
		t.Fatalf(".agents/.gitignore = %q, want %q", got, lockIgnoreBlock)
	}
	if lockCommittable(t, project) {
		t.Fatal("freshness install left the lock committable")
	}

	before = project.snapshot()
	project.run(0, "init", "--freshness", "none", "--non-interactive", "--dry-run")
	project.assertUnchanged(before, "dry-run init")
}

func TestTrackedRealizationVerifiesInFreshClone(t *testing.T) {
	for _, policy := range []string{"install", "outdated", "none"} {
		t.Run(policy, func(t *testing.T) {
			project := newLockPolicyProject(t)
			project.run(0, "init", "--track", "--agent", "codex", "--freshness", policy, "--non-interactive")
			project.run(0, "realize")
			journeyGit(t, project.root, "add", "-A")
			journeyGit(t, project.root, "commit", "-qm", "Record tracked realization")
			clone := newJourneyProject(t, nil)
			journeyGit(t, clone.root, "clone", "-q", project.root, ".")
			clone.run(0, "verify")
		})
	}
}

func TestFirstInstallAndPolicyChangeKeepTheLockRuleCurrent(t *testing.T) {
	project := newLockPolicyProject(t)
	pkg := newJourneyPackage(t, "local/example", "1.0.0")
	source := filepath.Join(t.TempDir(), "plugin")
	if err := os.Mkdir(source, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
		t.Fatal(err)
	}

	run := project.run(0, "install", source, "--lock-only", "--agent", "codex", "--freshness", "install", "--non-interactive", "--json")
	result := journeyResult(t, run.stdout)
	notices, _ := result["notices"].([]any)
	if result["lockPolicyPath"] != ".agents/.gitignore" || len(notices) != 1 || notices[0].(map[string]any)["code"] != "local_dependency" {
		t.Fatal(run.stdout)
	}
	if got := readProjectFile(t, project, ".agents/.gitignore"); got != lockIgnoreBlock {
		t.Fatalf("after first install: .agents/.gitignore = %q, want %q", got, lockIgnoreBlock)
	}
	project.run(0, "realize")
	if got := readProjectFile(t, project, ".agents/.gitignore"); got != lockIgnoreBlock+"/.acr-applied.json\n" {
		t.Fatalf("after realize: .agents/.gitignore = %q", got)
	}
	if lockCommittable(t, project) {
		t.Fatal("freshness install left the lock committable")
	}

	// A later install that stores another policy flips the rule in place.
	project.run(0, "install", source, "--freshness", "outdated", "--non-interactive")
	const want = lockCommitBlock + "/.acr-applied.json\n"
	if got := readProjectFile(t, project, ".agents/.gitignore"); got != want {
		t.Fatalf("after outdated: .agents/.gitignore = %q, want %q", got, want)
	}
	if !lockCommittable(t, project) {
		t.Fatal("freshness outdated left the lock ignored")
	}
	// The negation is ACR's own: realization must not answer it with a
	// second receipt rule.
	project.run(0, "realize")
	project.run(0, "check")
	if got := readProjectFile(t, project, ".agents/.gitignore"); got != want {
		t.Fatalf("after realize: .agents/.gitignore = %q, want %q", got, want)
	}
}

func TestInitReportsAUserRuleItWillNotEdit(t *testing.T) {
	project := newLockPolicyProject(t)
	const userRules = "build/\n.agents/\n"
	if err := os.WriteFile(project.path(".gitignore"), []byte(userRules), 0o644); err != nil {
		t.Fatal(err)
	}
	run := project.run(0, "init", "--agent", "codex", "--freshness", "none", "--non-interactive")
	for _, fragment := range []string{"lock_policy_conflict", ".gitignore:2", dependency.LockFilename, "ACR did not edit", "'.agents/*' followed by '!.agents/registry.lock'"} {
		if !strings.Contains(run.stderr, fragment) {
			t.Errorf("notice %q does not name %q", run.stderr, fragment)
		}
	}
	if content := readProjectFile(t, project, ".gitignore"); content != userRules {
		t.Fatalf("root .gitignore = %q, want it untouched", content)
	}
}

func TestInitReportsOnlyActualLockPolicyWrites(t *testing.T) {
	project := newLockPolicyProject(t)
	run := project.run(0, "init", "--agent", "codex", "--freshness", "install", "--non-interactive")
	if !strings.Contains(run.stdout, "Wrote .agents/.gitignore") {
		t.Fatal(run.stdout)
	}
	if err := os.Remove(project.path(".agents/.gitignore")); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []bool{true, false} {
		run := project.run(0, "init", "--non-interactive", "--json")
		if strings.Contains(run.stdout, `"lockPolicyPath":".agents/.gitignore"`) != changed ||
			strings.Contains(run.stdout, `"changed":true`) != changed ||
			strings.Contains(run.stdout, `"changed":false`) == changed ||
			readProjectFile(t, project, ".agents/.gitignore") != lockIgnoreBlock {
			t.Fatalf("want changed=%t, got %s", changed, run.stdout)
		}
	}
}

func TestFailedFirstInstallRendersLockPolicyFailure(t *testing.T) {
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			project := newLockPolicyProject(t)
			const broken = "# BEGIN ACR LOCK POLICY\n/registry.lock\n"
			writeProjectText(t, project.root, ".agents/.gitignore", broken)
			args := []string{"install", "./missing", "--agent", "codex", "--freshness", "install", "--non-interactive"}
			if format == "json" {
				args = append(args, "--json")
			}
			run := project.run(1, args...)
			message := run.stderr
			if format == "json" {
				diagnostic := journeyError(t, run.stderr)
				if diagnostic["code"] != "local_source_unavailable" {
					t.Fatalf("install error code changed: %s", run.stderr)
				}
				message, _ = diagnostic["message"].(string)
			}
			for _, want := range []string{"no such file or directory", "lockfile ignore rule", "acr init"} {
				if !strings.Contains(message, want) {
					t.Errorf("diagnostic lacks %q: %s", want, message)
				}
			}
			if strings.Contains(message, "the command completed") || readProjectFile(t, project, ".agents/.gitignore") != broken {
				t.Fatalf("failed install reported completion or rewrote the rule: %s", message)
			}
		})
	}
}
