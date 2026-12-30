package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/versioncheck"
)

func journeyTrackedVerify(t *testing.T) int {
	binary := journeyBuiltBinary(t)
	project := newGitJourneyProject(t)
	github := newJourneyGitHub(t)
	project.github = github
	pkg := newJourneyPackage(t, "example/tracked", "1.0.0")
	github.SeedRelease(pkg.fullName, pkg.tag, pkg.commit, pkg.archive)
	writeProjectText(t, project.root, ".gitignore", "/.cursor/\n")
	writeProjectText(t, project.root, "AGENTS.md", "# Maintainer notes\n")
	writeProjectText(t, project.root, gitExcludePath, "keep-*.local\n")
	runDocsGit(t, project.root, "add", "--", ".gitignore", "AGENTS.md")
	runDocsGit(t, project.root, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "-qm", "Baseline")
	// First-install setup keeps the shared host for the tracked adoption below.
	project.run(0, "install", pkg.source, "--agent", "codex", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	assertProjectAbsent(t, project, realize.ProjectInstructionsPath)
	project.run(0, "realize")
	if lock := readProjectText(t, project.root, dependency.LockFilename); !strings.HasPrefix(lock, "schemaVersion: 2\n") || strings.Contains(lock, "realizationHash:") {
		t.Fatal("default realization did not keep a version 2 lock without a digest")
	}
	before := project.snapshot()
	exclusions := readProjectText(t, project.root, gitExcludePath)
	// Cursor loads the AGENTS.md rules and Codex skills; its hooks stay its own.
	if !strings.Contains(exclusions, ".cursor/hooks/") {
		t.Fatalf("default realization wrote no ordinary exclusion: %s", exclusions)
	}
	index := readProjectText(t, project.root, ".git/index")
	project.run(0, "realize", "--track", "--dry-run")
	project.run(cli.ExitUsage, "realize", "--track", "--agent", "codex")
	project.assertUnchanged(before, "dry-run and rejected subset opt-in")
	adopt := project.run(0, "realize", "--track")
	if !strings.Contains(adopt.stderr, cli.GitCommand(project.root, "--literal-pathspecs", "add", "-f", "--", "PATH")) {
		t.Fatalf("missing explicit staging guidance: %s", adopt.stderr)
	}
	if readProjectText(t, project.root, gitExcludePath) != exclusions || readProjectText(t, project.root, ".git/index") != index {
		t.Fatal("tracked adoption changed the existing exclusion file or index")
	}
	state := loadJourneyState(t, project)
	if !state.Project.TrackRealized || state.Project.SchemaVersion != 8 || state.Lock.RealizationHash == "" {
		t.Fatalf("tracked state not recorded: project=%+v hash=%q", state.Project, state.Lock.RealizationHash)
	}
	if lock := readProjectText(t, project.root, dependency.LockFilename); !strings.HasPrefix(lock, "schemaVersion: 6\n") {
		t.Fatal("tracked realization did not write a version 6 lock")
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{dependency.ProjectFilename, dependency.LockFilename}
	var shared, executable bool
	for _, target := range ledger.Targets {
		if target.Excluded {
			t.Fatalf("tracked target still claims an exclusion: %s", target.Path)
		}
		shared = shared || target.Path == "AGENTS.md" && target.Ownership == realize.OwnershipShared
		executable = executable || target.Mode&0o100 != 0 && target.Ownership == realize.OwnershipGenerated
		paths = append(paths, target.Path)
	}
	if !shared || !executable {
		t.Fatal("fixture did not realize a shared host and a generated executable")
	}
	ignore := nativeHookExecutable(".cursor", pkg.fullName, "session-start", "session-start.sh")
	if got := runDocsGit(t, project.root, "check-ignore", "--no-index", "--", ignore); strings.TrimSpace(got) != ignore {
		t.Fatalf("fixture's pre-existing ignore did not match %s: %q", ignore, got)
	}
	// Only the fixture operator stages the reviewed inventory.
	runDocsGit(t, project.root, append([]string{"--literal-pathspecs", "add", "-f", "--"}, paths...)...)
	runDocsGit(t, project.root, "-c", "user.name=Example", "-c", "user.email=example@example.org", "commit", "-qm", "Track realization")
	clone := filepath.Join(t.TempDir(), "clone")
	runDocsGit(t, project.root, "clone", "--quiet", "--no-local", project.root, clone)
	linked := filepath.Join(t.TempDir(), "linked")
	runDocsGit(t, project.root, "worktree", "add", "--quiet", "--detach", linked)
	t.Cleanup(func() { runDocsGit(t, project.root, "worktree", "remove", linked) })
	var requests atomic.Int32
	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		http.Error(w, "offline fixture", http.StatusForbidden)
	}))
	defer deny.Close()
	t.Setenv("HTTPS_PROXY", deny.URL)
	t.Setenv("HTTP_PROXY", deny.URL)
	t.Setenv("NO_PROXY", "")
	for _, checkout := range []string{clone, linked} {
		consumer := *project
		consumer.root = checkout
		assertProjectAbsent(t, &consumer, ".agents/.acr-applied.json")
		assertProjectAbsent(t, &consumer, ".agents/.gitignore")
		prior := consumer.snapshot()
		text := consumer.runBinary(binary, 0, "verify")
		json := consumer.runBinary(binary, 0, "verify", "--json")
		if !strings.Contains(text.stdout, "Upstream packages were not authenticated") {
			t.Fatalf("verification overstated its result: %s", text.stdout)
		}
		data := journeyEnvelope(t, json.stdout)["result"].(map[string]any)
		if listed := data["paths"].([]any); len(listed) != len(ledger.Targets) {
			t.Fatalf("verification listed %v, want %d files", listed, len(ledger.Targets))
		}
		consumer.assertUnchanged(prior, "offline verification of the committed checkout")
		if got := runDocsGit(t, checkout, "status", "--porcelain"); got != "" {
			t.Fatalf("verification left a dirty checkout: %q", got)
		}
	}
	if requests.Load() != 0 {
		t.Fatalf("verification attempted %d network requests", requests.Load())
	}
	rule := readProjectText(t, project.root, ignore)
	project.run(0, "uninstall", pkg.source)
	if readProjectText(t, project.root, ignore) != rule || readProjectText(t, project.root, gitExcludePath) != exclusions {
		t.Fatal("tracked uninstall removed a committed native file or rewrote Git exclusions")
	}
	after := loadJourneyState(t, project)
	if len(after.Lock.Dependencies) != 0 {
		t.Fatal("tracked uninstall did not remove the dependency")
	}
	tracked := newLockPolicyProject(t)
	tracked.run(0, "init", "--track", "--agent", "codex", "--freshness", "install", "--non-interactive")
	tracked.run(0, "realize")
	journeyGit(t, tracked.root, "add", "-A")
	journeyGit(t, tracked.root, "commit", "-qm", "Record tracked realization")
	installClone := newJourneyProject(t, nil)
	journeyGit(t, installClone.root, "clone", "-q", tracked.root, ".")
	if run := installClone.run(0, "verify"); !strings.Contains(run.stdout, "Verified") {
		t.Fatalf("tracked clone under install policy: %s", run.output())
	}
	return 4
}

