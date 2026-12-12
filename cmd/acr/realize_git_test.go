package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const exclusionJourneyBefore = "keep-*.local\n"
const exclusionJourneyFence = ".git/info/acr-exclusion-journal"

func journeyCrashedExclusion(t *testing.T) (*journeyProject, string) {
	t.Helper()
	binary := journeyBuiltBinary(t)
	project := newGitJourneyProject(t)
	writeProjectText(t, project.root, gitExcludePath, exclusionJourneyBefore)
	runDocsGit(t, project.root, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "--allow-empty", "-qm", "Seed")
	project.runBinary(binary, 0, "init", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	owner := filepath.Join(t.TempDir(), "owner")
	runDocsGit(t, project.root, "worktree", "add", "--quiet", "--detach", owner)
	crash := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReconcileExclusionJourneyCrash$")
	crash.Env = append(crash.Environ(), "ACR_TEST_RECONCILE_OWNER="+owner)
	var exited *exec.ExitError
	if out, err := crash.CombinedOutput(); !errors.As(err, &exited) || exited.ExitCode() != 85 {
		t.Fatalf("exclusion writer did not crash with a durable fence: %v\n%s", err, out)
	}
	return project, owner
}

func journeyReconcileExclusionSuccess(t *testing.T) int {
	project, owner := journeyCrashedExclusion(t)
	binary := journeyBuiltBinary(t)
	owningProject := *project
	owningProject.root = owner
	text := owningProject.runBinary(binary, 0, "prepare-exclusion")
	if !strings.Contains(text.stdout, "You can now remove it with Git") {
		t.Fatalf("preparation did not report the next step: %s", text.stdout)
	}
	prepared := owningProject.runBinary(binary, 0, "prepare-exclusion", "--json")
	if envelope := journeyEnvelope(t, prepared.stdout); envelope["ok"] != true || envelope["command"] != "prepare-exclusion" ||
		!strings.Contains(prepared.stdout, "You can now remove it with Git") {
		t.Fatalf("JSON preparation did not report the next step: %s", prepared.stdout)
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(readProjectText(t, project.root, exclusionJourneyFence))))
	runDocsGit(t, project.root, "worktree", "remove", "--force", owner)
	result := project.runBinary(binary, 0, "reconcile-exclusion", digest, "--json")
	if envelope := journeyEnvelope(t, result.stdout); envelope["ok"] != true || envelope["command"] != "reconcile-exclusion" {
		t.Fatalf("reconciliation reported the wrong result: %s", result.stdout)
	}
	if _, err := os.Lstat(project.path(exclusionJourneyFence)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reconciliation did not retire the fence: %v", err)
	}
	if got := readProjectText(t, project.root, gitExcludePath); got != exclusionJourneyBefore {
		t.Fatalf("reconciliation changed the exclusion file: %q", got)
	}
	return 1
}

func journeyPrepareExclusionRefusal(t *testing.T) int {
	project, _ := journeyCrashedExclusion(t)
	before := project.snapshot()
	result := project.runBinary(journeyBuiltBinary(t), 1, "prepare-exclusion", "--json")
	if failure := journeyError(t, result.stderr); failure["code"] != "transaction_busy" || !strings.Contains(result.stderr, "requires the matching owner") {
		t.Fatalf("preparation did not refuse the non-owner: %s", result.stderr)
	}
	project.assertUnchanged(before, "prepare-exclusion from a surviving worktree")
	return 1
}

