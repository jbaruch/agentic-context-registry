package dependency

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

var callerBuild struct {
	once   sync.Once
	dir    string
	binary string
	err    error
}

// localCallerBinary builds the CLI once for every test in the package.
// RemoveCallerBinary, called from TestMain, deletes it.
func localCallerBinary(t *testing.T) string {
	t.Helper()
	callerBuild.once.Do(func() {
		dir, err := os.MkdirTemp("", "acr-callers-")
		if err != nil {
			callerBuild.err = err
			return
		}
		callerBuild.dir, callerBuild.binary = dir, filepath.Join(dir, "acr")
		if out, err := exec.Command("go", "build", "-ldflags", "-X main.version=1.2.3", "-o", callerBuild.binary, "../../cmd/acr").CombinedOutput(); err != nil {
			callerBuild.err = fmt.Errorf("build: %s %w", out, err)
		}
	})
	if callerBuild.err != nil {
		t.Fatal(callerBuild.err)
	}
	return callerBuild.binary
}

// RemoveCallerBinary deletes the shared CLI build.
func RemoveCallerBinary() error {
	if callerBuild.dir == "" {
		return nil
	}
	return os.RemoveAll(callerBuild.dir)
}

func TestLocalReaderSourceBoundary(t *testing.T) {
	review6Binary := localCallerBinary(t)
	for _, inside := range []bool{false, true} {
		t.Run(map[bool]string{false: "external-control", true: "inside-source"}[inside], func(t *testing.T) {
			p, s, svc, _ := localFixture(t)
			ctx := context.Background()
			r, e := svc.InstallLocal(ctx, p, s, false)
			if e != nil {
				t.Fatal(e)
			}
			state, e := LoadState(p)
			if e != nil {
				t.Fatal(e)
			}
			state.Project.Agents = []string{"codex"}
			state.Project.Freshness = "none"
			if e = WriteState(p, state); e != nil {
				t.Fatal(e)
			}
			filename, _, e := localAuthorizationPath(p, r.Dependencies[0].Source)
			if e != nil {
				t.Fatal(e)
			}
			data, e := os.ReadFile(filename)
			if e != nil {
				t.Fatal(e)
			}
			if inside {
				t.Setenv("ACR_STATE_HOME", filepath.Join(s, "state"))
				filename, _, e = localAuthorizationPath(p, r.Dependencies[0].Source)
				if e != nil {
					t.Fatal(e)
				}
				if e = os.MkdirAll(filepath.Dir(filename), 0700); e != nil {
					t.Fatal(e)
				}
				if e = os.WriteFile(filename, data, 0600); e != nil {
					t.Fatal(e)
				}
			}
			sourceBefore := localRecoveryTree(t, s)
			projectBefore := localRecoveryTree(t, p)
			_, authErr := authorizeLocal(p, state.Project.Dependencies[0])
			statuses, listErr := svc.List(p)
			if listErr != nil || len(statuses) != 1 {
				t.Fatalf("list: %v %v", statuses, listErr)
			}
			outdated, outdatedErr := svc.Outdated(ctx, p)
			if outdatedErr != nil || len(outdated) != 1 {
				t.Fatalf("outdated: %v %v", outdated, outdatedErr)
			}
			status := "authorized on this machine"
			if inside {
				status = "not authorized on this machine; " + fmt.Sprint(authErr)
			}
			expectedNotice := fmt.Sprintf("%s is installed from local path %q (%s). Local dependency state is user/machine-specific; do not commit this local row.", state.Project.Dependencies[0].Source, state.Project.Dependencies[0].Path, status)
			message, text := LocalNotice(ctx, p, state.Project.Dependencies[0])
			for _, notice := range []string{statuses[0].LocalAuthorization, outdated[0].Notice, message} {
				if notice != expectedNotice {
					t.Errorf("authorization notice = %q, want %q", notice, expectedNotice)
				}
			}
			expectedText := strings.Replace(expectedNotice, "specific; do not", "specific\ndo not", 1)
			for _, notice := range []string{statuses[0].localAuthorizationText, outdated[0].noticeText, text} {
				if notice != expectedText {
					t.Errorf("authorization notice text = %q, want %q", notice, expectedText)
				}
			}
			_, cleanup, matErr := svc.resolver.MaterializeLockedAt(ctx, p, state.Lock.Dependencies[0])
			if cleanup != nil {
				if e := cleanup(); e != nil {
					t.Fatal(e)
				}
			}
			if inside && matErr == nil || !inside && matErr != nil {
				t.Errorf("materialize: %v", matErr)
			}
			checkOut, checkErr := exec.Command(review6Binary, "check", "--project", p).CombinedOutput()
			if inside && (checkErr == nil || !strings.Contains(string(checkOut), "local_source_unauthorized")) {
				t.Errorf("check: %s %v", checkOut, checkErr)
			}
			if !reflect.DeepEqual(projectBefore, localRecoveryTree(t, p)) {
				t.Fatal("readers changed project")
			}
			out, cliErr := exec.Command(review6Binary, "realize", "--project", p).CombinedOutput()
			t.Logf("inside=%v reader=%v realize=%v output=%s projectChanged=%v", inside, authErr, cliErr, out, !reflect.DeepEqual(projectBefore, localRecoveryTree(t, p)))
			if !reflect.DeepEqual(sourceBefore, localRecoveryTree(t, s)) {
				t.Fatal("source changed")
			}
			if inside {
				_, writerErr := svc.InstallLocal(ctx, p, s, false)
				t.Logf("explicit writer=%v", writerErr)
				if writerErr == nil || !strings.Contains(writerErr.Error(), "outside the local source tree") {
					t.Fatal("writer control did not refuse")
				}
				if authErr == nil || cliErr == nil {
					t.Error("reader accepted plugin-contained authorization and realized it")
				}
				if !reflect.DeepEqual(projectBefore, localRecoveryTree(t, p)) {
					t.Error("refused realize changed project")
				}
			} else if authErr != nil || cliErr != nil {
				t.Fatal("external positive control failed")
			}
		})
	}
}

