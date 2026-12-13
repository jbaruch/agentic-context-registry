package lockpolicy

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// gitProject is an empty Git checkout isolated from the machine's Git config.
func gitProject(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_SYSTEM", os.DevNull)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	root := t.TempDir()
	runGit(t, root, "init", "-q")
	return root
}

func runGit(t *testing.T, root string, args ...string) string {
	t.Helper()
	command := exec.Command("git", args...)
	command.Dir = root
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, output)
	}
	return string(output)
}

func writeFile(t *testing.T, root, name, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, root, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// setPolicy stands in for the command: it stores the selection the way the
// real commands do, through the dependency state.
func setPolicy(t *testing.T, root, policy string, track bool) {
	t.Helper()
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"codex"}
	state.Project.Freshness = policy
	if track {
		state.Project.EnableTrackedRealization()
	}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
}

func execute(t *testing.T, root string, command cli.Command, policy string) cli.Result {
	t.Helper()
	inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		if policy != "" {
			setPolicy(t, root, policy, false)
		}
		return cli.Result{Message: "done"}, nil
	})
	result, err := NewApplication(inner).Execute(context.Background(), cli.Invocation{Command: command, ProjectDirectory: root})
	if err != nil {
		t.Fatalf("%s: %v", command, err)
	}
	if result.Message != "done" && result.Message != "done\nWrote "+IgnorePath+"." {
		t.Fatalf("%s result = %+v, want the command's own result", command, result)
	}
	return result
}

// lockIgnored asks Git itself, so the test holds the effect and not the bytes.
func lockIgnored(t *testing.T, root string) bool {
	t.Helper()
	writeFile(t, root, dependency.LockFilename, readFile(t, root, dependency.LockFilename))
	return !strings.Contains(runGit(t, root, "status", "--porcelain", "-uall"), dependency.LockFilename)
}

func assertNoNotices(t *testing.T, result cli.Result) {
	t.Helper()
	if len(result.Notices) != 0 {
		t.Fatalf("notices = %+v, want none", result.Notices)
	}
}

func openProject(t *testing.T, dir string) *os.Root {
	t.Helper()
	root, err := realize.OpenProjectRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := root.Close(); err != nil {
			t.Error(err)
		}
	})
	return root
}

func assertOneConflict(t *testing.T, result cli.Result, fragments ...string) {
	t.Helper()
	if len(result.Notices) != 1 || result.Notices[0].Code != CodeConflict {
		t.Fatalf("notices = %+v, want one %s", result.Notices, CodeConflict)
	}
	for _, fragment := range fragments {
		if !strings.Contains(result.Notices[0].Message, fragment) {
			t.Errorf("notice %q does not name %q", result.Notices[0].Message, fragment)
		}
	}
}

func TestInitAppliesTheRuleForEachPolicy(t *testing.T) {
	for _, test := range []struct {
		policy  string
		ignored bool
		want    string
	}{
		{policy: "install", ignored: true, want: ignoreBlock},
		{policy: "outdated", ignored: false, want: commitBlock},
		{policy: "none", ignored: false, want: commitBlock},
	} {
		t.Run(test.policy, func(t *testing.T) {
			root := gitProject(t)
			// A broad rule of the user's own: it must survive, and the lock
			// must still be committable where the policy says so.
			writeFile(t, root, ".gitignore", "/.agents/*\n!/.agents/.gitignore\n")
			result := execute(t, root, cli.CommandInit, test.policy)
			assertNoNotices(t, result)
			if got := readFile(t, root, IgnorePath); got != test.want {
				t.Fatalf("%s = %q, want %q", IgnorePath, got, test.want)
			}
			if got := lockIgnored(t, root); got != test.ignored {
				t.Fatalf("lock ignored = %t, want %t", got, test.ignored)
			}
			if got := readFile(t, root, ".gitignore"); got != "/.agents/*\n!/.agents/.gitignore\n" {
				t.Fatalf("root .gitignore was rewritten: %q", got)
			}
		})
	}
}

