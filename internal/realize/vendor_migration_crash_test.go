//go:build !windows

package realize_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/dependencytest"
	"github.com/jbaruch/agentic-context-registry/internal/migrate"
	"github.com/jbaruch/agentic-context-registry/internal/migrateapp"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
	"go.yaml.in/yaml/v4"
)

const vendorRoot = ".agents/vendor/zeta/"
const transactionRoot = ".agents/.acr-transactions"

var vendorPackages = []string{"alpha", "bravo", "charlie"}

func TestVendoredMigrationRecoversFromSIGKILL(t *testing.T) {
	if point := os.Getenv("ACR_TEST_VENDOR_CRASH_POINT"); point != "" {
		boundary, mixed := strings.CutPrefix(point, "mixed:")
		boundary, ordinary := strings.CutPrefix(boundary, "ordinary:")
		realize.ArmVendorMigrationCrash(boundary)
		root := os.Getenv("ACR_TEST_VENDOR_CRASH_ROOT")
		var err error
		if mixed {
			_, err = runMixedVendorMigration(t, root)
		} else if ordinary {
			_, err = runMappedVendorMigration(t, root, false)
		} else {
			_, err = runVendorMigration(root, false)
		}
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("migration returned before reaching %s", point)
	}
	for _, test := range []struct {
		point     string
		promoted  int
		lock      bool
		project   bool
		receipt   bool
		committed bool
	}{
		{point: "stage"},
		{point: "publish"},
		{point: vendorRoot + "alpha", promoted: 1},
		{point: vendorRoot + "bravo", promoted: 2},
		{point: vendorRoot + "charlie", promoted: 3},
		{point: ".agents/registry.lock", promoted: 3, lock: true},
		{point: "agents.yaml", promoted: 3, lock: true, project: true},
		{point: ".agents/.acr-applied.json", promoted: 3, lock: true, project: true, receipt: true},
		{point: "retire", promoted: 3, lock: true, project: true, receipt: true, committed: true},
	} {
		t.Run(test.point, func(t *testing.T) {
			root := vendorMigrationFixture(t) + string(filepath.Separator)
			killVendorMigration(t, root, test.point)
			assertVendorPathExists(t, root, transactionRoot, true)
			assertVendorPathExists(t, root, ".agents/registry.lock", test.lock)
			assertVendorPathExists(t, root, "agents.yaml", test.project)
			assertVendorPathExists(t, root, ".agents/.acr-applied.json", test.receipt)
			for index, name := range vendorPackages {
				assertVendorPathExists(t, root, vendorRoot+name, index < test.promoted)
			}
			if test.point != "stage" && !test.committed {
				_, err := runVendorMigration(root, true)
				var pending *realize.PendingTransactionError
				// Preview can reject the incomplete state pair before it reaches
				// the journal check when only the lock has been written.
				if err == nil || (test.lock == test.project && !errors.As(err, &pending)) {
					t.Fatalf("dry run with in-flight transaction: %v", err)
				}
				// Vendor entries need the journal version that defines them.
				if pending != nil && pending.SchemaVersion != 2 {
					t.Fatalf("pending vendor journal schemaVersion = %d, want 2", pending.SchemaVersion)
				}
			}
			var promoted os.FileInfo
			if test.promoted != 0 {
				// Keep the first promoted directory's inode allocated after
				// rollback so the retry cannot obtain it by inode reuse.
				tree, err := os.Open(filepath.Join(root, vendorRoot+"alpha"))
				if err != nil {
					t.Fatal(err)
				}
				defer tree.Close()
				promoted, err = tree.Stat()
				if err != nil {
					t.Fatal(err)
				}
			}
			report, err := runVendorMigration(root, false)
			if err != nil || report.Wrote != !test.committed {
				t.Fatalf("retry wrote=%t, error=%v", report.Wrote, err)
			}
			if promoted != nil {
				live, err := os.Stat(filepath.Join(root, vendorRoot+"alpha"))
				if err != nil || os.SameFile(live, promoted) != test.committed {
					t.Fatalf("retry kept interrupted vendor inode, committed=%t, stat error=%v", test.committed, err)
				}
			}
			assertVendorMigrationConverged(t, root, true)
		})
	}
}

func TestVerify8SupersedeRemovesTheVendorTreeOnlyAfterTheCommit(t *testing.T) {
	for _, test := range []struct {
		name       string
		point      string
		vendorLive bool
		rollsBack  bool
		git        bool
		proof      bool
	}{
		{point: "agents.yaml", vendorLive: true, rollsBack: true, git: true},
		{point: "vendor-ownership-commit", vendorLive: true, git: true},
		{name: "vendor-ownership-commit-with-receipt-proof", point: "vendor-ownership-commit", vendorLive: true, proof: true},
		{point: vendorRoot + "alpha"},
		{point: "retire"},
	} {
		name := test.name
		if name == "" {
			name = test.point
		}
		t.Run(name, func(t *testing.T) {
			root := vendorSupersedeFixture(t, false)
			if test.proof {
				seedTrackedReceiptTarget(t, root)
			}
			if test.git {
				if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
					t.Fatalf("git init: %v: %s", err, output)
				}
			}
			before := vendorLockSource(t, root)
			killVendorMigration(t, root, "ordinary:"+test.point)
			assertVendorPathExists(t, root, vendorRoot+"alpha", test.vendorLive)
			const mapped = "github:zeta/alpha"
			if !test.rollsBack && vendorLockSource(t, root) != mapped {
				t.Fatal("cleanup boundary reached before GitHub ownership committed")
			}
			if !test.rollsBack && test.point != "retire" {
				var pending *realize.PendingTransactionError
				err := realize.CheckSetupMutation(root, false)
				version := 4
				if test.proof {
					version = 5
				}
				if !errors.As(err, &pending) || pending.SchemaVersion != version || strings.HasPrefix(pending.ID, ".") {
					t.Fatalf("setup did not see a visible pending v%d journal: %+v (%v)", version, pending, err)
				}
			}
			if test.point == "vendor-ownership-commit" {
				assertVendorPathExists(t, root, ".git/info/acr-exclusion-journal", true)
				var pending *realize.PendingTransactionError
				realizer := realizeapp.NewService(dependency.NewResolver(mappedVendorRemote(t)))
				if _, err := realizer.Run(t.Context(), root, nil, realize.ModeCheck); !errors.As(err, &pending) {
					t.Fatalf("check did not report pending vendor cleanup: %v", err)
				}
				assertVendorPathExists(t, root, vendorRoot+"alpha", true)
				result, err := realizer.Run(t.Context(), root, nil, realize.ModeApply)
				if err != nil || result.RolledBack {
					t.Fatalf("realize without mapping: rolled back=%t, error=%v", result.RolledBack, err)
				}
				assertVendorPathExists(t, root, ".git/info/acr-exclusion-journal", false)
			} else {
				rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), root)
				if err != nil || rolledBack != test.rollsBack {
					t.Fatalf("recover: rolled back=%t, error=%v", rolledBack, err)
				}
			}
			want := mapped
			if test.rollsBack {
				want = before
			}
			if source := vendorLockSource(t, root); source != want {
				t.Fatalf("recovered lock source = %q, want %q", source, want)
			}
			assertVendorPathExists(t, root, vendorRoot+"alpha", test.rollsBack)
			if rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), root); err != nil || rolledBack {
				t.Fatalf("second recovery: rolled back=%t, error=%v", rolledBack, err)
			}
			if source := vendorLockSource(t, root); source != want {
				t.Fatalf("second recovery changed the lock source to %q", source)
			}
			assertVendorPathExists(t, root, vendorRoot+"alpha", test.rollsBack)
			assertVendorContents(t, root, vendorRoot+"operator/notes.md", "User vendor content.\n")
			assertVendorClaimReleased(t, root, true)
		})
	}
}

