package realizeapp

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const exclusionFixtureState = "state.txt"

func exerciseExclusionInterruption(t *testing.T, child, journalID string) {
	t.Helper()
	if owner := os.Getenv(child); owner != "" {
		desired := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{
			{Path: "output.md", Ownership: realize.OwnershipGenerated},
		}}
		err := realize.ApplyFileTransactionWithGitExclusion(t.Context(), owner, desired, func(realize.Ledger) ([]realize.FileTransactionEdit, error) {
			return []realize.FileTransactionEdit{{Path: exclusionFixtureState, Operation: "splice",
				Before: []byte("before\n"), BeforeMode: 0o644, After: []byte("after\n"), AfterMode: 0o644}}, nil
		}, func() error {
			os.Exit(85)
			return nil
		}, realize.FileTransactionHooks{TransactionID: func() (string, error) { return journalID, nil }})
		t.Fatalf("transaction did not reach interruption: %v", err)
	}
}

func interruptExclusion(t *testing.T, child, owner string) {
	t.Helper()
	crash := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$")
	crash.Env = append(crash.Environ(), child+"="+owner)
	var exited *exec.ExitError
	if out, err := crash.CombinedOutput(); !errors.As(err, &exited) || exited.ExitCode() != 85 {
		t.Fatalf("transaction did not interrupt: %v\n%s", err, out)
	}
}

func TestPrepareExclusionWithoutInterruptedUpdate(t *testing.T) {
	parent := t.TempDir()
	gitFixtureCommand(t, parent, "init", "-q")
	t.Setenv("GIT_CEILING_DIRECTORIES", parent)
	project := filepath.Join(parent, "project")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	app := NewApplication(nil)
	stdout, stderr, code := runCLI(t, app, "prepare-exclusion", "--project", project)
	if code != cli.ExitOperational || !strings.Contains(stderr, "outside a Git worktree") || strings.Contains(stderr, "repair") || strings.Contains(stderr, "retry the command") || strings.Contains(stderr, "Report persistent") {
		t.Errorf("outside Git: exit %d, %q, %q", code, stdout, stderr)
	}
	gitFixtureCommand(t, project, "init", "-q")
	stdout, stderr, code = runCLI(t, app, "prepare-exclusion", "--project", project)
	if code != cli.ExitSuccess || !strings.Contains(stdout, "no interrupted update") || stderr != "" {
		t.Errorf("clean checkout: exit %d, %q, %q", code, stdout, stderr)
	}
}

func TestRecoveryWithoutGitTemplates(t *testing.T) {
	project := t.TempDir()
	gitFixtureCommand(t, project, "init", "-q", "--template=")
	app := NewApplication(nil)
	stdout, stderr, code := runCLI(t, app, "prepare-exclusion", "--project", project)
	if code != cli.ExitSuccess || !strings.Contains(stdout, "no interrupted update") || stderr != "" {
		t.Errorf("prepare without Git templates: exit %d, %q, %q", code, stdout, stderr)
	}
	stdout, stderr, code = runCLI(t, app, "reconcile-exclusion", "sha256:"+strings.Repeat("0", 64), "--project", project)
	if code != cli.ExitSuccess || !strings.Contains(stdout, "no pending recovery record") || stderr != "" {
		t.Errorf("reconcile without Git templates: exit %d, %q, %q", code, stdout, stderr)
	}
	_, metadataStderr, metadataCode := runCLI(t, app, "prepare-exclusion", "--project", filepath.Join(project, ".git"))
	if metadataCode != cli.ExitOperational || !strings.Contains(metadataStderr, "outside a Git worktree") {
		t.Errorf("inside Git metadata: exit %d, %q", metadataCode, metadataStderr)
	}
	if _, err := os.Lstat(filepath.Join(project, ".git", "info")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty recovery created Git metadata: %v", err)
	}
}