func TestBuiltExclusionUnpreparedRemovalGuidance(t *testing.T) {
	project, owner := journeyCrashedExclusion(t)
	binary := journeyBuiltBinary(t)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(readProjectText(t, project.root, exclusionJourneyFence))))
	runDocsGit(t, project.root, "worktree", "remove", "--force", owner)
	writeProjectText(t, filepath.Dir(owner), filepath.Base(owner), "unrelated leaf\n")
	before := project.snapshot()
	for _, args := range [][]string{{"realize"}, {"reconcile-exclusion", digest}} {
		for _, format := range [][]string{nil, {"--json"}} {
			result := project.runBinary(binary, 1, append(append([]string{}, args...), format...)...)
			message := strings.TrimPrefix(result.stderr, "acr "+args[0]+": ")
			remedy := ""
			if len(format) != 0 {
				failure := journeyError(t, result.stderr)
				if failure["code"] != "transaction_busy" {
					t.Fatalf("JSON lost the busy code: %s", result.stderr)
				}
				var ok bool
				if message, ok = failure["message"].(string); !ok {
					t.Fatalf("JSON lost the error message: %s", result.stderr)
				}
				remedy, _ = failure["remedy"].(string)
			} else if !strings.Contains(message, "transaction_busy") {
				t.Fatalf("text lost the busy reason: %s", result.stderr)
			}
			for _, fragment := range []string{
				"Git exclusion fence " + digest + ":",
				"the recorded Git registration is absent and ACR has no terminal retirement proof",
				"preserve the journal and fence",
				"Locate the matching checkout or, if possible, restore it and its Git metadata from a trustworthy backup",
				"Retry the interrupted mutating command only in the verified owning project",
			} {
				if !strings.Contains(message, fragment) {
					t.Fatalf("diagnostic omitted %q: %s", fragment, result.stderr)
				}
			}
			for _, hidden := range []string{project.root, owner, os.TempDir(), "git worktree list"} {
				if strings.Contains(result.output(), hidden) {
					t.Fatalf("diagnostic exposed %q: %s", hidden, result.output())
				}
			}
			if strings.Contains(message, "reconcile-exclusion") || strings.Contains(remedy, "reconcile-exclusion") {
				t.Fatalf("diagnostic advertised impossible reconciliation: %s", result.stderr)
			}
		}
	}
	project.assertUnchanged(before, "reconcile-exclusion after unwitnessed removal")
	if got := readProjectText(t, filepath.Dir(owner), filepath.Base(owner)); got != "unrelated leaf\n" {
		t.Fatalf("regular replacement was changed: %q", got)
	}
}

func journeyReconcileExclusionRefusal(t *testing.T) int {
	project := newGitJourneyProject(t)
	before := project.snapshot()
	result := project.runBinary(journeyBuiltBinary(t), 1, "reconcile-exclusion", "sha256:"+strings.Repeat("0", 64), "--json")
	failure := journeyError(t, result.stderr)
	if failure["code"] != "realization_failed" || !strings.Contains(result.stderr, "no Git exclusion fence matches the supplied digest") {
		t.Fatalf("reconciliation did not refuse the unmatched digest: %s", result.stderr)
	}
	project.assertUnchanged(before, "reconcile-exclusion with no matching fence")
	return 1
}

func TestReconcileExclusionJourneyCrash(t *testing.T) {
	owner := os.Getenv("ACR_TEST_RECONCILE_OWNER")
	if owner == "" {
		return
	}
	ledger := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{
		{Path: ".cursor/rules/journey.mdc", Ownership: realize.OwnershipGenerated},
	}}
	err := realize.ApplyFileTransactionWithGitExclusion(t.Context(), owner, ledger, func(realize.Ledger) ([]realize.FileTransactionEdit, error) {
		return nil, nil
	}, nil, realize.FileTransactionHooks{BeforeEdit: func(_ int, edit realize.FileTransactionEdit) error {
		if edit.Path != gitExcludePath {
			return fmt.Errorf("first edit is %q, want %q", edit.Path, gitExcludePath)
		}
		os.Exit(85)
		return nil
	}})
	t.Fatalf("exclusion writer returned instead of crashing: %v", err)
}