func TestPolicyChangeFlipsTheRuleAndKeepsUserLines(t *testing.T) {
	root := gitProject(t)
	execute(t, root, cli.CommandInit, "outdated")
	writeFile(t, root, IgnorePath, "/.acr-applied.json\n"+commitBlock+"notes/\n")

	// Every command that can store a policy applies its change.
	assertNoNotices(t, execute(t, root, cli.CommandInstall, "install"))
	if got := readFile(t, root, IgnorePath); got != "/.acr-applied.json\n"+ignoreBlock+"notes/\n" {
		t.Fatalf("after outdated -> install: %q", got)
	}
	if !lockIgnored(t, root) {
		t.Fatal("lock is not ignored after changing to install")
	}
	assertNoNotices(t, execute(t, root, cli.CommandRealize, "none"))
	if got := readFile(t, root, IgnorePath); got != "/.acr-applied.json\n"+commitBlock+"notes/\n" {
		t.Fatalf("after install -> none: %q", got)
	}
	if lockIgnored(t, root) {
		t.Fatal("lock is still ignored after changing to none")
	}
}

func TestUnchangedPolicyLeavesTheFileToInit(t *testing.T) {
	root := gitProject(t)
	setPolicy(t, root, "install", false)
	for _, command := range []cli.Command{cli.CommandInstall, cli.CommandRealize, cli.CommandUninstall} {
		assertNoNotices(t, execute(t, root, command, "install"))
	}
	if got := readFile(t, root, IgnorePath); got != "" {
		t.Fatalf("a command that changed no policy wrote %s: %q", IgnorePath, got)
	}
	// An existing project adopts the rule by running init again, and an
	// agreeing block is not rewritten.
	execute(t, root, cli.CommandInit, "")
	if got := readFile(t, root, IgnorePath); got != ignoreBlock {
		t.Fatalf("init on an existing project: %q, want %q", got, ignoreBlock)
	}
}

// A first install stores its policy before it resolves the dependency. When
// that fails, the rule is still applied, and the command's error is kept.
func TestFailedFirstInstallStillAppliesTheStoredPolicy(t *testing.T) {
	root := gitProject(t)
	failure := errors.New("cannot resolve the dependency")
	inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		setPolicy(t, root, "install", false)
		return cli.Result{}, failure
	})
	result, err := NewApplication(inner).Execute(context.Background(), cli.Invocation{Command: cli.CommandInstall, ProjectDirectory: root})
	if result.LockPolicyPath != IgnorePath {
		t.Fatalf("missing policy write: %+v", result)
	}
	if !errors.Is(err, failure) {
		t.Fatalf("error = %v, want the command's own failure", err)
	}
	if got := readFile(t, root, IgnorePath); got != ignoreBlock {
		t.Fatalf("%s = %q, want %q after the failed install", IgnorePath, got, ignoreBlock)
	}
	// The retry changes no policy and must leave the converged file alone.
	assertNoNotices(t, execute(t, root, cli.CommandInstall, "install"))
	if got := readFile(t, root, IgnorePath); got != ignoreBlock {
		t.Fatalf("retry rewrote %s: %q", IgnorePath, got)
	}
}

// A command that finished before another init changed the policy must apply
// the policy stored when it holds the claim, not the one it saw.
func TestRuleFollowsThePolicyStoredWhenTheClaimIsHeld(t *testing.T) {
	root := gitProject(t)
	setPolicy(t, root, "install", false)
	selected := openProject(t, root)
	project, _, err := write(selected)
	if err != nil || project.Freshness != "install" {
		t.Fatalf("write = %+v, %v", project, err)
	}
	setPolicy(t, root, "none", false) // the concurrent init finished
	writeFile(t, root, IgnorePath, "")
	notices, err := apply(t.Context(), selected, project, &cli.Result{})
	if err != nil || len(notices) != 0 {
		t.Fatalf("Apply = %+v, %v", notices, err)
	}
	if got := readFile(t, root, IgnorePath); got != commitBlock {
		t.Fatalf("%s = %q, want the stored policy's block %q", IgnorePath, got, commitBlock)
	}
	if lockIgnored(t, root) {
		t.Fatal("lock is ignored under the stored policy none")
	}
}

