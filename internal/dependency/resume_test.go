package dependency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// resumeRemote answers for a repository whose latest release is beyond the
// barrier, with the held release still resolvable.
func resumeRemote(t *testing.T, newerTag, newerCommit string) *fakeGitHub {
	t.Helper()
	return &fakeGitHub{
		latest:   Release{ID: 2048, Tag: newerTag},
		releases: map[string]Release{heldTag: {ID: 987, Tag: heldTag}, rejectedTag: {ID: 1024, Tag: rejectedTag}},
		commits:  map[string]string{"refs/tags/" + heldTag: strings.Repeat("a", 40), "refs/tags/" + newerTag: newerCommit},
		archives: map[string][]byte{newerCommit: packageArchive(t, strings.TrimPrefix(newerTag, "v"), "resumed\n")},
	}
}

// hashProjectFiles digests every file under root so a dry run can be proved to
// have written nothing at all, not merely nothing to the two state files.
func hashProjectFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	digests := make(map[string]string)
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		contents, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(contents)
		digests[filepath.ToSlash(relative)] = hex.EncodeToString(sum[:])
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return digests
}

func TestResumeDryRunWritesNothing(t *testing.T) {
	t.Parallel()

	root := heldProject(t, strings.Repeat("a", 40))
	before := hashProjectFiles(t, root)
	remote := resumeRemote(t, "v1.4.1", strings.Repeat("e", 40))

	result, err := NewService(NewResolver(remote)).Resume(context.Background(), root, heldSource, true)
	if err != nil {
		t.Fatalf("Resume(--dry-run) error = %v", err)
	}
	if state, ok := result.Proposed(); !ok || state.Lock.Dependencies[0].Tag != "v1.4.1" {
		t.Fatal("missing resumed state for realization preview")
	}
	if !result.Changed {
		t.Fatal("Resume(--dry-run) Changed = false, want the planned resume reported")
	}
	if index, _ := findLock(result.Dependencies, heldSource); result.Dependencies[index].Tag != "v1.4.1" {
		t.Fatalf("Resume(--dry-run) planned lock = %#v", result.Dependencies[index])
	}
	after := hashProjectFiles(t, root)
	if len(after) != len(before) {
		t.Fatalf("Resume(--dry-run) changed the file set: %v -> %v", sortedKeys(before), sortedKeys(after))
	}
	for name, digest := range before {
		if after[name] != digest {
			t.Fatalf("Resume(--dry-run) rewrote %s", name)
		}
	}
}

func TestResumeClearsTheHoldTransactionally(t *testing.T) {
	t.Parallel()

	root := heldProject(t, strings.Repeat("a", 40))
	newerCommit := strings.Repeat("e", 40)
	remote := resumeRemote(t, "v1.4.1", newerCommit)

	result, err := NewService(NewResolver(remote)).Resume(context.Background(), root, heldSource, false)
	if err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	if message := changeOutput(cli.Invocation{Command: cli.CommandResume}, result, nil).Message; !strings.Contains(message, heldSource+" "+heldTag+" -> v1.4.1") {
		t.Errorf("missing active release: %s", message)
	}
	if !result.Changed {
		t.Fatal("Resume() Changed = false")
	}
	if state, ok := result.Proposed(); !ok || state.Lock.Dependencies[0].Commit != newerCommit {
		t.Error("missing committed state for realization")
	}
	out, stderr, code := runApplication(t, NewApplication(&fakeGitHub{err: errors.New("unexpected lookup")}), "resume", heldSource, "--project", root)
	if code != 0 || stderr != "" || !strings.Contains(out, "nothing to resume. It tracks latest. Nothing was written.") {
		t.Errorf("repeat exit %d: %s%s", code, out, stderr)
	}
	loaded, err := LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Project.Dependencies[0].Hold != nil || loaded.Project.Dependencies[0].Requested != "latest" {
		t.Fatalf("resumed declaration = %#v", loaded.Project.Dependencies[0])
	}
	locked := loaded.Lock.Dependencies[0]
	if locked.Hold != nil || locked.Tag != "v1.4.1" || locked.Commit != newerCommit {
		t.Fatalf("resumed lock = %#v", locked)
	}
	if remote.downloadCalls != 1 {
		t.Fatalf("Resume() downloads = %d, want only the resumed release", remote.downloadCalls)
	}
}