func journeyTrackedVerifyRefusals(t *testing.T) int {
	github := newJourneyGitHub(t)
	project := newJourneyProject(t, github)
	seed := newJourneyPackage(t, "example/tracked", "1.0.0")
	github.SeedRelease(seed.fullName, seed.tag, seed.commit, seed.archive)
	refuse := func(want string) {
		t.Helper()
		before := project.snapshot()
		github.ResetRequests()
		result := project.run(cli.ExitChanges, "verify", "--json")
		if journeyError(t, result.stderr)["code"] != "tracked_realization_unverified" || !strings.Contains(result.stderr, want) {
			t.Fatalf("verify did not report %q: %s", want, result.stderr)
		}
		if got := github.Requests(); len(got) != 0 {
			t.Fatalf("refusal contacted GitHub: %v", got)
		}
		project.assertUnchanged(before, "failed verification")
	}
	refuse("no complete tracked realization")
	preview := project.run(cli.ExitChanges, "verify")
	if !strings.Contains(preview.stderr, "the realized files\nor run `"+cli.ProjectCommand(project.root, "acr", "realize", "--track")+"`\n") {
		t.Fatalf("verify recovery options = %q", preview.stderr)
	}
	writeProjectText(t, project.root, dependency.ProjectFilename, "schemaVersion: 2\ntrack_realized: true\n")
	writeProjectText(t, project.root, dependency.LockFilename, "schemaVersion: 2\n")
	if bad := project.run(cli.ExitOperational, "verify"); !strings.Contains(bad.stderr, "set schemaVersion 8") {
		t.Fatalf("legacy schema silently accepted the opt-in: %s", bad.stderr)
	}
	if err := os.Remove(project.path(dependency.ProjectFilename)); err != nil {
		t.Fatal(err)
	}
	before := project.snapshot()
	project.run(0, "init", "--track", "--agent", "codex", "--agent", "cursor", "--freshness", "none", "--dry-run")
	project.assertUnchanged(before, "tracked init dry run")
	project.run(0, "init", "--track", "--agent", "codex", "--agent", "cursor", "--freshness", "none")
	if lock := readProjectText(t, project.root, dependency.LockFilename); !strings.HasPrefix(lock, "schemaVersion: 2\n") || strings.Contains(lock, "realizationHash:") {
		t.Fatal("tracked init did not keep a version 2 lock without a digest")
	}
	refuse("no complete tracked realization")
	project.run(0, "realize")
	project.run(0, "verify") // A recorded empty realization is valid.
	writeProjectText(t, project.root, "AGENTS.md", "# Maintainer notes\n")
	// A lock that moved without realization leaves the tracked digest stale.
	project.run(0, "install", seed.source, "--non-interactive", "--lock-only")
	refuse("stale or invalid")
	project.run(0, "realize")
	state := loadJourneyState(t, project)
	project.run(0, "verify")
	lock := readProjectText(t, project.root, dependency.LockFilename)
	writeProjectText(t, project.root, dependency.LockFilename, strings.Replace(lock, "schemaVersion: 6\n", "schemaVersion: 5\n", 1))
	invalid := project.snapshot()
	github.ResetRequests()
	if bad := project.run(cli.ExitOperational, "verify", "--json"); !strings.Contains(bad.stderr, "set schemaVersion 6") {
		t.Fatalf("verify did not explain the older lock stamp: %s", bad.stderr)
	}
	if got := github.Requests(); len(got) != 0 {
		t.Fatalf("verification with a misversioned lock contacted GitHub: %v", got)
	}
	project.assertUnchanged(invalid, "verification with a misversioned lock")
	writeProjectText(t, project.root, dependency.LockFilename, lock)
	host := readProjectText(t, project.root, "AGENTS.md")
	writeProjectText(t, project.root, "AGENTS.md", strings.Replace(host, "Maintainer notes", "Changed notes", 1))
	refuse("recorded SHA-256")
	writeProjectText(t, project.root, "AGENTS.md", host)
	path := nativeHookExecutable(".codex", seed.fullName, "session-start", "session-start.sh")
	body := readProjectText(t, project.root, path)
	if err := os.Chmod(project.path(path), 0o644); err != nil {
		t.Fatal(err)
	}
	refuse("recorded executable mode")
	reverify2Put(t, project.root, path, body+"# local edit\n", 0o755)
	refuse("recorded SHA-256")
	if err := os.Remove(project.path(path)); err != nil {
		t.Fatal(err)
	}
	refuse("is missing")
	writeProjectText(t, project.root, "same-bytes.sh", body)
	if err := os.Symlink("../../../same-bytes.sh", project.path(path)); err != nil {
		t.Fatal(err)
	}
	refuse("not a symlink")
	if err := os.Remove(project.path(path)); err != nil {
		t.Fatal(err)
	}
	reverify2Put(t, project.root, path, body, 0o755)

	changed := state
	changed.Project.SharedSkills = true
	if err := dependency.WriteState(project.root, changed); err != nil {
		t.Fatal(err)
	}
	refuse("stale or invalid")
	changed = state
	changed.Project.Freshness = "install"
	if err := dependency.WriteState(project.root, changed); err != nil {
		t.Fatal(err)
	}
	refuse("stale or invalid")
	changed = state
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		t.Fatal(err)
	}
	ledger.Targets = ledger.Targets[:len(ledger.Targets)-1]
	changed.Lock.Realization, err = realize.EncodeLedger(ledger)
	if err != nil {
		t.Fatal(err)
	}
	if err := dependency.WriteState(project.root, changed); err != nil {
		t.Fatal(err)
	}
	refuse("stale or invalid")
	if err := dependency.WriteState(project.root, state); err != nil {
		t.Fatal(err)
	}
	project.run(0, "verify")
	next := newJourneyPackage(t, seed.fullName, "1.1.0")
	github.SeedRelease(next.fullName, next.tag, next.commit, next.archive)
	project.run(0, "install", "--non-interactive", "--lock-only")
	resolved := loadJourneyState(t, project)
	if resolved.Lock.Dependencies[0].Commit == state.Lock.Dependencies[0].Commit ||
		!reflect.DeepEqual(resolved.Lock.Realization, state.Lock.Realization) || readProjectText(t, project.root, path) != body {
		t.Fatal("the dependency-only update did not change just the resolution")
	}
	refuse("stale or invalid")
	project.run(0, "realize", "--agent", "codex")
	refuse("stale or invalid")
	project.run(0, "realize")
	project.run(0, "verify")
	project.run(0, "uninstall", seed.source)
	refuse("stale or invalid")
	return 14
}