func TestDryRunFailureAndUnconfiguredProjectsWriteNothing(t *testing.T) {
	failure := errors.New("refused")
	for name, test := range map[string]struct {
		invocation cli.Invocation
		policy     string
		configured bool
		err        error
	}{
		"dry run":             {invocation: cli.Invocation{Command: cli.CommandInit, DryRun: true}},
		"rejected init":       {invocation: cli.Invocation{Command: cli.CommandInit}, configured: true, err: &cli.Error{Code: "usage", ExitCode: cli.ExitUsage, Message: "unknown agent"}},
		"failed command":      {invocation: cli.Invocation{Command: cli.CommandInit}, err: failure},
		"unconfigured":        {invocation: cli.Invocation{Command: cli.CommandInit}},
		"other command":       {invocation: cli.Invocation{Command: cli.CommandCheck}},
		"producer conversion": {invocation: cli.Invocation{Command: cli.CommandMigrate, Subcommand: "tessl-plugin"}, policy: "install"},
	} {
		t.Run(name, func(t *testing.T) {
			root := gitProject(t)
			if test.configured {
				setPolicy(t, root, "install", false)
			}
			test.invocation.ProjectDirectory = root
			inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
				if test.policy != "" {
					setPolicy(t, root, test.policy, false)
				}
				return cli.Result{}, test.err
			})
			if _, err := NewApplication(inner).Execute(context.Background(), test.invocation); !errors.Is(err, test.err) {
				t.Fatalf("error = %v, want %v", err, test.err)
			}
			if got := readFile(t, root, IgnorePath); got != "" {
				t.Fatalf("%s = %q, want no file", IgnorePath, got)
			}
		})
	}
}

func TestEnablingTrackingMakesTheInstallLockCommittable(t *testing.T) {
	root := gitProject(t)
	execute(t, root, cli.CommandInit, "install")
	inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		setPolicy(t, root, "install", true)
		return cli.Result{}, nil
	})
	result, err := NewApplication(inner).Execute(context.Background(), cli.Invocation{Command: cli.CommandRealize, ProjectDirectory: root})
	if err != nil {
		t.Fatal(err)
	}
	assertNoNotices(t, result)
	if lockIgnored(t, root) {
		t.Fatal("enabling tracking left the lock ignored")
	}
}

// Git never reads inside an excluded directory, so no negation can re-include
// the lock there: neither ACR's block nor the user's own "!" line.
func TestWholeDirectoryExclusionIsReportedNotEdited(t *testing.T) {
	for name, test := range map[string]struct {
		rules    string
		location string
	}{
		"directory rule":                  {rules: "build/\n.agents/\n", location: ".gitignore:2"},
		"directory rule with negation":    {rules: "# generated\n.tessl/\n.agents/\n!.agents/registry.lock\n", location: ".gitignore:3"},
		"anchored name":                   {rules: "/.agents\n", location: ".gitignore:1"},
		"wildcard matching the directory": {rules: ".*\n", location: ".gitignore:1"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, policy := range []string{"outdated", "none"} {
				root := gitProject(t)
				writeFile(t, root, ".gitignore", test.rules)
				result := execute(t, root, cli.CommandInit, policy)
				assertOneConflict(t, result, test.location, "whole .agents directory", dependency.LockFilename, "freshness "+policy,
					"ACR did not edit", "'.agents/*' followed by '!.agents/registry.lock'", "acr init")
				if got := readFile(t, root, ".gitignore"); got != test.rules {
					t.Fatalf("root .gitignore was rewritten: %q", got)
				}
				if got := readFile(t, root, IgnorePath); got != commitBlock {
					t.Fatalf("%s = %q, want %q", IgnorePath, got, commitBlock)
				}
				if !lockIgnored(t, root) {
					t.Fatal("fixture: the user rule should still ignore the lock")
				}
			}
		})
	}
}

// The remedy the notice names is the shape ACR's block can re-include under,
// and it keeps the shared file itself committable.
func TestReincludableShapeLeavesTheLockCommittable(t *testing.T) {
	for _, rules := range []string{".agents/*\n!.agents/registry.lock\n!.agents/.gitignore\n", "/.agents/**\n!/.agents/.gitignore\n"} {
		root := gitProject(t)
		writeFile(t, root, ".gitignore", rules)
		assertNoNotices(t, execute(t, root, cli.CommandInit, "outdated"))
		if lockIgnored(t, root) {
			t.Fatalf("lock is ignored under %q", rules)
		}
	}
}