func TestCommittedVendorCleanupCLI(t *testing.T) {
	repo := t.TempDir()
	owner := filepath.Join(t.TempDir(), "owner")
	for _, args := range [][]string{
		{"init", "-q"},
		{"-c", "user.name=Example", "-c", "user.email=example@example.org", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "Seed"},
		{"worktree", "add", "-q", "--detach", owner},
	} {
		if out, err := exec.Command("git", append([]string{"-C", repo}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	root := filepath.Join(owner, "project")
	if err := os.Rename(vendorSupersedeFixture(t, false), root); err != nil {
		t.Fatal(err)
	}
	const lock = ".agents/registry.lock"
	killVendorMigration(t, root, "ordinary:vendor-ownership-commit")
	const fence = ".git/info/acr-exclusion-journal"
	originalFence := readVendorContents(t, repo, fence)
	project, err := realize.OpenProjectRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer project.Close()
	_, err = realize.InspectRootTransactions(project)
	var pending *realize.PendingTransactionError
	if !errors.As(err, &pending) || pending.Phase != realize.PendingCommittedCleanup {
		t.Fatalf("expected a committed journal: %v", err)
	}
	journal := filepath.Join(transactionRoot, pending.ID, "manifest.json")
	rollbackJournal := filepath.Join(transactionRoot, strings.TrimPrefix(pending.ID, "vendor-cleanup-"))
	originalJournal := readVendorContents(t, root, journal)
	after := readVendorContents(t, root, lock)
	afterHash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(after)))
	const rule = vendorRoot + "alpha/rules/rule-alpha.md"
	remote := &unavailableVendorArchive{}
	app := migrateapp.NewApplication(remote, "test")
	assertFailure := func(t *testing.T, args []string, code string, forbidden []string, want ...string) {
		t.Helper()
		vendor := filepath.Join(root, vendorRoot, "alpha")
		fingerprint, err := dependency.HashVendorTree(vendor)
		if err != nil {
			t.Fatal(err)
		}
		for _, jsonOutput := range []bool{false, true} {
			invocation := append(append([]string{}, args...), "--project", root)
			if jsonOutput {
				invocation = append(invocation, "--json")
			}
			var stdout, stderr bytes.Buffer
			exit := cli.New(&stdout, &stderr, app, cli.Build{Version: "test"}).Run(t.Context(), invocation)
			message := stderr.String()
			if exit != cli.ExitOperational || stdout.Len() != 0 {
				t.Fatalf("%v: exit %d, stdout %q, stderr %q", invocation, exit, stdout.String(), message)
			}
			if jsonOutput {
				var envelope struct {
					OK     bool            `json:"ok"`
					Result json.RawMessage `json:"result"`
					Error  struct {
						Code, Message string
					} `json:"error"`
				}
				if err := json.Unmarshal(stderr.Bytes(), &envelope); err != nil || envelope.OK ||
					len(envelope.Result) != 0 || envelope.Error.Code != code {
					t.Fatalf("unexpected JSON refusal: %s (%v)", message, err)
				}
				message = envelope.Error.Message
			} else if !strings.Contains(message, code+":") {
				t.Fatalf("missing %s in %q", code, message)
			}
			for _, part := range want {
				if !strings.Contains(message, part) {
					t.Fatalf("missing %q in %q", part, message)
				}
			}
			for _, part := range forbidden {
				if strings.Contains(message, part) {
					t.Fatalf("unexpected %q in %q", part, message)
				}
			}
			if strings.Count(message, "'acr realize'") != 1 || strings.Contains(message, "retry the command") ||
				strings.Contains(message, "'acr prepare-exclusion'") || strings.Contains(message, "journal before-state") {
				t.Fatalf("expected one forward-recovery command, got %q", message)
			}
			if got, err := dependency.HashVendorTree(vendor); err != nil || got != fingerprint {
				t.Fatalf("refusal changed the vendor tree: %q, %v", got, err)
			}
		}
	}
	assertStatePreserved := func(t *testing.T, lockBytes, ruleBytes string) {
		t.Helper()
		assertVendorContents(t, root, lock, lockBytes)
		assertVendorContents(t, root, rule, ruleBytes)
		assertVendorContents(t, repo, fence, originalFence)
		if remote.downloads != 0 {
			t.Fatalf("attempted %d archive downloads with pending cleanup", remote.downloads)
		}
	}
	assertPreserved := func(t *testing.T, lockBytes, ruleBytes string) {
		t.Helper()
		assertStatePreserved(t, lockBytes, ruleBytes)
		assertVendorContents(t, root, journal, originalJournal)
	}
	app = migrateapp.NewApplication(mappedVendorRemote(t), "test")
	assertFailure(t, []string{"update", "--lock-only"}, cli.CodePendingTransaction, nil, "finish vendor cleanup")
	assertPreserved(t, after, "Rule for alpha.\n")
	app = migrateapp.NewApplication(remote, "test")
	for _, args := range [][]string{{"prepare-exclusion"}, {"check"}, {"realize", "--dry-run"}} {
		assertFailure(t, args, cli.CodePendingTransaction, nil, "preserve the owning worktree", "finish vendor cleanup")
		assertPreserved(t, after, "Rule for alpha.\n")
	}
	for _, test := range []struct{ name, contents string }{
		{"parseable lock edit", after + "\n"},
		{"malformed lock edit", "dependencies: [\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeVendorFixture(t, root, lock, test.contents, 0o644)
			for _, args := range [][]string{{"realize"}, {"migrate", "tessl"}} {
				assertFailure(t, args, cli.CodeRecoveryConflict, []string{"acr install", "then retry"},
					"independently verified committed bytes", "recorded after-hash "+afterHash,
					"not the journal's before-image or a regenerated lock", "run 'acr realize' in the owning project", "escalate")
				assertPreserved(t, test.contents, "Rule for alpha.\n")
			}
		})
	}
	t.Run("lock schema version type mismatch", func(t *testing.T) {
		version, body, _ := strings.Cut(after, "\n")
		if !strings.HasPrefix(version, "schemaVersion: ") {
			t.Fatalf("committed lock does not start with schemaVersion: %q", version)
		}
		contents := "schemaVersion: not-an-integer\n" + body
		writeVendorFixture(t, root, lock, contents, 0o644)
		assertFailure(t, []string{"realize"}, cli.CodeRecoveryConflict, []string{"fix or remove", "acr install", "then retry"},
			"preserve the current files, journal and any matching fence", "recorded after-hash "+afterHash,
			"independently verified committed bytes", "not the journal's before-image or a regenerated lock",
			"run 'acr realize' in the owning project with a compatible CLI", "Otherwise leave the state intact and escalate")
		_, err := app.Execute(t.Context(), cli.Invocation{Command: cli.CommandRealize, ProjectDirectory: root})
		var cause *yaml.LoadErrors
		if !errors.As(err, &cause) {
			t.Fatalf("recovery conflict lost its YAML decode cause: %v", err)
		}
		assertPreserved(t, contents, "Rule for alpha.\n")
	})

	const config = "agents.yaml"
	originalConfig := readVendorContents(t, root, config)
	t.Run("read-only without agent selection", func(t *testing.T) {
		const noAgents = "schemaVersion: 1\n"
		writeVendorFixture(t, root, config, noAgents, 0o644)
		writeVendorFixture(t, root, lock, after, 0o644)
		for _, args := range [][]string{{"check"}, {"realize", "--dry-run"}} {
			assertFailure(t, args, cli.CodePendingTransaction, []string{"no agent adapters selected"}, "finish vendor cleanup")
			assertPreserved(t, after, "Rule for alpha.\n")
		}
		const malformed = "{\n"
		writeVendorFixture(t, root, journal, malformed, 0o600)
		for _, args := range [][]string{{"check"}, {"realize", "--dry-run"}} {
			assertFailure(t, args, cli.CodeRecoveryConflict, []string{"no agent adapters selected", "after-hash"}, "post-commit vendor cleanup", "escalate")
			assertVendorContents(t, root, journal, malformed)
			assertStatePreserved(t, after, "Rule for alpha.\n")
		}
		assertVendorContents(t, root, config, noAgents)
		writeVendorFixture(t, root, journal, originalJournal, 0o600)
		writeVendorFixture(t, root, config, originalConfig, 0o644)
	})
	for _, test := range []struct {
		name, lockBytes, configBytes, want string
	}{
		{"malformed project YAML", after, "agents: [\n", "inspect agents.yaml before recovery"},
		{"project schema version type mismatch", after, "schemaVersion: not-an-integer\n", "load agents.yaml:"},
		{"unsupported lock schema version", "schemaVersion: 99\n", originalConfig, "unsupported .agents/registry.lock schemaVersion 99"},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeVendorFixture(t, root, lock, test.lockBytes, 0o644)
			writeVendorFixture(t, root, config, test.configBytes, 0o644)
			_, err := app.Execute(t.Context(), cli.Invocation{Command: cli.CommandRealize, ProjectDirectory: root})
			var failure *cli.Error
			if !errors.As(err, &failure) || failure.Code != "realization_failed" || !strings.Contains(failure.Message, test.want) {
				t.Fatalf("unrelated failure was reclassified: %v", err)
			}
			assertVendorContents(t, root, config, test.configBytes)
			assertPreserved(t, test.lockBytes, "Rule for alpha.\n")
		})
	}
	writeVendorFixture(t, root, lock, after, 0o644)
	writeVendorFixture(t, root, config, originalConfig, 0o644)

	writeVendorFixture(t, root, rule, "operator edit\n", 0o644)
	assertFailure(t, []string{"realize"}, cli.CodeRecoveryConflict, nil, vendorRoot+"alpha", "original directory", "recorded contents and modes", "byte-identical replacement is insufficient", "escalate")
	assertPreserved(t, after, "operator edit\n")

	writeVendorFixture(t, root, rule, "Rule for alpha.\n", 0o644)
	const malformedJournal = "{\n"
	writeVendorFixture(t, root, journal, malformedJournal, 0o600)
	assertFailure(t, []string{"check"}, cli.CodeRecoveryConflict, nil, "manifest", "post-commit vendor cleanup", "escalate")
	assertVendorContents(t, root, journal, malformedJournal)
	writeVendorFixture(t, root, journal, originalJournal, 0o600)
	assertPreserved(t, after, "Rule for alpha.\n")

	manifestPath := filepath.Join(root, journal)
	for _, unreadable := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing manifest", true: "unreadable manifest"}[unreadable], func(t *testing.T) {
			if unreadable {
				if err := os.Chmod(manifestPath, 0); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := os.Chmod(manifestPath, 0o600); err != nil {
						t.Error(err)
					}
				})
			} else {
				if err := os.Remove(manifestPath); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { writeVendorFixture(t, root, journal, originalJournal, 0o600) })
			}
			for _, command := range []string{"check", "realize"} {
				assertFailure(t, []string{command}, cli.CodeRecoveryConflict, []string{filepath.Join(rollbackJournal, "manifest.json"), "then retry"},
					journal, "post-commit vendor cleanup", "preserve the current files", "verify and restore the exact committed evidence",
					"exact original manifest and readable permissions", "run 'acr realize' in the owning project", "escalate")
				assertStatePreserved(t, after, "Rule for alpha.\n")
				assertVendorPathExists(t, root, rollbackJournal, false)
				assertVendorPathExists(t, root, filepath.Dir(journal), true)
				if unreadable {
					if info, err := os.Stat(manifestPath); err != nil || info.Mode().Perm() != 0 {
						t.Fatalf("unreadable manifest changed: %v, %v", info, err)
					}
				} else {
					assertVendorPathExists(t, root, journal, false)
				}
			}
		})
		assertPreserved(t, after, "Rule for alpha.\n")
	}

	var stdout, stderr bytes.Buffer
	exit := cli.New(&stdout, &stderr, app, cli.Build{Version: "test"}).Run(t.Context(), []string{"realize", "--project", root})
	if exit != cli.ExitOperational || !strings.Contains(stderr.String(), "fixture archive unavailable") || remote.downloads != 1 {
		t.Fatalf("expected archive error after local cleanup, got exit %d, stderr %q and %d downloads", exit, stderr.String(), remote.downloads)
	}
	assertVendorPathExists(t, root, vendorRoot+"alpha", false)
	assertVendorPathExists(t, repo, fence, false)
	assertVendorClaimReleased(t, root, true)
}