func TestVerifyBypassesTerminalVersionCache(t *testing.T) {
	harness := newNoticeHarness(t)
	harness.seedCache(noticeLatest)
	harness.probe = func(io.Writer) bool { t.Fatal("verify checked terminal eligibility for version notices"); return true }
	harness.extra = []versioncheck.Option{versioncheck.WithDirectoryInspectionHook(func() {
		t.Fatal("verify inspected the release notice cache")
	})}
	root := t.TempDir()
	for _, flags := range [][]string{nil, {"--json"}} {
		args := append([]string{"verify", "--project", root}, flags...)
		out, diagnostic, code := harness.capture(args...)
		if code != cli.ExitChanges || strings.Contains(out+diagnostic, noticeLatest) || harness.source.count() != 0 {
			t.Fatalf("verify consulted version notices: exit %d, %s%s", code, out, diagnostic)
		}
	}
}

func TestTrackedRealizationRefusesPendingExclusionRecovery(t *testing.T) {
	project, owner := journeyCrashedExclusion(t)
	exclusion := readProjectText(t, project.root, gitExcludePath)
	fence := readProjectText(t, project.root, exclusionJourneyFence)
	owning := *project
	owning.root = owner
	binary := journeyBuiltBinary(t)
	owning.runBinary(binary, 0, "init", "--agent", "cursor", "--freshness", "none", "--non-interactive")
	config := readProjectText(t, owner, dependency.ProjectFilename)
	before := owning.snapshot()
	if readProjectText(t, project.root, gitExcludePath) != exclusion || readProjectText(t, project.root, exclusionJourneyFence) != fence {
		t.Fatal("plain init changed the shared exclusion or fence")
	}
	var retry string
	for _, flags := range [][]string{nil, {"--json"}} {
		args := append([]string{"init", "--track", "--non-interactive"}, flags...)
		result := owning.runBinary(binary, cli.ExitOperational, args...)
		message := result.stderr
		if len(flags) != 0 {
			failure := journeyError(t, result.stderr)
			if failure["code"] != cli.CodeRecoveryConflict {
				t.Fatalf("init returned the wrong recovery code: %s", result.stderr)
			}
			message, _ = failure["message"].(string)
		}
		_, advice, starts := strings.Cut(message, "run '")
		command, _, ends := strings.Cut(advice, "' without --track")
		if !starts || !ends || (retry != "" && command != retry) {
			t.Fatalf("inconsistent recovery command in %s", message)
		}
		retry = command
		for _, fragment := range []string{owner, gitExcludePath, "with tracking disabled"} {
			if !strings.Contains(message, fragment) {
				t.Fatalf("init recovery guidance omitted %q: %s", fragment, result.stderr)
			}
		}
		owning.assertUnchanged(before, "refused init --track")
		if readProjectText(t, project.root, gitExcludePath) != exclusion || readProjectText(t, project.root, exclusionJourneyFence) != fence {
			t.Fatal("refused init --track changed the shared exclusion or fence")
		}
	}
	owning.runBinary(binary, 0, "init", "--track", "--dry-run", "--non-interactive")
	owning.assertUnchanged(before, "dry-run init --track")
	assertRefusal := func(args ...string) {
		t.Helper()
		before := owning.snapshot()
		result := owning.runBinary(binary, cli.ExitOperational, append(args, "--json")...)
		if !strings.Contains(result.stderr, "finish its recovery with tracked mode disabled") ||
			journeyError(t, result.stderr)["code"] != cli.CodeRecoveryConflict || journeyEnvelope(t, result.stderr)["result"] != nil {
			t.Fatalf("pending exclusion recovery was not refused: %s", result.stderr)
		}
		owning.assertUnchanged(before, "refused tracked exclusion recovery")
		if readProjectText(t, project.root, gitExcludePath) != exclusion {
			t.Fatal("refused recovery changed the shared exclusion file")
		}
	}
	assertRefusal("realize", "--track")
	writeProjectText(t, owner, dependency.ProjectFilename, "schemaVersion: 8\nagents: [cursor]\nfreshness: none\ntrack_realized: true\n")
	assertRefusal("realize")
	// Finish recovery in the synthetic owner with its original default policy.
	writeProjectText(t, owner, dependency.ProjectFilename, config)
	recovered := runExclusionAdvice(t, binary, project.root, retry)
	if !strings.Contains(recovered, "Rolled back the interrupted transaction.\n") || !strings.Contains(recovered, "for cursor.") {
		t.Fatalf("configured exclusion recovery did not report rollback and realization separately: %s", recovered)
	}
	owning.runBinary(binary, 0, "init", "--track", "--non-interactive")
	if !loadJourneyState(t, &owning).Project.TrackRealized {
		t.Fatal("init did not enable tracking after explicit recovery")
	}
	owning.runBinary(binary, 0, "realize")
	owning.runBinary(binary, 0, "verify")
}