func TestIgnoredRuleFileUnderCommittablePolicyIsReported(t *testing.T) {
	for _, policy := range []string{"outdated", "none"} {
		root := gitProject(t)
		writeFile(t, root, ".gitignore", ".agents/*\n!.agents/registry.lock\n")
		result := execute(t, root, cli.CommandInit, policy)
		assertOneConflict(t, result, ".gitignore:1", IgnorePath, "other clones", "lock policy")
		if lockIgnored(t, root) {
			t.Fatalf("lock is ignored under %s", policy)
		}
	}
}

func TestIgnoreSourcePathWithColon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not support colons in filenames")
	}
	root := gitProject(t)
	const excludes = "global:ignore"
	runGit(t, root, "config", "core.excludesFile", filepath.Join(root, excludes))
	writeFile(t, root, excludes, "!"+IgnorePath+"\n")
	assertNoNotices(t, execute(t, root, cli.CommandInit, "outdated"))

	writeFile(t, root, excludes, IgnorePath+"\n")
	assertOneConflict(t, execute(t, root, cli.CommandInit, ""), excludes+":1", "ignores "+IgnorePath)
}

func TestUnreadableIgnoreFileFailsInspection(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod does not restrict file reads on Windows")
	}
	root := gitProject(t)
	writeFile(t, root, ".gitignore", "/unrelated\n")
	ignorePath := filepath.Join(root, ".gitignore")
	if err := os.Chmod(ignorePath, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(ignorePath); err == nil {
		t.Skip("chmod did not prevent reading .gitignore")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}

	for _, test := range []struct {
		name    string
		pattern string
	}{
		{name: "no match", pattern: "/unrelated\n"},
		{name: "match", pattern: "/registry.lock\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeFile(t, root, IgnorePath, test.pattern)
			_, err := decidingRule(context.Background(), root, dependency.LockFilename, false)
			if err == nil || !strings.Contains(err.Error(), "unable to access '.gitignore': Permission denied") {
				t.Fatalf("inspection error = %v, want Git's unreadable .gitignore warning", err)
			}
		})
	}
}

func TestConflictingUserRuleIsReportedNotEdited(t *testing.T) {
	for policy, edited := range map[string]string{
		"none":    commitBlock + "/registry.lock\n",
		"install": ignoreBlock + "!/registry.lock\n",
	} {
		t.Run(policy, func(t *testing.T) {
			root := gitProject(t)
			execute(t, root, cli.CommandInit, policy)
			writeFile(t, root, IgnorePath, edited)
			result := execute(t, root, cli.CommandInit, "")
			assertOneConflict(t, result, IgnorePath+":4", dependency.LockFilename, "freshness "+policy, "ACR did not edit", "remove it", "acr init")
			if got := readFile(t, root, IgnorePath); got != edited {
				t.Fatalf("%s was rewritten: %q", IgnorePath, got)
			}
		})
	}
}

func TestTrackedLockUnderInstallIsReportedNotUntracked(t *testing.T) {
	root := gitProject(t)
	execute(t, root, cli.CommandInit, "outdated")
	runGit(t, root, "add", "--", dependency.LockFilename, IgnorePath)
	result := execute(t, root, cli.CommandInstall, "install")
	assertOneConflict(t, result, "tracked by Git", "git rm --cached -- "+dependency.LockFilename)
	if tracked := runGit(t, root, "ls-files", "--", dependency.LockFilename); strings.TrimSpace(tracked) != dependency.LockFilename {
		t.Fatalf("index entry for the lock = %q, want it left in place", tracked)
	}
}

// Another rule ignoring the lock here says nothing reliable about other
// clones: it may be checkout-local, or a negation may decide the lock there.
// The block is what has to reach them, so an ignored block file is reported.
func TestIgnoredRuleFileUnderInstallIsReportedWhateverElseIgnoresTheLock(t *testing.T) {
	for name, test := range map[string]struct{ file, rules, location string }{
		"literal negation":       {".gitignore", "/.agents/*\n!/.agents/registry.lock\n", ".gitignore:1"},
		"checkout-local exclude": {".git/info/exclude", ".agents/*\n", ".git/info/exclude:1"},
		"wildcard negation":      {".gitignore", ".agents/*\n!.agents/*.lock\n", ".gitignore:1"},
		"broad negation":         {".gitignore", ".agents/*\n!*.lock\n", ".gitignore:1"},
		"broader rule alone":     {".gitignore", "/.agents/*\n", ".gitignore:1"},
	} {
		t.Run(name, func(t *testing.T) {
			root := gitProject(t)
			writeFile(t, root, test.file, test.rules)
			result := execute(t, root, cli.CommandInit, "install")
			assertOneConflict(t, result, test.location, IgnorePath, "other clones", "lock policy")
			if !lockIgnored(t, root) {
				t.Fatal("lock is not ignored")
			}
		})
	}
}