type unavailableVendorArchive struct {
	dependency.Remote
	downloads int
}

func (remote *unavailableVendorArchive) DownloadArchive(context.Context, dependency.Repository, string) ([]byte, error) {
	remote.downloads++
	return nil, errors.New("fixture archive unavailable")
}

func TestOrdinaryVendorCleanupPreservesPostCommitEdit(t *testing.T) {
	root := vendorSupersedeFixture(t, false)
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	killVendorMigration(t, root, "ordinary:vendor-ownership-commit")
	const fence = ".git/info/acr-exclusion-journal"
	assertVendorPathExists(t, root, fence, true)
	const edited = vendorRoot + "alpha/rules/rule-alpha.md"
	writeVendorFixture(t, root, edited, "operator edit\n", 0o644)
	var conflict *realize.RecoveryConflictError
	if err := realize.RecoverTransactions(t.Context(), root); !errors.As(err, &conflict) {
		t.Fatalf("recovery with edited vendor: %v", err)
	}
	assertVendorPathExists(t, root, fence, true)
	assertVendorContents(t, root, edited, "operator edit\n")
	if source := vendorLockSource(t, root); source != "github:zeta/alpha" {
		t.Fatalf("refused cleanup changed the committed source to %q", source)
	}
	writeVendorFixture(t, root, edited, "Rule for alpha.\n", 0o644)
	if rolledBack, err := realize.RecoverTransactionsWithStatus(t.Context(), root); err != nil || rolledBack {
		t.Fatalf("owner cleanup: rolled back=%t, error=%v", rolledBack, err)
	}
	assertVendorPathExists(t, root, vendorRoot+"alpha", false)
	assertVendorPathExists(t, root, fence, false)
	assertVendorClaimReleased(t, root, true)
}