func TestBuiltPrepareExclusionRejectsMovedLocalOwner(t *testing.T) {
	const child = "ACR_TEST_PREPARE_MOVED_LOCAL"
	if owner := os.Getenv(child); owner != "" {
		ledger := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion, Targets: []realize.Target{
			{Path: ".cursor/rules/interrupted.mdc", Ownership: realize.OwnershipGenerated},
		}}
		err := realize.ApplyFileTransactionWithGitExclusion(t.Context(), owner, ledger, func(realize.Ledger) ([]realize.FileTransactionEdit, error) {
			var edits []realize.FileTransactionEdit
			for _, name := range []string{dependency.ProjectFilename, dependency.LockFilename} {
				state, present, err := realize.ReadStateFile(owner, name)
				if err != nil || !present {
					t.Fatalf("read authorized fixture state %s: %v", name, err)
				}
				edits = append(edits, realize.FileTransactionEdit{Path: name, Operation: "splice",
					Before: state.Content, BeforeMode: state.BeforeMode,
					After: []byte("schemaVersion: 2\ndependencies: []\n"), AfterMode: state.BeforeMode})
			}
			return edits, nil
		}, nil, realize.FileTransactionHooks{AfterEdit: func(_ int, edit realize.FileTransactionEdit) error {
			if edit.Path == dependency.LockFilename {
				os.Exit(85)
			}
			return nil
		}})
		t.Fatalf("file transaction returned instead of interrupting: %v", err)
	}

	binary := journeyBuiltBinary(t)
	project := newGitJourneyProject(t)
	runDocsGit(t, project.root, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "--allow-empty", "-qm", "Seed")
	worktrees := t.TempDir()
	owner := *project
	owner.root = filepath.Join(worktrees, "owner")
	runDocsGit(t, project.root, "worktree", "add", "--quiet", "--detach", owner.root)
	source := t.TempDir()
	pkg := newJourneyPackage(t, "local/retired-owner", "1.0.0")
	if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
		t.Fatal(err)
	}
	owner.runBinary(binary, 0, "install", "file:"+source, "--agent", "cursor", "--freshness", "none", "--non-interactive")
	owner.runBinary(binary, 0, "realize")
	owner.runBinary(binary, 0, "check")
	crash := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestBuiltPrepareExclusionRejectsMovedLocalOwner$")
	crash.Env = append(crash.Environ(), child+"="+owner.root)
	var exited *exec.ExitError
	if out, err := crash.CombinedOutput(); !errors.As(err, &exited) || exited.ExitCode() != 85 {
		t.Fatalf("failed to interrupt the authorized owner after state replacement: %v\n%s", err, out)
	}
	moved := filepath.Join(worktrees, "moved")
	runDocsGit(t, project.root, "worktree", "move", owner.root, moved)
	owner.root = moved
	for _, name := range []string{dependency.ProjectFilename, dependency.LockFilename} {
		if got := readProjectText(t, moved, name); !strings.Contains(got, "dependencies: []") {
			t.Fatalf("live %s still names a local dependency: %q", name, got)
		}
	}
	// Refused preparation preserves the interrupted owner's borrowed claim too.
	beforeOwner := owner.snapshot()
	beforeRepo := project.snapshot()
	gitInfo := project.path(".git/info")
	beforeShared := snapshotProjectTree(t, gitInfo)
	for _, format := range [][]string{nil, {"--json"}} {
		refusal := owner.runBinary(binary, cli.ExitOperational, append([]string{"prepare-exclusion"}, format...)...)
		if len(format) != 0 && (journeyError(t, refusal.stderr)["code"] != cli.CodeLocalSourceUnauthorized || journeyEnvelope(t, refusal.stderr)["result"] != nil) {
			t.Fatalf("wrong JSON refusal: %s", refusal.stderr)
		}
		if refusal.stdout != "" || !strings.Contains(refusal.stderr, cli.CodeLocalSourceUnauthorized) ||
			!strings.Contains(refusal.stderr, "preserve the owning worktree, journal and fence") ||
			!strings.Contains(refusal.stderr, "original Git registration and matching authorization") ||
			!strings.Contains(refusal.stderr, "leave the records intact and escalate") ||
			strings.Count(refusal.stderr, "retry 'acr prepare-exclusion'") != 1 ||
			strings.Contains(refusal.stderr, "acr install") || strings.Contains(refusal.stderr, "acr uninstall") ||
			strings.Contains(refusal.stderr, "retry the command") ||
			strings.Contains(refusal.stderr, "You can now remove it with Git") {
			t.Fatalf("preparation gave the wrong refusal or removal guidance: %s", refusal.output())
		}
		owner.assertUnchanged(beforeOwner, "moved owner refused before rollback")
		project.assertUnchanged(beforeRepo, "shared files and index after moved owner refusal")
		assertTreeUnchanged(t, beforeShared, gitInfo, "fence and shared images after moved owner refusal")
	}
}