func TestLocalImplicitRecoveryCallers(t *testing.T) {
	if os.Getenv("REVIEW6_CRASH") == "1" {
		p := os.Getenv("REVIEW6_PROJECT")
		before, e := LoadState(p)
		if e != nil {
			t.Fatal(e)
		}
		desired, _, e := PruneDependency(before, "github:owner/plugin")
		if e != nil {
			t.Fatal(e)
		}
		pd, ld, e := MarshalState(desired)
		if e != nil {
			t.Fatal(e)
		}
		var edits []realize.FileTransactionEdit
		for i, n := range []string{ProjectFilename, LockFilename} {
			b, e := os.ReadFile(filepath.Join(p, n))
			if e != nil {
				t.Fatal(e)
			}
			a := pd
			if i == 1 {
				a = ld
			}
			edits = append(edits, realize.FileTransactionEdit{Path: n, Operation: "splice", Before: b, BeforeMode: 0644, After: a, AfterMode: 0644})
		}
		e = ChangeLocalRemoval(p, "github:owner/plugin", func() error {
			return realize.ApplyFileTransactionWithHooks(p, edits, nil, realize.FileTransactionHooks{TransactionID: func() (string, error) { return "review6-interrupted-removal", nil }, AfterEdit: func(i int, _ realize.FileTransactionEdit) error {
				if i == 1 {
					os.Exit(77)
				}
				return nil
			}})
		})
		t.Fatalf("child returned %v", e)
	}
	review6Binary := localCallerBinary(t)
	const journal = ".agents/.acr-transactions/review6-interrupted-removal"
	for _, tc := range []struct {
		name         string
		interrupt    bool
		editGuidance bool
	}{
		{name: "pending-bare", interrupt: true, editGuidance: true},
		{name: "pending-guard", interrupt: true, editGuidance: true},
		{name: "no-pending", editGuidance: true},
		{name: "reconcile", interrupt: true, editGuidance: true},
		{name: "freshness", interrupt: true, editGuidance: true},
		{name: "github", interrupt: true, editGuidance: true},
		{name: "if-missing", interrupt: true, editGuidance: true},
		{name: "dry-run", interrupt: true, editGuidance: true},
		{name: "settled-no-change"},
		{name: "interrupted-no-change", interrupt: true},
		{name: "interrupted-no-change-cli", interrupt: true},
		{name: "explicit-repair", interrupt: true, editGuidance: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, s, svc, _ := localFixture(t)
			ctx := context.Background()
			if _, e := svc.InstallLocal(ctx, p, s, false); e != nil {
				t.Fatal(e)
			}
			other := t.TempDir()
			if e := ExtractPackageArchive(packageArchive(t, "1.0.0", "original\n"), other); e != nil {
				t.Fatal(e)
			}
			m := filepath.Join(other, "agent-plugin.yaml")
			b, e := os.ReadFile(m)
			if e != nil {
				t.Fatal(e)
			}
			if e = os.WriteFile(m, []byte(strings.ReplaceAll(string(b), "owner/plugin", "owner/other")), 0644); e != nil {
				t.Fatal(e)
			}
			if _, e = svc.InstallLocal(ctx, p, other, false); e != nil {
				t.Fatal(e)
			}
			if tc.interrupt {
				child := exec.Command(os.Args[0], "-test.run=^TestLocalImplicitRecoveryCallers$")
				child.Env = append(os.Environ(), "REVIEW6_CRASH=1", "REVIEW6_PROJECT="+p)
				out, e := child.CombinedOutput()
				var exit *exec.ExitError
				if !errors.As(e, &exit) || exit.ExitCode() != 77 {
					t.Fatalf("child: %s %v", out, e)
				}
			}
			if tc.editGuidance {
				if e = os.WriteFile(filepath.Join(other, "guidance.md"), []byte("changed B\n"), 0644); e != nil {
					t.Fatal(e)
				}
			}
			before := localRecoveryTree(t, p)
			sourceBefore := localRecoveryTree(t, s)
			otherBefore := localRecoveryTree(t, other)
			if _, present := before[filepath.FromSlash(journal)]; present != tc.interrupt {
				t.Fatalf("removal journal present = %v, want %v", present, tc.interrupt)
			}
			var committed []LockedDependency
			if tc.name == "settled-no-change" {
				state, err := LoadState(p)
				if err != nil {
					t.Fatal(err)
				}
				committed = state.Lock.Dependencies
				_, hasPlugin := findLock(committed, "github:owner/plugin")
				_, hasOther := findLock(committed, "github:owner/other")
				if len(committed) != 2 || !hasPlugin || !hasOther {
					t.Fatalf("expected both installed sources in the committed lock, got %+v", committed)
				}
			}
			var result ChangeResult
			var out []byte
			switch tc.name {
			case "pending-guard":
				e = AuthorizeLocalRecovery(p)
			case "reconcile", "dry-run", "settled-no-change", "interrupted-no-change":
				result, e = svc.Reconcile(ctx, p, tc.name == "dry-run")
			case "interrupted-no-change-cli":
				out, e = exec.Command(review6Binary, "install", "--json", "--project", p).Output()
			case "explicit-repair":
				_, e = svc.InstallLocal(ctx, p, other, false)
			case "freshness":
				out, e = exec.Command(review6Binary, "freshness", "run", "--policy", "install", "--project", p).CombinedOutput()
			case "github", "if-missing":
				commit := strings.Repeat("a", 40)
				remote := &fakeGitHub{latest: Release{ID: 7, Tag: "v1.0.0"}, commits: map[string]string{"refs/tags/v1.0.0": commit}, archives: map[string][]byte{commit: packageArchiveFor(t, "owner/release", "1.0.0", "release\n")}}
				remoteService := NewService(NewResolver(remote))
				if tc.name == "github" {
					_, e = remoteService.Install(ctx, p, "github:owner/release", "latest", DowngradeUnset, false)
				} else {
					_, e = remoteService.InstallIfMissing(ctx, p, "github:owner/release", "latest", false)
				}
			case "pending-bare", "no-pending":
				out, e = exec.Command(review6Binary, "install", "--project", p).CombinedOutput()
			}
			after := localRecoveryTree(t, p)
			changed := !reflect.DeepEqual(before, after)
			if !reflect.DeepEqual(sourceBefore, localRecoveryTree(t, s)) || !reflect.DeepEqual(otherBefore, localRecoveryTree(t, other)) {
				t.Fatal("source changed")
			}
			if tc.name == "no-pending" || tc.name == "explicit-repair" {
				if e != nil || !changed {
					t.Fatalf("refresh changed project = %v, err = %v, output = %s", changed, e, out)
				}
				return
			}
			if changed {
				t.Error("caller changed project or journal")
			}
			switch tc.name {
			case "dry-run":
				if e != nil {
					t.Fatalf("dry-run: %v", e)
				}
			case "settled-no-change":
				if e != nil || result.Changed || !reflect.DeepEqual(result.Dependencies, committed) {
					t.Fatalf("settled reconcile = %+v, %v; want unchanged with committed rows %+v", result, e, committed)
				}
			case "interrupted-no-change":
				var conflict *realize.RecoveryConflictError
				if !errors.As(e, &conflict) || !strings.Contains(e.Error(), ProjectFilename) || !strings.Contains(e.Error(), journal) {
					t.Fatalf("expected recovery conflict naming %s and %s, got %v", ProjectFilename, journal, e)
				}
				if !reflect.DeepEqual(result, ChangeResult{}) {
					t.Fatalf("interrupted reconcile returned %+v, want zero ChangeResult", result)
				}
			case "interrupted-no-change-cli":
				var exit *exec.ExitError
				if !errors.As(e, &exit) || exit.ExitCode() != 1 || len(out) != 0 {
					t.Fatalf("bare install --json: err = %v, stdout = %q; want exit 1 and empty stdout", e, out)
				}
				var refusal struct {
					Error  struct{ Code, Message string }
					Result any
				}
				if err := json.Unmarshal(exit.Stderr, &refusal); err != nil {
					t.Fatalf("invalid JSON on stderr: %v: %s", err, exit.Stderr)
				}
				if refusal.Result != nil || refusal.Error.Code != "recovery_conflict" ||
					!strings.Contains(refusal.Error.Message, ProjectFilename) || !strings.Contains(refusal.Error.Message, journal) {
					t.Fatalf("unexpected bare install refusal: %s", exit.Stderr)
				}
			default:
				code := "local_source_unauthorized"
				if tc.name == "freshness" {
					code = "freshness_update_failed"
				}
				if e == nil || !strings.Contains(e.Error()+string(out), code) {
					t.Fatalf("expected %s refusal, got %v %s", code, e, out)
				}
			}
		})
	}
}