func TestResumeLeavesOtherDependenciesByteIdentical(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	pinnedCommit := strings.Repeat("5", 40)
	siblingCommit := strings.Repeat("1", 40)
	state := State{
		Project: Project{SchemaVersion: CurrentSchemaVersion, Dependencies: []Declaration{
			{Source: heldSource, Requested: "latest", Hold: &Hold{Pin: heldTag, Rejected: rejectedTag}},
			{Source: siblingSourc, Requested: "latest"},
			{Source: "github:owner/pinned", Requested: pinnedCommit[:12]},
		}},
		Lock: Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{
			{Source: heldSource, Requested: "latest", Kind: ResolutionRelease, ReleaseID: 987, Tag: heldTag,
				Commit: strings.Repeat("a", 40), PackageVersion: "1.3.2", ContentHash: "sha256:" + strings.Repeat("b", 64),
				Hold: &LockHold{RejectedTag: rejectedTag, RejectedReleaseID: 1024}},
			{Source: siblingSourc, Requested: "latest", Kind: ResolutionRelease, ReleaseID: 5, Tag: "v2.0.0",
				Commit: siblingCommit, PackageVersion: "2.0.0", ContentHash: "sha256:" + strings.Repeat("3", 64)},
			{Source: "github:owner/pinned", Requested: pinnedCommit[:12], Kind: ResolutionCommit, Commit: pinnedCommit,
				PackageVersion: "9.9.9", ContentHash: "sha256:" + strings.Repeat("4", 64)},
		}},
	}
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	resumedCommit := strings.Repeat("e", 40)
	remote := &perSourceGitHub{
		latest:   map[string]Release{heldSource: {ID: 2048, Tag: "v1.4.1"}, siblingSourc: {ID: 5, Tag: "v2.0.0"}},
		commits:  map[string]string{heldSource + "@refs/tags/v1.4.1": resumedCommit, siblingSourc + "@refs/tags/v2.0.0": siblingCommit},
		archives: map[string][]byte{resumedCommit: packageArchive(t, "1.4.1", "resumed\n")},
	}

	if _, err := NewService(NewResolver(remote)).Resume(context.Background(), root, heldSource, false); err != nil {
		t.Fatalf("Resume() error = %v", err)
	}
	loaded, err := LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, source := range []string{siblingSourc, "github:owner/pinned"} {
		index, _ := findLock(loaded.Lock.Dependencies, source)
		original, _ := findLock(state.Lock.Dependencies, source)
		if !reflect.DeepEqual(loaded.Lock.Dependencies[index], state.Lock.Dependencies[original]) {
			t.Fatalf("resume changed unrelated %s:\n%#v\n%#v", source, loaded.Lock.Dependencies[index], state.Lock.Dependencies[original])
		}
	}
	if remote.downloadCalls != 1 {
		t.Fatalf("Resume() downloads = %d, want only the resumed dependency", remote.downloadCalls)
	}
}

func TestResumeRejectsSourcesWithoutAHold(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		source      string
		wantMessage string
	}{
		{name: "undeclared", source: "github:owner/missing", wantMessage: "is not declared"},
		{name: "pinned without a hold", source: siblingSourc, wantMessage: "has no rollback hold; nothing to resume"},
	}
	root := t.TempDir()
	state := State{
		Project: Project{SchemaVersion: CurrentSchemaVersion, Dependencies: []Declaration{{Source: siblingSourc, Requested: "v2.0.0"}}},
		Lock: Lockfile{SchemaVersion: CurrentSchemaVersion, Dependencies: []LockedDependency{{
			Source: siblingSourc, Requested: "v2.0.0", Kind: ResolutionRelease, ReleaseID: 5, Tag: "v2.0.0",
			Commit: strings.Repeat("1", 40), PackageVersion: "2.0.0", ContentHash: "sha256:" + strings.Repeat("3", 64),
		}}},
	}
	if err := WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			remote := &fakeGitHub{err: errors.New("remote must not be called")}
			_, err := NewService(NewResolver(remote)).Resume(context.Background(), root, test.source, false)
			if err == nil || !strings.Contains(err.Error(), test.wantMessage) {
				t.Fatalf("Resume(%s) error = %v, want %q", test.source, err, test.wantMessage)
			}
		})
	}
}