func TestInitRefusesPendingStateRecovery(t *testing.T) {
	const childRoot = "ACR_TEST_TRACKED_STATE_ROOT"
	const childTarget = "ACR_TEST_TRACKED_STATE_TARGET"
	const childTrack = "ACR_TEST_TRACKED_STATE_OPT_IN"
	const originalComment = "# Before realization\n"
	if root := os.Getenv(childRoot); root != "" {
		target := os.Getenv(childTarget)
		before := readProjectText(t, root, target)
		after, ok := strings.CutSuffix(before, originalComment)
		if !ok {
			t.Fatal("missing noncanonical YAML in interruption fixture")
		}
		if os.Getenv(childTrack) != "" {
			state, err := dependency.LoadState(root)
			if err != nil {
				t.Fatal(err)
			}
			state.Project.EnableTrackedRealization()
			project, _, err := dependency.MarshalState(state)
			if err != nil {
				t.Fatal(err)
			}
			after = string(project)
		}
		err := realize.ApplyFileTransactionWithHooks(root, []realize.FileTransactionEdit{{
			Path: target, Operation: "splice", Before: []byte(before), After: []byte(after), BeforeMode: 0o640, AfterMode: 0o644,
		}}, nil, realize.FileTransactionHooks{AfterEdit: func(int, realize.FileTransactionEdit) error {
			os.Exit(85)
			return nil
		}})
		t.Fatalf("state writer returned instead of crashing: %v", err)
	}
	for _, test := range []struct {
		name, target string
		tracked      bool
	}{
		{"config untracked", dependency.ProjectFilename, false},
		{"config transiently tracked", dependency.ProjectFilename, true},
		{"lock untracked", dependency.LockFilename, false},
		{"lock already tracked", dependency.LockFilename, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			binary := journeyBuiltBinary(t)
			project := newGitJourneyProject(t)
			project.runBinary(binary, 0, "init", "--agent", "cursor", "--freshness", "none", "--non-interactive")
			beforeTracked := test.tracked && test.target == dependency.LockFilename
			if beforeTracked {
				project.runBinary(binary, 0, "realize", "--track")
			} else {
				project.runBinary(binary, 0, "realize")
			}
			canonical := readProjectText(t, project.root, test.target)
			writeProjectText(t, project.root, test.target, canonical+originalComment)
			if err := os.Chmod(project.path(test.target), 0o640); err != nil {
				t.Fatal(err)
			}
			crash := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInitRefusesPendingStateRecovery$")
			crash.Env = append(crash.Environ(), childRoot+"="+project.root, childTarget+"="+test.target)
			if test.tracked && !beforeTracked {
				crash.Env = append(crash.Env, childTrack+"=1")
			}
			var exited *exec.ExitError
			if out, err := crash.CombinedOutput(); !errors.As(err, &exited) || exited.ExitCode() != 85 {
				t.Fatalf("state writer did not crash after rewriting %s: %v\n%s", test.target, err, out)
			}
			if got := readProjectText(t, project.root, test.target); strings.HasSuffix(got, originalComment) || (test.tracked == beforeTracked && got != canonical) {
				t.Fatalf("interruption did not leave %s at the journal's after-state", test.target)
			}
			if state := loadJourneyState(t, project); state.Project.TrackRealized != test.tracked {
				t.Fatalf("interrupted project's tracking = %t, want %t", state.Project.TrackRealized, test.tracked)
			}
			pending := project.runBinary(binary, cli.ExitOperational, "realize", "--dry-run", "--json")
			if journeyError(t, pending.stderr)["code"] != cli.CodePendingTransaction {
				t.Fatalf("interruption did not leave a pending journal: %s", pending.stderr)
			}
			before := project.snapshot()
			for _, flags := range [][]string{nil, {"--track"}} {
				args := append([]string{"init", "--freshness", "install", "--non-interactive"}, flags...)
				for _, output := range [][]string{nil, {"--json"}} {
					result := project.runBinary(binary, cli.ExitOperational, append(args, output...)...)
					message := result.stderr
					if len(output) != 0 {
						failure := journeyError(t, result.stderr)
						if failure["code"] != cli.CodeRecoveryConflict {
							t.Fatalf("init returned the wrong recovery code: %s", result.stderr)
						}
						message, _ = failure["message"].(string)
					}
					for _, fragment := range []string{test.target, project.root, "'acr realize --project '" + project.root + "'' without --track"} {
						if !strings.Contains(message, fragment) {
							t.Fatalf("init recovery guidance omitted %q: %s", fragment, message)
						}
					}
					if strings.Contains(message, "tracking disabled") {
						t.Fatalf("state-only recovery must not require disabling tracking: %s", message)
					}
					project.assertUnchanged(before, "refused init with pending state")
				}
				dryRun := project.runBinary(binary, 0, append(args, "--dry-run")...)
				if !strings.Contains(dryRun.stdout, "Would select") {
					t.Fatalf("dry run did not report the proposed change: %s", dryRun.stdout)
				}
				project.assertUnchanged(before, "dry-run init with pending state")
			}
			project.runBinary(binary, 0, "init", "--non-interactive")
			if test.tracked {
				project.runBinary(binary, 0, "init", "--track", "--non-interactive")
			}
			project.assertUnchanged(before, "unchanged selection with pending state")
			recovered := project.runBinary(binary, 0, "realize", "--json")
			result := journeyResult(t, recovered.stdout)
			if result["rolledBack"] != true || !reflect.DeepEqual(result["agents"], []any{"cursor"}) || result["plan"] == nil {
				t.Fatalf("configured recovery did not report rollback and realization separately: %s", recovered.stdout)
			}
			if state := loadJourneyState(t, project); state.Project.TrackRealized != beforeTracked || state.Project.Freshness != "none" {
				t.Fatalf("ordinary recovery did not recover the original selection: %#v", state.Project)
			}
			project.runBinary(binary, 0, "init", "--freshness", "install", "--non-interactive")
			project.runBinary(binary, 0, "realize", "--track")
			project.runBinary(binary, 0, "verify")
		})
	}
}