func TestBuiltRealizeUsesEnclosingGitWorktree(t *testing.T) {
	binary := journeyBuiltBinary(t)
	project := newJourneyProject(t, nil)
	worktree := project.root
	git := func(args ...string) {
		t.Helper()
		if output, err := exec.Command("git", append([]string{"-C", worktree}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	git("init", "-q")
	writeProjectText(t, worktree, gitExcludePath, "*.local\n")
	const nested = "consumer [dev]"
	const child = nested + "/child"
	const generated = ".cursor/rules/acr__local__example__boundaries.mdc"
	const tracked = nested + "/" + generated
	const ignored = child + "/" + generated
	pkg := newJourneyPackage(t, "local/example", "1.0.0")
	source := t.TempDir()
	if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{nested, child} {
		project.root = filepath.Join(worktree, directory)
		if err := os.MkdirAll(project.root, 0o755); err != nil {
			t.Fatal(err)
		}
		project.runBinary(binary, 0, "install", "file:"+source, "--agent", "cursor", "--freshness", "none", "--non-interactive")
		project.runBinary(binary, 0, "realize")
	}
	git("check-ignore", "-q", "--", tracked)
	git("check-ignore", "-q", "--", ignored)
	git("add", "-f", "--", tracked)
	before := readProjectText(t, worktree, ".git/index")
	trackedContent := readProjectText(t, worktree, tracked)

	project.root = filepath.Join(worktree, nested)
	project.runBinary(binary, 0, "realize")
	project.runBinary(binary, 0, "check")
	git("check-ignore", "-q", "--", ignored)
	git("ls-files", "--error-unmatch", "--", tracked)
	gitCheck := exec.Command("git", "-C", worktree, "check-ignore", "-q", "--no-index", "--", tracked)
	if output, err := gitCheck.CombinedOutput(); err == nil || gitCheck.ProcessState.ExitCode() != 1 {
		t.Fatalf("force-added file should have no exclusion: %v: %s", err, output)
	}
	if got := readProjectText(t, worktree, ".git/index"); got != before {
		t.Fatal("realize changed the enclosing index")
	}
	if got := readProjectText(t, worktree, tracked); got != trackedContent {
		t.Fatal("realize changed the tracked file")
	}
	if !strings.HasPrefix(readProjectText(t, worktree, gitExcludePath), "*.local\n") {
		t.Fatal("realize changed the existing user pattern")
	}
	const legacy = "# BEGIN ACR PROJECT OUTPUTS [consumer%20%5Bdev%5D%2F]\n/legacy.md\n# END ACR PROJECT OUTPUTS [consumer%20%5Bdev%5D%2F]\n"
	exclude := readProjectText(t, worktree, gitExcludePath) + legacy
	writeProjectText(t, worktree, gitExcludePath, exclude)
	for _, flags := range [][]string{{"--dry-run"}, nil} {
		run := project.runBinary(binary, 0, append([]string{"realize"}, flags...)...)
		if !strings.Contains(run.output(), "ambiguous_legacy_git_exclusion") {
			t.Fatal("realize did not diagnose the ownerless legacy block")
		}
		if got := readProjectText(t, worktree, gitExcludePath); got != exclude {
			t.Fatal("realize changed the ownerless legacy block")
		}
	}
}

func TestBuiltRealizeRetiresCoveredLegacyGitExclusions(t *testing.T) {
	binary := journeyBuiltBinary(t)
	main := newGitJourneyProject(t)
	runDocsGit(t, main.root, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "--allow-empty", "-qm", "Seed")
	peers := t.TempDir()
	first, second := *main, *main
	first.root, second.root = filepath.Join(peers, "first worktree"), filepath.Join(peers, "second worktree")
	for _, checkout := range []*journeyProject{&first, &second} {
		runDocsGit(t, main.root, "worktree", "add", "--quiet", "--detach", checkout.root)
	}
	source := t.TempDir()
	pkg := newJourneyPackage(t, "local/example", "1.0.0")
	if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
		t.Fatal(err)
	}
	const generated = ".cursor/rules/acr__local__example__boundaries.mdc"
	const prefix = "# user comment\r\n*.local\n"
	const suffix = "# keep this unterminated comment"
	legacy := "# BEGIN ACR GENERATED OUTPUTS\r\n/" + generated + "\r\n# END ACR GENERATED OUTPUTS\r\n"
	writeExclude := func(content string) { writeProjectText(t, main.root, gitExcludePath, content) }
	readExclude := func() string { return readProjectText(t, main.root, gitExcludePath) }
	assertRetained := func() {
		t.Helper()
		before := readExclude()
		run := main.runBinary(binary, 0, "realize")
		if !strings.Contains(run.output(), "ambiguous_legacy_git_exclusion") || readExclude() != before {
			t.Fatalf("realize should retain the legacy block and report why: %s", run.output())
		}
	}

	writeExclude(prefix + legacy)
	for _, checkout := range []*journeyProject{main, &first, &second} {
		checkout.runBinary(binary, 0, "install", "file:"+source, "--agent", "cursor", "--freshness", "none", "--non-interactive")
		if checkout != &second {
			checkout.runBinary(binary, 0, "realize")
		}
	}
	assertRetained() // Git already ignores the pattern via two owned blocks, but the third is missing.

	// Add a second legacy pattern that none of the three owned blocks covers.
	partial := strings.Replace(legacy, "# END", "/uncovered.md\r\n# END", 1)
	writeExclude(strings.Replace(readExclude(), legacy, partial, 1))
	second.runBinary(binary, 0, "realize")
	assertRetained()
	owned := strings.TrimPrefix(readExclude(), prefix+partial)
	writeExclude(prefix + owned + "!/" + generated + "\n" + legacy + suffix)
	assertRetained() // Removing a later positive pattern would expose the negation.
	runDocsGit(t, main.root, "check-ignore", "-q", "--", generated)
	writeExclude(legacy + "\ufeff/notes.txt\n" + owned + suffix)
	assertRetained() // Moving the BOM to byte zero would turn it into a matching rule.
	var exited *exec.ExitError
	check := exec.CommandContext(t.Context(), "git", "-C", main.root, "check-ignore", "-q", "--", "notes.txt")
	if out, err := check.CombinedOutput(); !errors.As(err, &exited) || exited.ExitCode() != 1 {
		t.Fatalf("Git should treat the embedded BOM as part of the pattern: %v\n%s", err, out)
	}

	const journalChild = "ACR_TEST_LEGACY_EXCLUSION_JOURNAL"
	nested := filepath.Join(second.root, "nested")
	writeProjectText(t, second.root, "nested/state.txt", "before\n")
	writeExclude(prefix + legacy + owned + suffix)
	ready, resume, finished := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		ctx := realize.WithoutGitExclusion(t.Context())
		finished <- realize.ApplyFileTransactionWithGitExclusion(ctx, nested, realize.Ledger{}, func(realize.Ledger) ([]realize.FileTransactionEdit, error) {
			return []realize.FileTransactionEdit{
				{Path: "tracked.txt", Operation: "splice", BeforeAbsent: true, After: []byte("created\n"), AfterMode: 0o644},
			}, nil
		}, nil, realize.FileTransactionHooks{TransactionID: func() (string, error) {
			close(ready)
			<-resume
			return "tracked-writer", nil
		}})
	}()
	select {
	case <-ready:
	case err := <-finished:
		t.Fatalf("tracked writer did not reach journal preparation: %v", err)
	}
	func() {
		defer func() {
			close(resume)
			if err := <-finished; err != nil {
				t.Errorf("tracked writer failed: %v", err)
			}
		}()
		assertRetained() // The tracked writer holds the guard before publishing its journal.
	}()

	crash := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestLegacyExclusionJournalCrash$")
	crash.Env = append(crash.Environ(), journalChild+"="+nested)
	if out, err := crash.CombinedOutput(); !errors.As(err, &exited) || exited.ExitCode() != 85 {
		t.Fatalf("writer did not leave a pending local journal: %v\n%s", err, out)
	}
	assertRetained()
	if recovered, err := realize.RecoverTransactionsWithStatus(t.Context(), nested); err != nil || !recovered {
		t.Fatalf("recover nested journal: %t, %v", recovered, err)
	}

	before := readExclude()
	main.runBinary(binary, 0, "realize", "--dry-run")
	if readExclude() != before {
		t.Fatal("dry run changed the shared exclusion file")
	}
	run := main.runBinary(binary, 0, "realize")
	if got := readExclude(); got != prefix+owned+suffix || strings.Contains(run.output(), "ambiguous_legacy_git_exclusion") {
		t.Fatalf("realize should retire only the legacy block: %q\n%s", got, run.output())
	}
	for _, checkout := range []*journeyProject{main, &first, &second} {
		runDocsGit(t, checkout.root, "check-ignore", "-q", "--", generated)
	}
	main.runBinary(binary, 0, "realize")
	if readExclude() != prefix+owned+suffix {
		t.Fatal("repeated realization changed the retired exclusion file")
	}
}

func TestLegacyExclusionJournalCrash(t *testing.T) {
	project := os.Getenv("ACR_TEST_LEGACY_EXCLUSION_JOURNAL")
	if project == "" {
		return
	}
	edit := realize.FileTransactionEdit{
		Path: "state.txt", Operation: "splice", Before: []byte("before\n"), After: []byte("after\n"),
		BeforeMode: 0o644, AfterMode: 0o644,
	}
	err := realize.ApplyFileTransactionWithHooks(project, []realize.FileTransactionEdit{edit}, nil, realize.FileTransactionHooks{
		AfterEdit: func(int, realize.FileTransactionEdit) error {
			os.Exit(85)
			return nil
		},
	})
	t.Fatalf("local writer returned instead of crashing: %v", err)
}

func TestBuiltRealizeAndUninstallPreserveGitExcludeUserBytes(t *testing.T) {
	binary := journeyBuiltBinary(t)
	pkg := newJourneyPackage(t, "local/example", "1.0.0")
	source := t.TempDir()
	if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
		t.Fatal(err)
	}
	const marker = "# ACR WORKTREE OUTPUTS v1 ADDED SEPARATOR"
	for _, test := range []struct {
		name, content, ignored, notIgnored string
	}{
		{"pattern suffix", "keep-*.local" + marker + "\n", "keep-a.local" + marker, "keep-a.local"},
		{"standalone comment", "keep-*.local\n" + marker + "\n", "keep-a.local", "drop-a.local"},
		{"unterminated pattern", "# existing comment\r\nkeep-*.local", "keep-a.local", "drop-a.local"},
		{"unterminated comment", "keep-*.local\r\n" + marker, "keep-a.local", "drop-a.local"},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := newJourneyProject(t, nil)
			git := func(want int, args ...string) {
				t.Helper()
				command := exec.Command("git", append([]string{"-C", project.root}, args...)...)
				output, err := command.CombinedOutput()
				if command.ProcessState == nil || command.ProcessState.ExitCode() != want {
					t.Fatalf("git %v: want exit %d, got %v: %s", args, want, err, output)
				}
			}
			git(0, "init", "-q")
			writeProjectText(t, project.root, gitExcludePath, test.content)
			project.runBinary(binary, 0, "install", "file:"+source, "--agent", "cursor", "--freshness", "none", "--non-interactive")
			project.runBinary(binary, 0, "realize")
			const generated = ".cursor/rules/acr__local__example__boundaries.mdc"
			if got := readProjectText(t, project.root, gitExcludePath); !strings.HasPrefix(got, test.content) {
				t.Fatalf("realize changed existing user bytes: %q", got)
			}
			git(0, "check-ignore", "-q", "--", generated)
			git(0, "check-ignore", "-q", "--", test.ignored)
			git(1, "check-ignore", "-q", "--", test.notIgnored)
			project.runBinary(binary, 0, "uninstall", "github:local/example")
			if got := readProjectText(t, project.root, gitExcludePath); got != test.content {
				t.Fatalf("uninstall exclusion = %q, want %q", got, test.content)
			}
			git(1, "check-ignore", "-q", "--", generated)
			git(0, "check-ignore", "-q", "--", test.ignored)
			git(1, "check-ignore", "-q", "--", test.notIgnored)
		})
	}
}