func TestLocalReleaseReplacementWithoutAuthorization(t *testing.T) {
	for _, parent := range []bool{false, true} {
		t.Run(map[bool]string{false: "no-parent", true: "existing-parent"}[parent], func(t *testing.T) {
			p, s, svc, remote := localFixture(t)
			ctx := context.Background()
			result, err := svc.InstallLocal(ctx, p, s, false)
			if err != nil {
				t.Fatal(err)
			}
			file, _, err := localAuthorizationPath(p, result.Dependencies[0].Source)
			if err != nil {
				t.Fatal(err)
			}
			if parent {
				err = os.Remove(file)
			} else {
				err = os.RemoveAll(os.Getenv("ACR_STATE_HOME"))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := os.RemoveAll(s); err != nil {
				t.Fatal(err)
			}
			commit := strings.Repeat("a", 40)
			remote.latest = Release{ID: 1, Tag: "v1.0.0"}
			remote.commits = map[string]string{"refs/tags/v1.0.0": commit}
			remote.archives = map[string][]byte{commit: packageArchive(t, "1.0.0", "original\n")}
			if _, err := svc.Install(ctx, p, "github:owner/plugin", "latest", DowngradeUnset, false); err != nil {
				t.Fatal(err)
			}
			state, err := LoadState(p)
			if err != nil {
				t.Fatal(err)
			}
			if state.Project.Dependencies[0].Requested == RequestedLocal || state.Lock.Dependencies[0].Kind == ResolutionLocal {
				t.Fatal("replacement retained local row")
			}
			if _, err := os.Lstat(file); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("grant retained: %v", err)
			}
			if !parent {
				if _, err := os.Lstat(os.Getenv("ACR_STATE_HOME")); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("replacement created store: %v", err)
				}
			}
		})
	}
}