const firstInstallChildRoot = "ACR_TEST_FIRST_INSTALL_RECOVERY_ROOT"

func interruptFirstInstall(t *testing.T, root string) {
	t.Helper()
	crash := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestFirstInstallRecoveryAndRetry$")
	crash.Env = append(crash.Environ(), firstInstallChildRoot+"="+root)
	var exited *exec.ExitError
	if out, err := crash.CombinedOutput(); !errors.As(err, &exited) || exited.ExitCode() != 85 {
		t.Fatalf("fixture did not crash after writing the lock: %v\n%s", err, out)
	}
}

func TestFirstInstallRecoveryAndRetry(t *testing.T) {
	const lock = "schemaVersion: 2\n# Interrupted lock write\n"
	if root := os.Getenv(firstInstallChildRoot); root != "" {
		err := realize.ApplyFileTransactionWithHooks(root, []realize.FileTransactionEdit{{
			Path: dependency.LockFilename, Operation: "splice", BeforeAbsent: true, After: []byte(lock), AfterMode: 0o640,
		}}, nil, realize.FileTransactionHooks{AfterEdit: func(int, realize.FileTransactionEdit) error {
			os.Exit(85)
			return nil
		}})
		t.Fatalf("state writer returned instead of crashing: %v", err)
	}
	for _, format := range []string{"text", "json"} {
		t.Run(format, func(t *testing.T) {
			binary := journeyBuiltBinary(t)
			project := newGitJourneyProject(t)
			source := t.TempDir()
			pkg := newJourneyPackage(t, "local/first-install", "1.0.0")
			if err := dependency.ExtractPackageArchive(pkg.archive, source); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(project.path(".agents"), 0o755); err != nil {
				t.Fatal(err)
			}
			wantRecovered := project.snapshot()
			interruptFirstInstall(t, project.root)
			if got := readProjectText(t, project.root, dependency.LockFilename); got != lock {
				t.Fatalf("interrupted lock = %q, want %q", got, lock)
			}
			pending := project.snapshot()
			// Recovery borrows the crashed writer's lock. The lock and its
			// directory remain visible to Git after the journal is retired.
			for _, key := range []string{".agents/.acr-transactions", ".agents/.acr-transactions/.lock", "git:status .agents/"} {
				if value, ok := pending[key]; ok {
					wantRecovered[key] = value
				}
			}
			install := []string{"install", "file:" + source, "--agent", "cursor", "--freshness", "none", "--non-interactive", "--json"}
			refused := project.runBinary(binary, cli.ExitOperational, install...)
			if journeyError(t, refused.stderr)["code"] != cli.CodeRecoveryConflict || !strings.Contains(refused.stderr, dependency.LockFilename) {
				t.Fatalf("first install did not report the pending lock recovery: %s", refused.stderr)
			}
			var outputFlags []string
			if format == "json" {
				outputFlags = []string{"--json"}
			}
			for _, test := range []struct {
				args       []string
				code, want string
			}{
				{[]string{"realize", "--dry-run"}, "realization_failed", "no agent adapters selected"},
				{[]string{"realize", "--dry-run", "--agent", "cursor"}, cli.CodePendingTransaction, "mutating ACR command in the verified owning project"},
				{[]string{"check"}, cli.CodePendingTransaction, "mutating ACR command in the verified owning project"},
			} {
				refusal := project.runBinary(binary, cli.ExitOperational, append(test.args, outputFlags...)...)
				if refusal.stdout != "" || !strings.Contains(refusal.stderr, test.want) || strings.Contains(refusal.stderr, "Rolled back the interrupted transaction.") {
					t.Fatalf("wrong read-only refusal for %v: %s", test.args, refusal.output())
				}
				if format == "json" && (journeyError(t, refusal.stderr)["code"] != test.code || journeyEnvelope(t, refusal.stderr)["result"] != nil) {
					t.Fatalf("wrong JSON refusal for %v: %s", test.args, refusal.stderr)
				}
				if test.code == cli.CodePendingTransaction && (!strings.Contains(refusal.stderr, cli.CodePendingTransaction+":") || strings.Contains(refusal.stderr, "retry the command")) {
					t.Fatalf("pending rollback recommended the wrong recovery for %v: %s", test.args, refusal.stderr)
				}
				project.assertUnchanged(pending, "refused first install and read-only realization")
			}

			recovered := project.runBinary(binary, cli.ExitOperational, append([]string{"realize"}, outputFlags...)...)
			if format == "json" {
				failure := journeyError(t, recovered.stderr)
				status, _ := journeyEnvelope(t, recovered.stderr)["result"].(map[string]any)
				if failure["code"] != "realization_failed" || status["rolledBack"] != true || status["plan"] != nil {
					t.Fatalf("recovery did not distinguish rollback from realization: %s", recovered.stderr)
				}
			} else if !strings.Contains(recovered.stderr, "Rolled back the interrupted transaction.") {
				t.Fatalf("recovery did not report the completed rollback: %s", recovered.stderr)
			}
			if !strings.Contains(recovered.stderr, "Retry your original setup command") || strings.Contains(recovered.stderr, "--agent") {
				t.Fatalf("recovery did not direct the user back to setup: %s", recovered.stderr)
			}
			project.assertUnchanged(wantRecovered, "rollback without realization")

			ordinary := project.runBinary(binary, cli.ExitOperational, "realize", "--json")
			if journeyError(t, ordinary.stderr)["code"] != "realization_failed" || !strings.Contains(ordinary.stderr, "no agent adapters selected") ||
				!strings.Contains(ordinary.stderr, "run acr realize --agent NAME") || journeyEnvelope(t, ordinary.stderr)["result"] != nil {
				t.Fatalf("journal-free realization changed the ordinary no-agent diagnostic: %s", ordinary.stderr)
			}
			project.assertUnchanged(wantRecovered, "journal-free realization without agents")

			project.runBinary(binary, 0, install...)
			state := loadJourneyState(t, project)
			if !reflect.DeepEqual(state.Project.Agents, []string{"cursor"}) || len(state.Lock.Dependencies) != 1 {
				t.Fatalf("retried first install did not persist the selection and dependency: %#v", state)
			}
			applied := project.runBinary(binary, 0, "realize", "--json")
			if result := journeyResult(t, applied.stdout); result["rolledBack"] != nil || !reflect.DeepEqual(result["agents"], []any{"cursor"}) {
				t.Fatalf("realization after setup did not use the saved selection: %s", applied.stdout)
			}
			project.runBinary(binary, 0, "check")
		})
	}
}