func TestOrdinaryVendorCleanupPreservesReplacement(t *testing.T) {
	root := vendorSupersedeFixture(t, false)
	killVendorMigration(t, root, "ordinary:vendor-ownership-commit")
	const rule = "rules/rule-alpha.md"
	current := filepath.Join(root, vendorRoot, "alpha")
	original := filepath.Join(root, vendorRoot, "saved-alpha")
	if err := os.Rename(current, original); err != nil {
		t.Fatal(err)
	}
	copyVendorFixture(t, original, current)
	var conflict *realize.RecoveryConflictError
	if err := realize.RecoverTransactions(t.Context(), root); !errors.As(err, &conflict) {
		t.Fatalf("recovery with an identical replacement directory: %v", err)
	}
	assertVendorContents(t, current, rule, "Rule for alpha.\n")
	assertVendorContents(t, original, rule, "Rule for alpha.\n")
	if source := vendorLockSource(t, root); source != "github:zeta/alpha" {
		t.Fatalf("refused cleanup changed the committed source to %q", source)
	}
}

func TestOrdinaryVendorCleanupPermissionFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("ordinary directory permissions do not deny deletion as root")
	}
	const (
		vendor = vendorRoot + "alpha"
		rules  = "rules"
		rule   = rules + "/rule-alpha.md"
	)
	for _, recovery := range []bool{false, true} {
		t.Run(fmt.Sprintf("recover=%t", recovery), func(t *testing.T) {
			root := vendorSupersedeFixture(t, false)
			if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
				t.Fatalf("git init: %v: %s", err, output)
			}
			realizer := realizeapp.NewService(dependency.NewResolver(mappedVendorRemote(t)))
			if _, err := realizer.Run(t.Context(), root, nil, realize.ModeApply); err != nil {
				t.Fatalf("realize vendor state after git init: %v", err)
			}
			lockedPath := filepath.Join(root, vendor, rules)
			if err := os.Chmod(lockedPath, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := os.Chmod(lockedPath, 0o755); err != nil && !errors.Is(err, os.ErrNotExist) {
					t.Error(err)
				}
			})
			original, err := os.Stat(filepath.Join(root, vendor))
			if err != nil {
				t.Fatal(err)
			}
			before := make(map[string]string)
			for _, name := range []string{"agents.yaml", ".agents/registry.lock", "CLAUDE.md"} {
				before[name] = readVendorContents(t, root, name)
			}
			if !recovery {
				if _, err := runMappedVendorMigration(t, root, false); !errors.Is(err, os.ErrPermission) ||
					!strings.Contains(err.Error(), vendor+"/"+rules) {
					t.Fatalf("map with a read-only vendor directory = %v", err)
				}
				for name, want := range before {
					assertVendorContents(t, root, name, want)
				}
				if current, err := os.Stat(filepath.Join(root, vendor)); err != nil || !os.SameFile(current, original) {
					t.Fatalf("permission failure did not retain the original tree: %v", err)
				}
				assertVendorContents(t, root, vendor+"/"+rule, "Rule for alpha.\n")
				assertVendorPathExists(t, root, ".git/info/acr-exclusion-journal", false)
				if result, err := realizer.Run(t.Context(), root, nil, realize.ModeApply); err != nil || result.RolledBack || result.Plan.HasChanges() {
					t.Fatalf("realize after compensation: rolled back=%t, error=%v", result.RolledBack, err)
				}
			} else {
				killVendorMigration(t, root, "ordinary:vendor-ownership-commit")
				assertVendorPathExists(t, root, vendor, true)
				if result, err := realizer.Run(t.Context(), root, nil, realize.ModeApply); !errors.Is(err, os.ErrPermission) || result.RolledBack {
					t.Fatalf("recover with a read-only vendor directory: rolled back=%t, error=%v", result.RolledBack, err)
				}
				assertVendorPathExists(t, root, vendor, false)
				matches, err := filepath.Glob(filepath.Join(root, transactionRoot, ".staging-complete-*", "vendor-*", rules))
				if err != nil || len(matches) != 1 {
					t.Fatalf("read-only cleanup residue: %v, %v", matches, err)
				}
				lockedPath = matches[0]
				staged := filepath.Dir(lockedPath)
				assertVendorPathExists(t, staged, "script.sh", false)
				assertVendorContents(t, staged, rule, "Rule for alpha.\n")
				if source := vendorLockSource(t, root); source != "github:zeta/alpha" {
					t.Fatalf("partial removal changed the committed source to %q", source)
				}
				if result, err := realizer.Run(t.Context(), root, nil, realize.ModeApply); !errors.Is(err, os.ErrPermission) || result.RolledBack {
					t.Fatalf("retry before restoring permissions: rolled back=%t, error=%v", result.RolledBack, err)
				}
			}
			if err := os.Chmod(lockedPath, 0o755); err != nil {
				t.Fatal(err)
			}
			if !recovery {
				if report, err := runMappedVendorMigration(t, root, false); err != nil || !report.Wrote {
					t.Fatalf("map after restoring permissions: wrote=%t, error=%v", report.Wrote, err)
				}
			}
			if result, err := realizer.Run(t.Context(), root, nil, realize.ModeApply); err != nil || result.RolledBack {
				t.Fatalf("realize after restoring permissions: rolled back=%t, error=%v", result.RolledBack, err)
			}
			if result, err := realizer.Run(t.Context(), root, nil, realize.ModeApply); err != nil || result.RolledBack || result.Plan.HasChanges() {
				t.Fatalf("second realize: rolled back=%t, changes=%t, error=%v", result.RolledBack, result.Plan.HasChanges(), err)
			}
			assertVendorPathExists(t, root, vendor, false)
			assertVendorPathExists(t, root, ".git/info/acr-exclusion-journal", false)
			assertVendorClaimReleased(t, root, recovery)
			assertVendorContents(t, root, vendorRoot+"operator/notes.md", "User vendor content.\n")
			if source := vendorLockSource(t, root); source != "github:zeta/alpha" {
				t.Fatalf("after successful cleanup, lock source = %q", source)
			}
		})
	}
}