func TestBuiltLinkedUninstallPreservesInterBlockUserBytes(t *testing.T) {
	binary := journeyBuiltBinary(t)
	var sources [2]string
	for index, name := range []string{"local/alpha", "local/beta"} {
		sources[index] = t.TempDir()
		pkg := newJourneyPackage(t, name, "1.0.0")
		if err := dependency.ExtractPackageArchive(pkg.archive, sources[index]); err != nil {
			t.Fatal(err)
		}
	}
	const marker = "# ACR WORKTREE OUTPUTS v1 ADDED SEPARATOR\n"
	const laterEdit = "# added after the first uninstall\r\nlast-*.local"
	const original = "# original comment\r\nkeep-*.local"
	// Verbatim separator emitted by 78f64a0 for original.
	const genuine = "# ACR WORKTREE OUTPUTS v1 ADDED SEPARATOR sha256:3de0a1f5bd5a937d72f150ca932426c5baa7810b15aca0f7b8ee65539a336b44\n"
	for _, scope := range []string{"", "consumer"} {
		const generatedAlpha = ".cursor/rules/acr__local__alpha__boundaries.mdc"
		for _, test := range []struct {
			name, original, edit, old, later string
		}{
			{name: "literal", original: original, edit: marker, later: laterEdit},
			{name: "pattern-and-literal", original: original, edit: "inter-*.local\r\n" + marker},
			{name: "copied-old-format", original: original, old: genuine, edit: genuine},
			{name: "copied-into-receipted-file", original: original, edit: genuine},
			{name: "unchanged-LF", original: "# original comment\nkeep-*.local"},
			{name: "unchanged-CRLF", original: original},
			{name: "unchanged-terminated", original: original + "\r\n"},
			{name: "EOF-negation", original: "keep-*.local\n!/" + filepath.ToSlash(filepath.Join(scope, generatedAlpha))},
		} {
			for _, order := range [][2]int{{0, 1}, {1, 0}} {
				t.Run(fmt.Sprintf("scope=%q/%s/first=%d", scope, test.name, order[0]), func(t *testing.T) {
					repo, fixture := t.TempDir(), t.TempDir()
					runGit := func(root string, want int, args ...string) string {
						t.Helper()
						args = append([]string{"-C", root, "-c", "user.name=ACR Test", "-c", "user.email=acr@example.invalid", "-c", "commit.gpgsign=false"}, args...)
						command := exec.Command("git", args...)
						output, err := command.CombinedOutput()
						if command.ProcessState == nil || command.ProcessState.ExitCode() != want {
							t.Fatalf("git %v: want exit %d, got %v: %s", args, want, err, output)
						}
						return string(output)
					}
					runGit(repo, 0, "init", "-q")
					writeProjectText(t, repo, "tracked", "track this\n")
					runGit(repo, 0, "add", "--", "tracked")
					runGit(repo, 0, "commit", "-q", "-m", "seed")
					exclude := filepath.Join(repo, gitExcludePath)
					receipt := filepath.Join(filepath.Dir(exclude), "acr-exclusion-separator")
					if err := os.WriteFile(exclude, []byte(test.original), 0o640); err != nil {
						t.Fatal(err)
					}
					if err := os.Chmod(exclude, 0o640); err != nil {
						t.Fatal(err)
					}
					assertExclude := func(want string) {
						t.Helper()
						if got := readProjectText(t, repo, gitExcludePath); got != want {
							t.Fatalf("info/exclude = %q, want %q", got, want)
						}
						info, err := os.Stat(exclude)
						if err != nil {
							t.Fatal(err)
						}
						if info.Mode().Perm() != 0o640 {
							t.Fatalf("info/exclude mode = %o, want 0640", info.Mode().Perm())
						}
					}

					prefix := test.original
					if !strings.HasSuffix(prefix, "\n") {
						prefix += "\n"
					}
					var projects [2]*journeyProject
					var roots, indexPaths, indexes, generated, blocks [2]string
					var realized string
					checkIgnore := func(alive [2]int) {
						t.Helper()
						for i, root := range roots {
							if root == "" {
								continue
							}
							if got, err := os.ReadFile(indexPaths[i]); err != nil || string(got) != indexes[i] {
								t.Fatalf("worktree %d index changed: %v", i, err)
							}
							for j, target := range generated {
								if target != "" {
									runGit(root, alive[j], "check-ignore", "-q", "--", target)
								}
							}
							runGit(root, 0, "check-ignore", "-q", "--", "keep-example.local")
						}
					}
					for index, name := range []string{"alpha", "beta"} {
						linked := filepath.Join(fixture, name)
						runGit(repo, 0, "worktree", "add", "-q", "--detach", linked)
						roots[index] = linked
						indexPaths[index] = strings.TrimSpace(runGit(linked, 0, "rev-parse", "--path-format=absolute", "--git-path", "index"))
						indexBytes, err := os.ReadFile(indexPaths[index])
						if err != nil {
							t.Fatal(err)
						}
						indexes[index] = string(indexBytes)
						generated[index] = filepath.ToSlash(filepath.Join(scope, ".cursor/rules/acr__local__"+name+"__boundaries.mdc"))
						project := newJourneyProject(t, nil)
						projects[index] = project
						project.root = filepath.Join(linked, scope)
						if err := os.MkdirAll(project.root, 0o755); err != nil {
							t.Fatal(err)
						}
						project.runBinary(binary, 0, "install", "file:"+sources[index], "--agent", "cursor", "--freshness", "none", "--non-interactive")
						project.runBinary(binary, 0, "realize")
						before := prefix
						if index != 0 {
							before = realized
						}
						realized = readProjectText(t, repo, gitExcludePath)
						block, appended := strings.CutPrefix(realized, before)
						if !appended || !strings.HasPrefix(block, "# BEGIN ACR WORKTREE OUTPUTS v1 ") ||
							!strings.HasSuffix(block, "]\n") || !strings.Contains(block, "\n/"+generated[index]+"\n") {
							t.Fatalf("block not appended at EOF: %q", realized)
						}
						blocks[index] = block
						assertExclude(before + block)
						checkIgnore([2]int{0, 0})
					}
					if test.old != "" {
						if err := os.Remove(receipt); err != nil {
							t.Fatal(err)
						}
					}
					prefix += test.old
					withEdit := prefix + blocks[0] + test.edit + blocks[1]
					if test.edit != "" {
						writeProjectText(t, repo, gitExcludePath, withEdit)
					}
					for _, project := range projects {
						project.runBinary(binary, 0, "realize", "--dry-run")
						assertExclude(withEdit)
						project.runBinary(binary, 0, "realize")
						assertExclude(withEdit)
					}

					packages := [2]string{"github:local/alpha", "github:local/beta"}
					projects[order[0]].runBinary(binary, 0, "uninstall", packages[order[0]])
					want := prefix + test.edit + blocks[1]
					if order[0] == 1 {
						want = prefix + blocks[0] + test.edit
					}
					assertExclude(want)
					ignored := [2]int{0, 0}
					ignored[order[0]] = 1
					checkIgnore(ignored)
					if test.later != "" {
						writeProjectText(t, repo, gitExcludePath, want+test.later)
					}
					projects[order[1]].runBinary(binary, 0, "uninstall", packages[order[1]])
					if test.edit == "" {
						assertExclude(test.original)
					} else {
						assertExclude(prefix + test.edit + test.later)
					}
					checkIgnore([2]int{1, 1})
					if test.later != "" {
						runGit(repo, 0, "check-ignore", "-q", "--", "last-example.local")
					}
					if test.name == "pattern-and-literal" {
						runGit(repo, 0, "check-ignore", "-q", "--", "inter-example.local")
					}
				})
			}
		}
	}
}