func TestPrepareExclusionClearanceAndLocalGrant(t *testing.T) {
	const child = "ACR_TEST_PREPARE_GRANT_OWNER"
	const journalID = "prepare-grant-fixture"
	const stateFile = exclusionFixtureState
	exerciseExclusionInterruption(t, child, journalID)
	repo, source, worktrees := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("ACR_STATE_HOME", t.TempDir())
	git := func(project string, args ...string) string {
		t.Helper()
		return gitFixtureCommand(t, project, append([]string{"-c", "user.name=Example", "-c", "user.email=example@example.org"}, args...)...)
	}
	git(repo, "init", "-q")
	git(repo, "commit", "--allow-empty", "-qm", "Seed")
	owner, moved := filepath.Join(worktrees, "owner"), filepath.Join(worktrees, "moved")
	git(repo, "worktree", "add", "-q", "--detach", owner)
	writeFixture(t, filepath.Join(source, "agent-plugin.yaml"), []byte("schemaVersion: 1\nname: owner/plugin\nversion: 1.0.0\nsource:\n  repository: https://github.com/owner/plugin\nartifacts:\n  rules:\n    - id: guidance\n      path: guidance.md\n      activation:\n        mode: always\n"), 0o644)
	writeFixture(t, filepath.Join(source, "guidance.md"), []byte("Example rule\n"), 0o644)
	installer := dependency.NewService(dependency.NewResolver(nil))
	if _, err := installer.InstallLocal(t.Context(), owner, source, false); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, filepath.Join(owner, stateFile), []byte("before\n"), 0o644)
	git(owner, "add", "-f", "agents.yaml", ".agents/registry.lock", stateFile)
	git(owner, "commit", "-qm", "Record owner inputs")
	interruptExclusion(t, child, owner)
	read := func(filename string) string {
		t.Helper()
		data, err := os.ReadFile(filename)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	app := NewApplication(nil)
	const clearance = "git worktree remove"
	refuse := func(project, diagnostic string) {
		t.Helper()
		for _, jsonOutput := range []bool{false, true} {
			args := []string{"prepare-exclusion", "--project", project}
			if jsonOutput {
				args = append(args, "--json")
			}
			stdout, stderr, code := runCLI(t, app, args...)
			if code == cli.ExitSuccess || stdout != "" || !strings.Contains(stderr, diagnostic) || strings.Contains(stderr, clearance) {
				t.Fatalf("expected refusal without clearance (JSON %t), got exit %d, stdout %q, stderr %q", jsonOutput, code, stdout, stderr)
			}
			if jsonOutput {
				var envelope struct {
					OK     *bool           `json:"ok"`
					Result json.RawMessage `json:"result"`
				}
				if err := json.Unmarshal([]byte(stderr), &envelope); err != nil || envelope.OK == nil || *envelope.OK || len(envelope.Result) != 0 {
					t.Fatalf("expected only a JSON error, got %q: %v", stderr, err)
				}
			}
		}
	}
	fence := filepath.Join(repo, ".git/info/acr-exclusion-journal")
	original := read(fence)
	const txRoot = ".agents/.acr-transactions"
	manifest := read(filepath.Join(owner, txRoot, journalID, "manifest.json"))
	git(repo, "worktree", "move", owner, moved)
	refuse(moved, cli.CodeLocalSourceUnauthorized)
	if read(filepath.Join(moved, stateFile)) != "after\n" || read(fence) != original ||
		read(filepath.Join(moved, txRoot, journalID, "manifest.json")) != manifest {
		t.Fatal("refusal changed the moved owner's live state, journal or fence")
	}

	git(repo, "worktree", "move", moved, owner)
	prepare := func() {
		t.Helper()
		stdout, stderr, code := runCLI(t, app, "prepare-exclusion", "--project", owner, "--json")
		if code != cli.ExitSuccess || stderr != "" || !strings.Contains(stdout, clearance) {
			t.Fatalf("missing removal clearance: exit %d, stdout %q, stderr %q", code, stdout, stderr)
		}
	}
	prepare()
	proof := read(fence)
	if os.Geteuid() != 0 {
		cleanup := filepath.Join(owner, txRoot, ".staging-complete-"+journalID)
		blocked := filepath.Join(cleanup, "blocked")
		writeFixture(t, filepath.Join(blocked, "keep"), []byte("incomplete cleanup\n"), 0o600)
		if err := os.Chmod(blocked, 0o500); err != nil {
			t.Fatal(err)
		}
		func() {
			defer func() {
				if err := os.Chmod(blocked, 0o700); err != nil {
					t.Error(err)
				}
			}()
			refuse(owner, cleanup)
		}()
		prepare()
	}
	if read(fence) != proof || read(filepath.Join(owner, stateFile)) != "before\n" {
		t.Fatal("cleanup retry changed the proof or restored state")
	}
	if err := os.Rename(filepath.Join(owner, txRoot, ".lock"), filepath.Join(t.TempDir(), "saved-lock")); err != nil {
		t.Fatalf("back up the retained idle lock before worktree removal: %v", err)
	}
	git(repo, "worktree", "remove", owner)
}