func TestMapSupersedeRemovalFailureRestoresPreviousState(t *testing.T) {
	const ignore = ".agents/.gitignore"
	const receipt = ".agents/.acr-applied.json"
	for _, test := range []struct {
		name, edit         string
		absent, appendRule bool
	}{
		{name: "unchanged-ignore"},
		{name: "initially-absent", absent: true},
		{name: "append-ignore-rule", appendRule: true},
		{name: "ignore-edit-at-failure", edit: ignore},
		{name: "receipt-edit-at-failure", edit: receipt},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := vendorSupersedeFixture(t, false)
			initialIgnore, err := os.Stat(filepath.Join(root, ignore))
			if err != nil {
				t.Fatal(err)
			}
			names := []string{receipt, ignore}
			if test.absent {
				for _, name := range names {
					if err := os.Remove(filepath.Join(root, name)); err != nil {
						t.Fatal(err)
					}
				}
			}
			if test.appendRule {
				if err := os.Chmod(filepath.Join(root, ignore), 0o600); err != nil {
					t.Fatal(err)
				}
				writeVendorFixture(t, root, ignore, "operator-cache", 0o600)
			}
			before := map[string]string{}
			for _, name := range []string{"agents.yaml", ".agents/registry.lock", "CLAUDE.md"} {
				before[name] = readVendorContents(t, root, name)
			}
			vendor := filepath.Join(root, vendorRoot+"alpha")
			original, err := os.Stat(vendor)
			if err != nil {
				t.Fatal(err)
			}
			injected := errors.New("injected vendor cleanup sync failure")
			forwardInfo := make(map[string]os.FileInfo)
			forwardContent := make(map[string]string)
			t.Cleanup(realize.FailVendorCleanupSync(func() error {
				assertVendorPathExists(t, root, vendorRoot+"alpha", false)
				if source := vendorLockSource(t, root); source != "github:zeta/alpha" {
					t.Fatalf("cleanup began before ownership committed: %q", source)
				}
				if test.edit != "" {
					writeVendorFixture(t, root, test.edit, "operator edit\n", 0o600)
				}
				for _, name := range names {
					info, err := os.Stat(filepath.Join(root, name))
					if err != nil {
						t.Fatal(err)
					}
					forwardInfo[name] = info
					forwardContent[name] = readVendorContents(t, root, name)
				}
				return injected
			}))
			if _, err := runMappedVendorMigration(t, root, false); !errors.Is(err, injected) {
				t.Fatalf("supersede removal/restoration error = %v", err)
			}
			for name, want := range before {
				assertVendorContents(t, root, name, want)
			}
			if info, err := os.Stat(vendor); err != nil || !os.SameFile(info, original) {
				t.Fatalf("failed cleanup did not restore the original directory: %v", err)
			}
			assertAuxiliaries := func() {
				t.Helper()
				for _, name := range names {
					info, err := os.Stat(filepath.Join(root, name))
					want := forwardInfo[name]
					if err != nil || !os.SameFile(info, want) || info.Mode() != want.Mode() || !info.ModTime().Equal(want.ModTime()) {
						t.Fatalf("restoration rewrote auxiliary %s: %v", name, err)
					}
					assertVendorContents(t, root, name, forwardContent[name])
				}
			}
			if test.name == "unchanged-ignore" && !os.SameFile(initialIgnore, forwardInfo[ignore]) {
				t.Fatal("forward realization replaced an unchanged ignore file")
			}
			if test.appendRule && (forwardContent[ignore] != "operator-cache\n/.acr-applied.json\n" || forwardInfo[ignore].Mode().Perm() != 0o600) {
				t.Fatal("forward realization did not preserve ignore content and mode")
			}
			assertAuxiliaries()
			realizer := realizeapp.NewService(dependency.NewResolver(unusedVendorRemote{}))
			if result, err := realizer.Run(t.Context(), root, nil, realize.ModeCheck); err != nil || result.Plan.HasChanges() {
				t.Fatalf("check with leftover evidence: %v", err)
			}
			assertAuxiliaries()
			if result, err := realizer.Run(t.Context(), root, nil, realize.ModeApply); err != nil || result.Plan.HasChanges() {
				t.Fatalf("realize with leftover evidence: %v", err)
			}
			if report, err := runMappedVendorMigration(t, root, false); err != nil || !report.Wrote {
				t.Fatalf("retry supersede wrote=%t, error=%v", report.Wrote, err)
			}
			assertVendorPathExists(t, root, vendorRoot+"alpha", false)
		})
	}
}

func vendorLockSource(t *testing.T, root string) string {
	t.Helper()
	state, err := dependency.LoadState(root)
	if err != nil || len(state.Lock.Dependencies) != 1 {
		t.Fatalf("load one source from lock: %v, error=%v", state.Lock.Dependencies, err)
	}
	return state.Lock.Dependencies[0].Source
}

func TestVendoredMigrationRecoversAfterSecondSIGKILL(t *testing.T) {
	root := vendorMigrationFixture(t)
	killVendorMigration(t, root, vendorRoot+"bravo")
	first, err := os.Stat(filepath.Join(root, vendorRoot+"alpha"))
	if err != nil {
		t.Fatal(err)
	}
	killVendorMigration(t, root, "rollback-vendor")
	assertVendorPathExists(t, root, vendorRoot+"alpha", false)
	assertVendorPathExists(t, root, vendorRoot+"bravo", true)
	assertVendorPathExists(t, root, transactionRoot, true)
	if report, err := runVendorMigration(root, false); err != nil || !report.Wrote {
		t.Fatalf("retry wrote=%t, error=%v", report.Wrote, err)
	}
	preserved, err := filepath.Glob(filepath.Join(root, ".agents/.acr-recovered-vendors-*/vendor-000000"))
	if err != nil || len(preserved) != 1 {
		t.Fatalf("preserved rollback tree = %v, error=%v", preserved, err)
	}
	info, err := os.Stat(preserved[0])
	if err != nil || !os.SameFile(first, info) {
		t.Fatalf("recovery changed the preserved first tree's identity: %v", err)
	}
	assertVendorMigrationConverged(t, root, true)
}