func TestBuiltSiblingRealizationsShareGitExclusions(t *testing.T) {
	binary := journeyBuiltBinary(t)
	worktree := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if output, err := exec.Command("git", append([]string{"-C", worktree}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
	}
	git("init", "-q")
	const userPattern = "keep-*.local\n"
	writeProjectText(t, worktree, gitExcludePath, userPattern)

	source := t.TempDir()
	pkg := newJourneyPackage(t, "local/example", "1.0.0")
	if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
		t.Fatal(err)
	}
	type attempt struct {
		project *journeyProject
		before  map[string]string
		command *exec.Cmd
		output  *bytes.Buffer
	}
	var attempts []attempt
	for _, name := range []string{"alpha", "beta"} {
		project := newJourneyProject(t, nil)
		project.root = filepath.Join(worktree, name)
		if err := os.Mkdir(project.root, 0o755); err != nil {
			t.Fatal(err)
		}
		project.runBinary(binary, 0, "install", "file:"+source, "--agent", "cursor", "--freshness", "none", "--non-interactive")
		command := exec.CommandContext(t.Context(), binary, "realize", "--project", project.root)
		command.Env = environmentWith("ACR_STATE_HOME", project.stateHome)
		output := new(bytes.Buffer)
		command.Stdout, command.Stderr = output, output
		attempts = append(attempts, attempt{project, project.snapshot(), command, output})
	}
	for _, attempt := range attempts {
		if err := attempt.command.Start(); err != nil {
			t.Fatal(err)
		}
	}
	const generated = ".cursor/rules/acr__local__example__boundaries.mdc"
	var retry []*journeyProject
	for _, attempt := range attempts {
		err := attempt.command.Wait()
		if err != nil {
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 ||
				!strings.Contains(attempt.output.String(), "transaction_busy") {
				t.Errorf("concurrent realize in %s: %v: %s", attempt.project.root, err, attempt.output)
				continue
			}
			attempt.project.assertUnchanged(attempt.before, "refused sibling realization")
			retry = append(retry, attempt.project)
			continue
		}
		// Check reported successes before retry can accidentally repair a lost block.
		git("check-ignore", "-q", "--", filepath.Join(filepath.Base(attempt.project.root), generated))
	}
	if len(retry) == len(attempts) {
		t.Fatal("neither concurrent realization acquired the exclusion claim")
	}
	for _, project := range retry {
		project.runBinary(binary, 0, "realize")
	}
	for _, attempt := range attempts {
		git("check-ignore", "-q", "--", filepath.Join(filepath.Base(attempt.project.root), generated))
		attempt.project.runBinary(binary, 0, "check")
	}
	if got := readProjectText(t, worktree, gitExcludePath); !strings.HasPrefix(got, userPattern) {
		t.Fatalf("shared exclusion lost the user pattern: %q", got)
	}
}