func TestResumeUsageAndJSONEnvelope(t *testing.T) {
	t.Parallel()

	t.Run("missing source", func(t *testing.T) {
		var stdout bytes.Buffer
		var stderr bytes.Buffer
		exitCode := cli.New(&stdout, &stderr, NewApplication(&fakeGitHub{}), cli.Build{Version: "test"}).Run(context.Background(), []string{"resume"})
		if exitCode != cli.ExitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), "acr resume SOURCE") {
			t.Fatalf("Run(resume) exit = %d, stdout = %q, stderr = %q", exitCode, stdout.String(), stderr.String())
		}
	})

	t.Run("dry run envelope", func(t *testing.T) {
		root := heldProject(t, strings.Repeat("a", 40))
		before := hashProjectFiles(t, root)
		remote := resumeRemote(t, "v1.4.1", strings.Repeat("e", 40))
		var stdout bytes.Buffer
		var stderr bytes.Buffer

		exitCode := cli.New(&stdout, &stderr, NewApplication(remote), cli.Build{Version: "test"}).Run(context.Background(), []string{"resume", heldSource, "--project", root, "--dry-run", "--json"})

		if exitCode != cli.ExitSuccess {
			t.Fatalf("Run(resume --dry-run --json) exit = %d, stderr = %q", exitCode, stderr.String())
		}
		var envelope struct {
			OK      bool   `json:"ok"`
			Command string `json:"command"`
			Result  struct {
				Changed  bool            `json:"changed"`
				Versions []VersionChange `json:"versions"`
			} `json:"result"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil {
			t.Fatalf("decode %q: %v", stdout.String(), err)
		}
		if !envelope.OK || envelope.Command != "resume" || !envelope.Result.Changed || len(envelope.Result.Versions) != 1 || envelope.Result.Versions[0].To != "v1.4.1" {
			t.Fatalf("resume envelope = %#v", envelope)
		}
		for name, digest := range before {
			if hashProjectFiles(t, root)[name] != digest {
				t.Fatalf("resume --dry-run rewrote %s", name)
			}
		}
	})
}

func sortedKeys(digests map[string]string) []string {
	names := make([]string, 0, len(digests))
	for name := range digests {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// A crash after the hold was removed leaves unheld files that the pending
// transaction restores. Resume must refuse them, not call them a no-op.
func TestResumeUnheldRefusesPendingTransaction(t *testing.T) {
	if root := os.Getenv("RESUME_CRASH_PROJECT"); root != "" {
		before, err := LoadState(root)
		if err != nil {
			t.Fatal(err)
		}
		after := cloneState(before)
		after.Project.Dependencies[0].Hold = nil
		after.Lock.Dependencies[0].Hold = nil
		afterProject, afterLock, err := MarshalState(after)
		if err != nil {
			t.Fatal(err)
		}
		var edits []realize.FileTransactionEdit
		for i, name := range []string{ProjectFilename, LockFilename} {
			content, err := os.ReadFile(filepath.Join(root, name))
			if err != nil {
				t.Fatal(err)
			}
			next := afterProject
			if i == 1 {
				next = afterLock
			}
			edits = append(edits, realize.FileTransactionEdit{Path: name, Operation: "splice", Before: content, BeforeMode: 0644, After: next, AfterMode: 0644})
		}
		err = realize.ApplyFileTransactionWithHooks(root, edits, nil, realize.FileTransactionHooks{AfterEdit: func(i int, _ realize.FileTransactionEdit) error {
			if i == 1 {
				os.Exit(77)
			}
			return nil
		}})
		t.Fatalf("child returned %v", err)
	}
	root := heldProject(t, strings.Repeat("a", 40))
	child := exec.Command(os.Args[0], "-test.run=^TestResumeUnheldRefusesPendingTransaction$")
	child.Env = append(os.Environ(), "RESUME_CRASH_PROJECT="+root)
	if err := child.Run(); err == nil {
		t.Fatal("crash child exited cleanly")
	}
	state, err := LoadState(root)
	if err != nil || state.Project.Dependencies[0].Hold != nil {
		t.Fatalf("fixture is not an unheld pending state: %v %#v", err, state.Project.Dependencies)
	}
	_, err = NewService(NewResolver(&fakeGitHub{err: errors.New("remote must not be called")})).Resume(context.Background(), root, heldSource, false)
	var notHeld *NotHeldError
	if err == nil || errors.As(err, &notHeld) {
		t.Fatalf("Resume() over a pending transaction = %v, want a recovery error", err)
	}
}

func TestResumeUnheldLocalDependencyReportsItsDirectoryAndRows(t *testing.T) {
	project, source, service, _ := localFixture(t)
	installed, err := service.InstallLocal(context.Background(), project, source, false)
	if err != nil {
		t.Fatal(err)
	}
	locked := installed.Dependencies[0].Source
	for _, args := range [][]string{{"resume", locked, "--project", project}, {"resume", locked, "--project", project, "--json"}} {
		var stdout, stderr bytes.Buffer
		if code := cli.New(&stdout, &stderr, NewApplication(&fakeGitHub{}), cli.Build{Version: "test"}).Run(context.Background(), args); code != cli.ExitSuccess {
			t.Fatalf("%v exit = %d, stderr = %q", args, code, stderr.String())
		}
		out := stdout.String()
		if strings.Contains(out, "pinned") || strings.Contains(out, `"dependencies":null`) {
			t.Fatalf("%v output = %s", args, out)
		}
		if args[len(args)-1] == "--json" {
			var envelope struct {
				Result struct {
					Dependencies []LockedDependency `json:"dependencies"`
				} `json:"result"`
			}
			if err := json.Unmarshal(stdout.Bytes(), &envelope); err != nil || len(envelope.Result.Dependencies) != 1 {
				t.Fatalf("json = %s, %v", out, err)
			}
		} else if !strings.Contains(out, "follows its local directory") {
			t.Fatalf("text = %s", out)
		}
	}
}