// A tracked block file is committed whatever the rules say, so it reaches
// other clones and nothing is reported under any policy.
func TestTrackedRuleFileIsNotReported(t *testing.T) {
	for _, policy := range []string{"install", "outdated", "none"} {
		t.Run(policy, func(t *testing.T) {
			root := gitProject(t)
			writeFile(t, root, ".gitignore", ".agents/*\n")
			if policy != "install" {
				writeFile(t, root, ".gitignore", ".agents/*\n!.agents/registry.lock\n")
			}
			execute(t, root, cli.CommandInit, policy)
			runGit(t, root, "add", "-f", "--", IgnorePath)
			assertNoNotices(t, execute(t, root, cli.CommandInit, ""))
			if lockIgnored(t, root) != (policy == "install") {
				t.Fatalf("lock ignored = %t under %s", policy != "install", policy)
			}
		})
	}
}

func TestTrackedLockUnderCommittablePolicy(t *testing.T) {
	for _, policy := range []string{"outdated", "none"} {
		t.Run(policy, func(t *testing.T) {
			root := gitProject(t)
			assertNoNotices(t, execute(t, root, cli.CommandInit, policy))
			writeFile(t, root, dependency.LockFilename, readFile(t, root, dependency.LockFilename))
			runGit(t, root, "add", "--", dependency.LockFilename)
			writeFile(t, root, ".gitignore", ".agents/\n")

			result := execute(t, root, cli.CommandInit, "")
			assertOneConflict(t, result, ".gitignore:1", IgnorePath, "other clones")

			runGit(t, root, "add", "-f", "--", IgnorePath)
			assertNoNotices(t, execute(t, root, cli.CommandInit, ""))
		})
	}
}

// An interrupted realization that journaled .agents/.gitignore still has to
// restore it. Writing the block first would leave bytes matching neither
// journal image and strand every later recovery, so the write waits.
func TestBlockWriteWaitsForARecoveryThatOwnsTheIgnoreFile(t *testing.T) {
	const crashRoot, crashTarget = "ACR_LOCKPOLICY_CRASH_ROOT", "ACR_LOCKPOLICY_CRASH_TARGET"
	const before, after = "# mine\n", "# mine\n# theirs\n"
	if root := os.Getenv(crashRoot); root != "" {
		err := realize.ApplyFileTransactionWithHooks(root, []realize.FileTransactionEdit{{
			Path: os.Getenv(crashTarget), Operation: "splice", Before: []byte(before), After: []byte(after), BeforeMode: 0o644, AfterMode: 0o644,
		}}, nil, realize.FileTransactionHooks{AfterEdit: func(int, realize.FileTransactionEdit) error {
			os.Exit(85)
			return nil
		}})
		t.Fatalf("writer returned instead of crashing: %v", err)
	}
	crash := func(t *testing.T, root, target string) {
		t.Helper()
		writeFile(t, root, target, before)
		child := exec.Command(os.Args[0], "-test.run=^TestBlockWriteWaitsForARecoveryThatOwnsTheIgnoreFile$")
		child.Env = append(os.Environ(), crashRoot+"="+root, crashTarget+"="+target)
		output, err := child.CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 85 {
			t.Fatalf("interrupted writer: %v\n%s", err, output)
		}
	}
	initTo := func(root, policy string) error {
		inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
			setPolicy(t, root, policy, false)
			return cli.Result{}, nil
		})
		_, err := NewApplication(inner).Execute(context.Background(), cli.Invocation{Command: cli.CommandInit, ProjectDirectory: root})
		return err
	}
	t.Run("journal owns the ignore file", func(t *testing.T) {
		root := gitProject(t)
		setPolicy(t, root, "install", false)
		crash(t, root, IgnorePath)
		err := initTo(root, "none")
		var conflict *realize.RecoveryConflictError
		if !errors.As(err, &conflict) || !strings.Contains(err.Error(), IgnorePath) {
			t.Fatalf("error = %v, want a recovery conflict naming %s", err, IgnorePath)
		}
		if got := readFile(t, root, IgnorePath); got != after {
			t.Fatalf("%s = %q, want the interrupted bytes %q left alone", IgnorePath, got, after)
		}
		if err := realize.RecoverTransactions(context.Background(), root); err != nil {
			t.Fatalf("recovery after the refused write: %v", err)
		}
		if err := initTo(root, "none"); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, root, IgnorePath); got != before+commitBlock {
			t.Fatalf("%s = %q, want %q after recovery", IgnorePath, got, before+commitBlock)
		}
	})
	t.Run("journal owns another file", func(t *testing.T) {
		root := gitProject(t)
		setPolicy(t, root, "install", false)
		crash(t, root, ".cursor/rules/generated.mdc")
		if err := initTo(root, "none"); err != nil {
			t.Fatalf("a disjoint journal blocked the block write: %v", err)
		}
		if got := readFile(t, root, IgnorePath); got != commitBlock {
			t.Fatalf("%s = %q, want %q", IgnorePath, got, commitBlock)
		}
	})
}