func TestLegacyVendorStagingConvergesAfterSIGKILL(t *testing.T) {
	root := vendorMigrationFixture(t)
	// The previous writer renamed the first .acr-vendor-* directory into
	// place and left the next complete stage behind when killed.
	const staged = ".agents/.acr-vendor-3158729610"
	const lookalike = ".agents/.acr-vendor-3158729611"
	for _, copy := range []struct{ pkg, destination string }{
		{"alpha", vendorRoot + "alpha"}, {"bravo", staged}, {"bravo", lookalike},
	} {
		location := filepath.Join(root, copy.destination)
		copyVendorFixture(t, filepath.Join(root, ".tessl/plugins/zeta", copy.pkg), location)
		if err := os.Chmod(location, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The normalized package hash ignores extra empty directories. Ownership
	// proof must account for them before retiring a journal-free tree.
	if err := os.Mkdir(filepath.Join(root, lookalike, "operator"), 0o755); err != nil {
		t.Fatal(err)
	}
	original, err := os.Stat(filepath.Join(root, staged))
	if err != nil {
		t.Fatal(err)
	}
	preview, err := runVendorMigration(root, true)
	if err != nil || preview.Wrote {
		t.Fatalf("dry-run wrote=%t, error=%v", preview.Wrote, err)
	}
	// Dry-run names the stage that apply moves, as well as the one it keeps.
	if !hasVendorNote(preview, legacyRetirementNote, staged) || !hasVendorNote(preview, "ambiguous_legacy_vendor_staging", lookalike) {
		t.Fatalf("dry-run notes omit legacy staging: %+v", preview.Notes)
	}
	assertVendorPathExists(t, root, staged, true)
	killVendorMigration(t, root, staged)
	assertVendorPathExists(t, root, staged, false)
	assertVendorPathExists(t, root, lookalike+"/operator", true)
	if err := realize.RecoverTransactions(t.Context(), root); err != nil {
		t.Fatal(err)
	}
	restored, err := os.Stat(filepath.Join(root, staged))
	if err != nil || !os.SameFile(original, restored) {
		t.Fatalf("rollback did not restore the legacy tree's identity: %v", err)
	}
	assertVendorPathExists(t, root, "agents.yaml", false)
	report, err := runVendorMigration(root, false)
	if err != nil || !report.Wrote {
		t.Fatalf("retry wrote=%t, error=%v", report.Wrote, err)
	}
	assertVendorPathExists(t, root, staged, false)
	assertVendorPathExists(t, root, lookalike+"/operator", true)
	archived, err := filepath.Glob(filepath.Join(root, ".agents/.acr-recovered-vendors-*/vendor-*"))
	if err != nil {
		t.Fatal(err)
	}
	var preserved bool
	for _, filename := range archived {
		info, err := os.Stat(filename)
		if err != nil {
			t.Fatal(err)
		}
		preserved = preserved || os.SameFile(original, info)
	}
	if !preserved {
		t.Fatal("legacy stage inode did not survive retirement")
	}
	if !hasVendorNote(report, "ambiguous_legacy_vendor_staging", lookalike) {
		t.Fatalf("unverified legacy path %s was not reported", lookalike)
	}
	if !hasVendorNote(report, legacyRetirementNote, staged) || hasVendorNote(report, legacyRetirementNote, lookalike) {
		t.Fatalf("apply notes misreport legacy retirement: %+v", report.Notes)
	}
	if err := os.Remove(filepath.Join(root, lookalike, "operator")); err != nil {
		t.Fatal(err)
	}
	// An otherwise matching legacy stage with user-edited bytes must remain.
	writeVendorFixture(t, root, lookalike+"/rules/rule-bravo.md", "User for bravo.\n", 0o644)
	if report, err := runVendorMigration(root, false); err != nil || report.Wrote {
		t.Fatalf("converged retry wrote=%t, error=%v", report.Wrote, err)
	}
	assertVendorContents(t, root, lookalike+"/rules/rule-bravo.md", "User for bravo.\n")
	assertVendorClaimReleased(t, root, true)
	assertVendorContents(t, root, ".agents/.acr-vendor-1234/notes.md", "Pre-existing staging contents.\n")
	if link, err := os.Readlink(filepath.Join(root, ".agents/.acr-vendor-5678")); err != nil || link != "../CLAUDE.md" {
		t.Fatalf("pre-existing staging link = %q, %v", link, err)
	}
	copyVendorFixture(t, filepath.Join(root, ".tessl/plugins/zeta/bravo"), filepath.Join(root, staged))
	if err := os.Chmod(filepath.Join(root, staged), 0o700); err != nil {
		t.Fatal(err)
	}
	if report, err := runVendorMigration(root, false); err != nil || !report.Wrote {
		t.Fatalf("retirement-only apply wrote=%t, error=%v", report.Wrote, err)
	}
	assertVendorPathExists(t, root, staged, false)
	assertVendorClaimReleased(t, root, true)
}

// macOS does not inherit setgid, so these tests set the modes Linux would create.
func TestVendorMigrationAcceptsInheritedSetgid(t *testing.T) {
	t.Run("rollback", func(t *testing.T) {
		root := vendorMigrationFixture(t)
		chmodSetgid(t, filepath.Join(root, ".agents"), 0o755)
		killVendorMigration(t, root, vendorRoot+"alpha")
		directory := setgidRecoveryDirectory(t, root)
		chmodSetgid(t, directory, 0o750)
		if err := realize.RecoverTransactions(t.Context(), root); err == nil || !strings.Contains(err.Error(), "private directory with mode 0700") {
			t.Fatalf("recovery into group-readable directory: %v", err)
		}
		assertVendorPathExists(t, root, vendorRoot+"alpha", true)
		chmodSetgid(t, directory, 0o700)
		retryVendorMigration(t, root)
		preservedVendorTree(t, root, "vendor-000000")
	})
	t.Run("mixed retirement", func(t *testing.T) {
		root := supersededVendorFixture(t)
		chmodSetgid(t, filepath.Join(root, ".agents"), 0o755)
		realize.OnVendorMigrationRename(t, func(target string) {
			if target == vendorRoot+"bravo" {
				setgidRecoveryDirectory(t, root)
			}
		})
		if report, err := runMixedVendorMigration(t, root); err != nil || !report.Wrote {
			t.Fatalf("mixed apply wrote=%t, error=%v", report.Wrote, err)
		}
		assertMixedVendorMigrationConverged(t, root, false)
		preservedVendorTree(t, root, "vendor-000002")
	})
	t.Run("legacy staging", func(t *testing.T) {
		root := vendorMigrationFixture(t)
		chmodSetgid(t, filepath.Join(root, ".agents"), 0o755)
		const staged = ".agents/.acr-vendor-3158729610"
		const openRoot = ".agents/.acr-vendor-3158729611"
		const openChild = ".agents/.acr-vendor-3158729612"
		for _, stage := range []struct {
			name        string
			root, child os.FileMode
		}{{staged, 0o700, 0o755}, {openRoot, 0o750, 0o755}, {openChild, 0o700, 0o775}} {
			location := filepath.Join(root, stage.name)
			copyVendorFixture(t, filepath.Join(root, ".tessl/plugins/zeta/bravo"), location)
			chmodSetgid(t, location, stage.root)
			for _, child := range []string{".tessl-plugin", "rules", "skills", "skills/bravo"} {
				chmodSetgid(t, filepath.Join(location, child), stage.child)
			}
		}
		if report, err := runVendorMigration(root, false); err != nil || !report.Wrote {
			t.Fatalf("apply wrote=%t, error=%v", report.Wrote, err)
		}
		assertVendorPathExists(t, root, staged, false)
		for _, ambiguous := range []string{openRoot, openChild} {
			assertVendorPathExists(t, root, ambiguous, true)
			if err := os.RemoveAll(filepath.Join(root, ambiguous)); err != nil {
				t.Fatal(err)
			}
		}
		assertVendorMigrationConverged(t, root, false)
	})
}

func TestCombinedVendorMigrationRecoversSupersededTree(t *testing.T) {
	for _, point := range []string{vendorRoot + "alpha", "retire"} {
		t.Run(point, func(t *testing.T) {
			root := supersededVendorFixture(t)
			original, err := os.Stat(filepath.Join(root, vendorRoot+"alpha"))
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(root, ".agents/registry.lock"))
			if err != nil {
				t.Fatal(err)
			}
			killVendorMigration(t, root, "mixed:"+point)
			assertVendorPathExists(t, root, vendorRoot+"alpha", false)
			assertVendorPathExists(t, root, vendorRoot+"bravo", true)
			if point != "retire" {
				if err := realize.RecoverTransactions(t.Context(), root); err != nil {
					t.Fatal(err)
				}
				assertVendorContents(t, root, ".agents/registry.lock", string(before))
				assertVendorPathExists(t, root, vendorRoot+"bravo", false)
				restored, err := os.Stat(filepath.Join(root, vendorRoot+"alpha"))
				if err != nil || !os.SameFile(original, restored) {
					t.Fatalf("superseded vendor inode was not restored: %v", err)
				}
			}
			report, err := runMixedVendorMigration(t, root)
			if err != nil || report.Wrote != (point != "retire") || len(report.Lock.Dependencies) != 3 || report.Lock.Dependencies[0].Source != "github:zeta/alpha" {
				t.Fatalf("combined retry wrote=%t, locks=%v, error=%v", report.Wrote, report.Lock.Dependencies, err)
			}
			assertVendorPathExists(t, root, vendorRoot+"alpha", false)
			assertVendorClaimReleased(t, root, true)
			for _, name := range []string{"bravo", "charlie"} {
				assertVendorPathExists(t, root, vendorRoot+name, true)
			}
			if report, err := runMixedVendorMigration(t, root); err != nil || report.Wrote {
				t.Fatalf("converged combined retry wrote=%t, error=%v", report.Wrote, err)
			}
		})
	}
}

func supersededVendorFixture(t *testing.T) string {
	t.Helper()
	return vendorSupersedeFixture(t, true)
}

// Alpha is committed as a vendor package. In mixed mode, bravo and charlie
// are also waiting to be vendored.
func vendorSupersedeFixture(t *testing.T, mixed bool) string {
	t.Helper()
	root := vendorMigrationFixture(t)
	pendingPackages := t.TempDir()
	for _, name := range []string{"bravo", "charlie"} {
		if err := os.Rename(filepath.Join(root, ".tessl/plugins/zeta", name), filepath.Join(pendingPackages, name)); err != nil {
			t.Fatal(err)
		}
	}
	manifest, err := os.ReadFile(filepath.Join(root, "tessl.json"))
	if err != nil {
		t.Fatal(err)
	}
	writeVendorFixture(t, root, "tessl.json", `{"name":"consumer","dependencies":{"zeta/alpha":{"version":"legacy"}}}`, 0o644)
	if report, err := runVendorMigration(root, false); err != nil || !report.Wrote {
		t.Fatalf("initial migration wrote=%t, error=%v", report.Wrote, err)
	}
	if !mixed {
		return root
	}
	for _, name := range []string{"bravo", "charlie"} {
		if err := os.Rename(filepath.Join(pendingPackages, name), filepath.Join(root, ".tessl/plugins/zeta", name)); err != nil {
			t.Fatal(err)
		}
	}
	writeVendorFixture(t, root, "tessl.json", string(manifest), 0o644)
	return root
}

func runMixedVendorMigration(t *testing.T, root string) (migrate.MigrationReport, error) {
	t.Helper()
	return runMappedVendorMigration(t, root, true)
}

func runMappedVendorMigration(t *testing.T, root string, vendorUnmapped bool) (migrate.MigrationReport, error) {
	t.Helper()
	app := migrateapp.NewApplication(mappedVendorRemote(t), "test")
	result, err := app.Execute(context.Background(), cli.Invocation{
		Command: cli.CommandMigrate, Subcommand: "tessl", ProjectDirectory: root,
		VendorUnmapped: vendorUnmapped, Mappings: []string{"zeta/alpha=github:zeta/alpha@latest"}, NonInteractive: true,
	})
	report, _ := result.Value.(migrate.MigrationReport)
	return report, err
}

func mappedVendorRemote(t *testing.T) dependency.Remote {
	t.Helper()
	const repo = "github:zeta/alpha"
	const tag = "v1.0.0"
	commit := strings.Repeat("a", 40)
	archive, err := publish.BuildArchive("alpha", tag, []publish.File{
		{Path: "agent-plugin.yaml", Mode: 0o644, Content: []byte("schemaVersion: 1\nname: zeta/alpha\nversion: 1.0.0\nsource:\n  repository: https://github.com/zeta/alpha\nartifacts:\n  rules:\n    - id: rule-alpha\n      path: rules/rule-alpha.md\n      activation:\n        mode: always\n  skills:\n    - id: alpha\n      path: skills/alpha\n")},
		{Path: "rules/rule-alpha.md", Mode: 0o644, Content: []byte("Rule for alpha.\n")},
		{Path: "skills/alpha/SKILL.md", Mode: 0o644, Content: []byte("# alpha\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	remote := dependencytest.NewRemote()
	remote.Latest[repo] = dependency.Release{ID: 7, Tag: tag}
	remote.Commits[repo+"@"+tag] = commit
	remote.Archives[repo+"@"+commit] = archive.Bytes
	return remote
}

func TestVendoredMigrationRecoveryPreservesUserContent(t *testing.T) {
	t.Run("identical package arrives before its promotion", func(t *testing.T) {
		root := vendorMigrationFixture(t)
		killVendorMigration(t, root, vendorRoot+"alpha")
		source := filepath.Join(root, ".tessl/plugins/zeta/bravo")
		copyVendorFixture(t, source, filepath.Join(root, vendorRoot+"bravo"))
		destination := filepath.Join(root, vendorRoot+"bravo")
		before, err := os.Stat(destination)
		if err != nil {
			t.Fatal(err)
		}
		if report, err := runVendorMigration(root, false); err != nil || !report.Wrote {
			t.Fatalf("retry wrote=%t, error=%v", report.Wrote, err)
		}
		after, err := os.Stat(destination)
		if err != nil || !os.SameFile(before, after) {
			t.Fatalf("pre-existing package replaced: %v", err)
		}
		assertVendorMigrationConverged(t, root, true)
	})
	t.Run("edited package blocks automatic rollback", func(t *testing.T) {
		root := vendorMigrationFixture(t)
		killVendorMigration(t, root, vendorRoot+"bravo")
		const edited = vendorRoot + "alpha/rules/rule-alpha.md"
		writeVendorFixture(t, root, edited, "operator edit\n", 0o644)
		_, err := runVendorMigration(root, false)
		var conflict *realize.RecoveryConflictError
		if !errors.As(err, &conflict) {
			t.Fatalf("retry with changed vendor: %v", err)
		}
		assertVendorContents(t, root, edited, "operator edit\n")
		assertVendorPathExists(t, root, vendorRoot+"bravo", true)
		assertVendorPathExists(t, root, "agents.yaml", false)
		assertVendorPathExists(t, root, transactionRoot, true)
		writeVendorFixture(t, root, edited, "Rule for alpha.\n", 0o644)
		if report, err := runVendorMigration(root, false); err != nil || !report.Wrote {
			t.Fatalf("retry after reconciliation wrote=%t, error=%v", report.Wrote, err)
		}
		assertVendorMigrationConverged(t, root, true)
	})
}

func killVendorMigration(t *testing.T, root, point string) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestVendoredMigrationRecoversFromSIGKILL$")
	cmd.Env = append(os.Environ(), "ACR_TEST_VENDOR_CRASH_POINT="+point, "ACR_TEST_VENDOR_CRASH_ROOT="+root)
	output, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("child did not reach %s: %v\n%s", point, err, output)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || status.Signal() != syscall.SIGKILL {
		t.Fatalf("child did not receive SIGKILL at %s: %v\n%s", point, err, output)
	}
}

type unusedVendorRemote struct{ dependency.Remote }

func runVendorMigration(root string, dryRun bool) (migrate.MigrationReport, error) {
	app := migrateapp.NewApplication(unusedVendorRemote{}, "test")
	result, err := app.Execute(context.Background(), cli.Invocation{
		Command: cli.CommandMigrate, Subcommand: "tessl", ProjectDirectory: root,
		VendorUnmapped: true, DryRun: dryRun, NonInteractive: true,
	})
	report, _ := result.Value.(migrate.MigrationReport)
	return report, err
}

func vendorMigrationFixture(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	declarations := make(map[string]map[string]string)
	for _, name := range vendorPackages {
		id := "zeta/" + name
		prefix := ".tessl/plugins/" + id + "/"
		declarations[id] = map[string]string{"version": "legacy"}
		writeVendorFixture(t, root, prefix+".tessl-plugin/plugin.json", fmt.Sprintf(`{"name":%q,"version":"legacy","rules":["rules"],"skills":["skills"]}`, id), 0o644)
		writeVendorFixture(t, root, prefix+"rules/rule-"+name+".md", "Rule for "+name+".\n", 0o644)
		writeVendorFixture(t, root, prefix+"skills/"+name+"/SKILL.md", "# "+name+"\n", 0o644)
		writeVendorFixture(t, root, prefix+"script.sh", "#!/bin/sh\nexit 0\n", 0o755)
	}
	data, err := json.Marshal(map[string]any{"name": "consumer", "dependencies": declarations})
	if err != nil {
		t.Fatal(err)
	}
	writeVendorFixture(t, root, "tessl.json", string(data), 0o644)
	writeVendorFixture(t, root, "CLAUDE.md", "Operator notes.\n", 0o644)
	writeVendorFixture(t, root, vendorRoot+"operator/notes.md", "User vendor content.\n", 0o644)
	writeVendorFixture(t, root, ".agents/.acr-vendor-1234/notes.md", "Pre-existing staging contents.\n", 0o644)
	if err := os.Symlink("../CLAUDE.md", filepath.Join(root, ".agents/.acr-vendor-5678")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, ".claude/skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../.tessl/plugins/zeta/alpha/skills/alpha", filepath.Join(root, ".claude/skills/tessl__alpha")); err != nil {
		t.Fatal(err)
	}
	return root
}

func writeVendorFixture(t *testing.T, root, name, content string, mode os.FileMode) {
	t.Helper()
	filename := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// os.CopyFS applies the process umask, so restore the modes the vendor writer sets.
func copyVendorFixture(t *testing.T, source, destination string) {
	t.Helper()
	if err := os.CopyFS(destination, os.DirFS(source)); err != nil {
		t.Fatal(err)
	}
	if err := filepath.WalkDir(destination, func(filename string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if info.IsDir() || info.Mode()&0o100 != 0 {
			mode = 0o755
		}
		return os.Chmod(filename, mode)
	}); err != nil {
		t.Fatal(err)
	}
}

func chmodSetgid(t *testing.T, directory string, permissions os.FileMode) {
	t.Helper()
	// An unprivileged chmod drops setgid unless the caller is in the directory's group.
	if err := os.Chown(directory, -1, os.Getegid()); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(directory, os.ModeSetgid|permissions); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(directory); err != nil || info.Mode() != os.ModeDir|os.ModeSetgid|permissions {
		t.Fatalf("setgid fixture %s was not created: %v", directory, err)
	}
}

// setgidRecoveryDirectory stands in for ACR's Mkdir under a setgid parent.
// The pending transaction must still hold a staged promotion at index 1.
func setgidRecoveryDirectory(t *testing.T, root string) string {
	t.Helper()
	stages, err := filepath.Glob(filepath.Join(root, transactionRoot, "*", "vendor-000001"))
	if err != nil || len(stages) != 1 {
		t.Fatalf("pending vendor transaction = %v, %v", stages, err)
	}
	directory := filepath.Join(root, ".agents/.acr-recovered-vendors-"+filepath.Base(filepath.Dir(stages[0])))
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	chmodSetgid(t, directory, 0o700)
	return directory
}

func assertVendorMigrationConverged(t *testing.T, root string, borrowedClaim bool) {
	t.Helper()
	state, err := dependency.LoadState(root)
	if err != nil || len(state.Lock.Dependencies) != len(vendorPackages) {
		t.Fatalf("migration lock has %d dependencies: %v", len(state.Lock.Dependencies), err)
	}
	for index, name := range vendorPackages {
		locked := state.Lock.Dependencies[index]
		destination := filepath.Join(root, vendorRoot+name)
		hash, err := dependency.HashVendorTree(destination)
		if err != nil || locked.Source != "vendor:zeta/"+name || locked.ContentHash != hash {
			t.Fatalf("vendor %s lock %v does not match live hash %q: %v", name, locked, hash, err)
		}
		script, err := os.Stat(filepath.Join(destination, "script.sh"))
		if err != nil || script.Mode().Perm() != 0o755 {
			t.Fatalf("vendor %s lost its executable mode: %v", name, err)
		}
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil || len(ledger.Targets) == 0 {
		t.Fatalf("native realization ledger: %v, %v", ledger, err)
	}
	for _, target := range ledger.Targets {
		content, err := os.ReadFile(filepath.Join(root, target.Path))
		if err != nil || fmt.Sprintf("sha256:%x", sha256.Sum256(content)) != target.OutputHash {
			t.Fatalf("native output %s does not match its ledger: %v", target.Path, err)
		}
	}
	claude, err := os.ReadFile(filepath.Join(root, "CLAUDE.md"))
	if err != nil || !strings.Contains(string(claude), "Operator notes.\n") {
		t.Fatalf("user-owned CLAUDE.md content: %q, %v", claude, err)
	}
	assertVendorPathExists(t, root, ".agents/.acr-applied.json", true)
	assertVendorClaimReleased(t, root, borrowedClaim)
	assertVendorContents(t, root, vendorRoot+"operator/notes.md", "User vendor content.\n")
	assertVendorContents(t, root, ".agents/.acr-vendor-1234/notes.md", "Pre-existing staging contents.\n")
	if link, err := os.Readlink(filepath.Join(root, ".agents/.acr-vendor-5678")); err != nil || link != "../CLAUDE.md" {
		t.Fatalf("pre-existing staging link: %q, %v", link, err)
	}
	legacy, err := filepath.Glob(filepath.Join(root, ".agents/.acr-vendor-*"))
	if err != nil || !reflect.DeepEqual(legacy, []string{filepath.Join(root, ".agents/.acr-vendor-1234"), filepath.Join(root, ".agents/.acr-vendor-5678")}) {
		t.Fatalf("unexpected vendor staging: %v, %v", legacy, err)
	}
	if report, err := runVendorMigration(root, false); err != nil || report.Wrote {
		t.Fatalf("converged retry wrote=%t, error=%v", report.Wrote, err)
	}
	assertVendorClaimReleased(t, root, borrowedClaim)
}

func assertVendorClaimReleased(t *testing.T, root string, borrowed bool) {
	t.Helper()
	if !borrowed {
		assertVendorPathExists(t, root, transactionRoot, false)
		return
	}
	entries, err := os.ReadDir(filepath.Join(root, transactionRoot))
	if err != nil || len(entries) != 1 || entries[0].Name() != ".lock" || !entries[0].Type().IsRegular() {
		t.Fatalf("want only the borrowed transaction lock, got %v, %v", entries, err)
	}
}

const legacyRetirementNote = "legacy_vendor_staging_retirement"

func hasVendorNote(report migrate.MigrationReport, code, path string) bool {
	for _, note := range report.Notes {
		if note.Code == code && note.Path == path {
			return true
		}
	}
	return false
}

func assertVendorContents(t *testing.T, root, name, want string) {
	t.Helper()
	if got := readVendorContents(t, root, name); got != want {
		t.Fatalf("%s content = %q, want %q", name, got, want)
	}
}

func readVendorContents(t *testing.T, root, name string) string {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(root, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(got)
}

func assertVendorPathExists(t *testing.T, root, name string, want bool) {
	t.Helper()
	_, err := os.Lstat(filepath.Join(root, name))
	if (want && err != nil) || (!want && !errors.Is(err, os.ErrNotExist)) {
		t.Fatalf("%s exists, want %t: %v", name, want, err)
	}
}