func TestLocalCopiedGrantLocationControls(t *testing.T) {
	for _, mode := range []string{"external", "inside-plugin", "pending", "wrong-root", "inside-project"} {
		t.Run(mode, func(t *testing.T) {
			p, s, svc, _ := localFixture(t)
			ctx := context.Background()
			result, err := svc.InstallLocal(ctx, p, s, false)
			if err != nil {
				t.Fatal(err)
			}
			file, _, err := localAuthorizationPath(p, result.Dependencies[0].Source)
			if err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if mode != "external" {
				base := filepath.Join(s, "state")
				if mode == "inside-project" {
					base = filepath.Join(p, "state")
				}
				t.Setenv("ACR_STATE_HOME", base)
				var record localAuthorization
				if err := json.Unmarshal(data, &record); err != nil {
					t.Fatal(err)
				}
				if mode == "pending" {
					record.Pending = true
				}
				if mode == "wrong-root" {
					record.SourceRoot = localDigest("wrong-root")
				}
				data, err = json.Marshal(record)
				if err != nil {
					t.Fatal(err)
				}
				// Copy a real grant even for the rejected project location. Keep the
				// original relative project/source keys, rather than asking the rejecting helper.
				file = filepath.Join(base, "local", filepath.Base(filepath.Dir(file)), filepath.Base(file))
				if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(file, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			projectBefore, sourceBefore, storeBefore := localRecoveryTree(t, p), localRecoveryTree(t, s), localRecoveryTree(t, os.Getenv("ACR_STATE_HOME"))
			declaration := Declaration{Source: result.Dependencies[0].Source, Requested: RequestedLocal, Path: s}
			_, err = authorizeLocal(p, declaration)
			if mode == "external" {
				if err != nil {
					t.Fatal(err)
				}
			} else {
				requireLocalCode(t, err, "local_source_unauthorized")
			}
			if !reflect.DeepEqual(projectBefore, localRecoveryTree(t, p)) || !reflect.DeepEqual(sourceBefore, localRecoveryTree(t, s)) || !reflect.DeepEqual(storeBefore, localRecoveryTree(t, os.Getenv("ACR_STATE_HOME"))) {
				t.Fatal("reader changed project, source, or authorization store")
			}
		})
	}
}