// When the command failed and the rule could not be applied either, both
// failures are reported and neither claims the command completed.
func TestFailedCommandAndFailedRuleDoNotClaimCompletion(t *testing.T) {
	root := gitProject(t)
	const broken = "# BEGIN ACR LOCK POLICY\n/registry.lock\n"
	writeFile(t, root, IgnorePath, broken)
	failure := errors.New("cannot resolve the dependency")
	inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		setPolicy(t, root, "none", false)
		return cli.Result{}, failure
	})
	_, err := NewApplication(inner).Execute(context.Background(), cli.Invocation{Command: cli.CommandInstall, ProjectDirectory: root})
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "lockfile ignore rule") || !strings.Contains(err.Error(), "acr init") {
		t.Fatalf("error = %v, want the command's failure and the rule's", err)
	}
	if strings.Contains(err.Error(), "the command completed") {
		t.Fatalf("error = %v, claims a failed command completed", err)
	}
}

func TestFailedCommandReportsPostCommandStateReadFailure(t *testing.T) {
	dir := t.TempDir()
	failure := errors.New("cannot resolve the dependency")
	inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		writeFile(t, dir, dependency.ProjectFilename, "schemaVersion: [")
		return cli.Result{}, failure
	})
	result, err := NewApplication(inner).Execute(t.Context(), cli.Invocation{Command: cli.CommandInstall, ProjectDirectory: dir})
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "load agents.yaml") ||
		!strings.Contains(err.Error(), "acr init") || strings.Contains(err.Error(), "the command completed") {
		t.Fatalf("error = %v, want both failures and recovery guidance", err)
	}
	if result.LockPolicyPath != "" || readFile(t, dir, IgnorePath) != "" {
		t.Fatalf("wrote a rule for unreadable state: %+v", result)
	}
}

func TestProjectOutsideGitGetsTheRuleAndNoNotices(t *testing.T) {
	root := t.TempDir()
	// A parent checkout must not make this directory look like one.
	t.Setenv("GIT_CEILING_DIRECTORIES", filepath.Dir(root))
	assertNoNotices(t, execute(t, root, cli.CommandInit, "install"))
	if got := readFile(t, root, IgnorePath); got != ignoreBlock {
		t.Fatalf("%s = %q, want %q", IgnorePath, got, ignoreBlock)
	}
}

func TestBareGitRepositoryGetsTheRuleAndNoNotices(t *testing.T) {
	root := t.TempDir()
	runGit(t, root, "init", "--bare", "-q")
	assertNoNotices(t, execute(t, root, cli.CommandInit, "install"))
}

func TestGitDiscoveryFailureIsReported(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, ".git", "invalid gitfile\n")
	setPolicy(t, root, "install", false)
	writeFile(t, root, IgnorePath, ignoreBlock)

	result := execute(t, root, cli.CommandInit, "")
	if len(result.Notices) != 1 || result.Notices[0].Code != "git_access_failed" ||
		!strings.Contains(result.Notices[0].Message, "invalid gitfile format") {
		t.Fatalf("notices = %+v, want Git's discovery diagnostic", result.Notices)
	}
}