func TestMissingLockAfterRollback(t *testing.T) {
	for _, agent := range []string{"claude-code", "codex", "cursor", "antigravity", "grok", "copilot"} {
		t.Run(agent, func(t *testing.T) {
			p := newGitJourneyProject(t)
			reverify2Put(t, p.root, dependency.ProjectFilename, "schemaVersion: 2\nagents: ["+agent+"]\n", 0644)
			if err := os.MkdirAll(p.path(".agents"), 0755); err != nil {
				t.Fatal(err)
			}
			interruptFirstInstall(t, p.root)
			const skill = ".codex/skills/personal/SKILL.md"
			reverify2Put(t, p.root, skill, "my edit\n", 0644)
			result := p.run(cli.ExitOperational, "realize")
			// An agent that needs a newer schema reports that first; both name install.
			missing := strings.Contains(result.stderr, dependency.LockFilename+" is missing") || strings.Contains(result.stderr, "upgrade agents.yaml to schemaVersion")
			if !strings.Contains(result.stderr, "Rolled back the interrupted transaction.") || !missing || !strings.Contains(result.stderr, cli.ProjectCommand(p.root, "acr", "install")) || strings.Contains(result.stderr, "Nothing was written") {
				t.Fatal(result.output())
			}
			if _, err := os.Stat(p.path(dependency.LockFilename)); !os.IsNotExist(err) {
				t.Fatalf("rolled-back lock: %v", err)
			}
			p.run(0, "install")
			if readProjectText(t, p.root, skill) != "my edit\n" {
				t.Fatal("install changed the personal skill")
			}
		})
	}
}