func TestRealizeRefusesSiblingAfterGitWorktreeMove(t *testing.T) {
	const child = "ACR_TEST_MOVED_EXCLUSION_OWNER"
	const journalID = "moved-owner-fixture"
	exerciseExclusionInterruption(t, child, journalID)
	repo := t.TempDir()
	// Recovery advice names the directory Git reports, with symlinks resolved.
	worktrees, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gitFixtureCommand(t, repo, "init", "-q")
	gitFixtureCommand(t, repo, "-c", "user.name=Example", "-c", "user.email=example@example.org",
		"-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Seed")
	owner, moved := filepath.Join(worktrees, "original-owner"), filepath.Join(worktrees, "moved-owner")
	sibling := filepath.Join(worktrees, "sibling")
	_, packageRoot, state, value := realizationFixture(t)
	state.Project.Agents = []string{"codex"}
	for _, path := range []string{owner, sibling} {
		gitFixtureCommand(t, repo, "worktree", "add", "-q", "--detach", path)
		if err := dependency.WriteState(path, state); err != nil {
			t.Fatal(err)
		}
	}
	writeFixture(t, filepath.Join(owner, exclusionFixtureState), []byte("before\n"), 0o644)
	interruptExclusion(t, child, owner)
	app := &Application{service: NewService(fixtureLoader{root: packageRoot, manifest: value})}
	fence := filepath.Join(repo, ".git", "info", "acr-exclusion-journal")
	readFence := func() string {
		t.Helper()
		data, err := os.ReadFile(fence)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	fenceBefore := readFence()
	ownerBefore := snapshotClaudeUpgrade(t, owner)
	siblingBefore := snapshotClaudeUpgrade(t, sibling)
	refuseSibling := func(verifiedOwner string) {
		t.Helper()
		for _, format := range []string{"text", "json"} {
			message := operationalFailure(t, app, "realize", sibling, format, cli.CodeTransactionBusy)
			for _, want := range []string{"transaction_busy", "pending journal", "git worktree list", "only in the verified owning project"} {
				if !strings.Contains(message, want) {
					t.Errorf("%s: diagnostic %q lacks %q", format, message, want)
				}
			}
			if verifiedOwner != "" {
				retry := cli.ProjectCommand(verifiedOwner, "acr", "realize")
				if !strings.Contains(message, retry) {
					t.Errorf("%s: missing verified retry %q in %q", format, retry, message)
				}
				message = strings.Replace(message, retry, "", 1)
			}
			for _, hidden := range []string{filepath.Base(owner), filepath.Base(moved), worktrees, repo, "lstat", "openat"} {
				if strings.Contains(message, hidden) {
					t.Errorf("%s: diagnostic exposed a path or native cause: %q", format, message)
				}
			}
		}
		if readFence() != fenceBefore {
			t.Fatal("sibling refusal changed the shared fence")
		}
		if !reflect.DeepEqual(siblingBefore, snapshotClaudeUpgrade(t, sibling)) {
			t.Fatal("sibling refusal changed the sibling checkout")
		}
	}
	refuseSibling(owner)
	if !reflect.DeepEqual(ownerBefore, snapshotClaudeUpgrade(t, owner)) {
		t.Fatal("sibling refusal changed the original checkout and journal")
	}
	gitFixtureCommand(t, repo, "worktree", "move", owner, moved)
	// Git can select the same common directory explicitly after a move.
	t.Setenv("GIT_COMMON_DIR", filepath.Join(repo, ".git"))
	ownerBefore = snapshotClaudeUpgrade(t, moved)
	refuseSibling("")
	if !reflect.DeepEqual(ownerBefore, snapshotClaudeUpgrade(t, moved)) {
		t.Fatal("sibling refusal changed the moved checkout and journal")
	}
	if _, stderr, exit := runCLI(t, app, "realize", "--project", moved); exit != cli.ExitSuccess || stderr != "" {
		t.Fatalf("verified owner retry: exit = %d, stderr = %q", exit, stderr)
	}
	if data, err := os.ReadFile(filepath.Join(moved, exclusionFixtureState)); err != nil || string(data) != "before\n" {
		t.Fatalf("verified owner did not recover the journal before-image: %q, %v", data, err)
	}
	for _, path := range []string{fence, filepath.Join(moved, ".agents", ".acr-transactions", journalID)} {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("verified owner did not retire %s: %v", path, err)
		}
	}
	if _, stderr, exit := runCLI(t, app, "realize", "--project", sibling); exit != cli.ExitSuccess || stderr != "" {
		t.Fatalf("sibling retry after owner recovery: exit = %d, stderr = %q", exit, stderr)
	}
}

func TestRealizeWithExplicitCommonGitDirectory(t *testing.T) {
	for _, mode := range []string{"ordinary", "tracked"} {
		t.Run(mode, func(t *testing.T) {
			project, _, app := twoAgentProject(t)
			shared := t.TempDir()
			initRepository(t, project)
			initRepository(t, shared)
			common := filepath.Join(shared, ".git")
			t.Setenv("GIT_COMMON_DIR", common)
			gitFixtureCommand(t, project, "add", "agents.yaml")
			privateExclude := filepath.Join(project, ".git", "info", "exclude")
			sharedExclude := filepath.Join(common, "info", "exclude")
			privateBefore, sharedBefore := string(readFile(t, privateExclude)), string(readFile(t, sharedExclude))
			index := filepath.Join(project, ".git", "index")
			indexBefore := string(readFile(t, index))

			args := []string{"realize", "--project", project}
			if mode == "tracked" {
				args = append(args, "--track")
			}
			for _, command := range [][]string{args, {"realize", "--project", project}, {"check", "--project", project}} {
				if _, stderr, code := runCLI(t, app, command...); code != cli.ExitSuccess {
					t.Fatalf("%v: exit %d, %s", command, code, stderr)
				}
			}
			if string(readFile(t, index)) != indexBefore || string(readFile(t, privateExclude)) != privateBefore {
				t.Fatal("realizing changed the private Git index or exclude file")
			}
			got := string(readFile(t, sharedExclude))
			if mode == "tracked" && got != sharedBefore || mode == "ordinary" && !strings.Contains(got, "# BEGIN ACR WORKTREE OUTPUTS") {
				t.Fatalf("shared exclude after %s realization = %q", mode, got)
			}
		})
	}
}