func TestGitDiscoveryCancellationIsReturned(t *testing.T) {
	root := gitProject(t)
	setPolicy(t, root, "install", false)
	writeFile(t, root, IgnorePath, ignoreBlock)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		cancel()
		return cli.Result{}, nil
	})

	result, err := NewApplication(inner).Execute(ctx, cli.Invocation{Command: cli.CommandInit, ProjectDirectory: root})
	if !errors.Is(err, context.Canceled) || len(result.Notices) != 0 {
		t.Fatalf("Execute = %+v, %v, want a cancellation error", result, err)
	}
}

func TestAgreeingIgnoreSymlinkIsRefused(t *testing.T) {
	root := gitProject(t)
	setPolicy(t, root, "install", false)
	external := t.TempDir()
	writeFile(t, external, "ignore", ignoreBlock)
	target := filepath.Join(external, "ignore")
	if err := os.Symlink(target, filepath.Join(root, IgnorePath)); err != nil {
		t.Fatal(err)
	}

	_, err := apply(t.Context(), openProject(t, root), dependency.Project{Freshness: "install"}, &cli.Result{})
	if err == nil || !strings.Contains(err.Error(), IgnorePath) || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("Apply error = %v, want a regular-file refusal for %s", err, IgnorePath)
	}
	if got := readFile(t, external, "ignore"); got != ignoreBlock {
		t.Fatalf("symlink target = %q, want it preserved", got)
	}
}

func TestBrokenMarkersFailAfterTheCommandWithARetry(t *testing.T) {
	root := gitProject(t)
	const broken = "# BEGIN ACR LOCK POLICY\n/registry.lock\n"
	writeFile(t, root, IgnorePath, broken)
	inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		setPolicy(t, root, "none", false)
		return cli.Result{Message: "done"}, nil
	})
	result, err := NewApplication(inner).Execute(context.Background(), cli.Invocation{Command: cli.CommandInit, ProjectDirectory: root})
	if err == nil || !strings.Contains(err.Error(), "the command completed") || !strings.Contains(err.Error(), "acr init") {
		t.Fatalf("error = %v, want a refusal that says the command completed and how to retry", err)
	}
	if result.Message != "done" {
		t.Fatalf("result = %+v, want the command's own result kept", result)
	}
	if got := readFile(t, root, IgnorePath); got != broken {
		t.Fatalf("%s was rewritten: %q", IgnorePath, got)
	}
}

func TestClaimedPolicySurvivesCheckoutReplacement(t *testing.T) {
	dir := gitProject(t)
	setPolicy(t, dir, "install", false)
	root, release, err := realize.ClaimSetupMutation(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := release(); err != nil {
			t.Error(err)
		}
	}()
	moved := filepath.Join(t.TempDir(), "original")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	setPolicy(t, dir, "none", false)
	if _, _, err := writeClaimed(root); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, moved, IgnorePath); got != ignoreBlock {
		t.Fatalf("original checkout got %q", got)
	}
}

func TestLockPolicyRefusesCheckoutReplacementDuringDelegation(t *testing.T) {
	parent := t.TempDir()
	dir, moved := filepath.Join(parent, "checkout"), filepath.Join(parent, "original")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	inner := cli.ApplicationFunc(func(context.Context, cli.Invocation) (cli.Result, error) {
		setPolicy(t, dir, "install", false)
		if err := os.Rename(dir, moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		setPolicy(t, dir, "none", false)
		return cli.Result{}, nil
	})
	result, err := NewApplication(inner).Execute(t.Context(), cli.Invocation{Command: cli.CommandInit, ProjectDirectory: dir})
	if err == nil || !strings.Contains(err.Error(), "verify selected project directory") ||
		!strings.Contains(err.Error(), "acr init") {
		t.Fatalf("error = %v, want checkout replacement refusal and recovery guidance", err)
	}
	if result.LockPolicyPath != "" || readFile(t, dir, IgnorePath) != "" || readFile(t, moved, IgnorePath) != "" {
		t.Fatalf("wrote a rule after checkout replacement: %+v", result)
	}
}
