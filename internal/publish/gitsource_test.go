package publish

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestResolveIdentity(t *testing.T) {
	t.Parallel()

	commit := strings.Repeat("a", 40)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, stop := context.WithDeadline(context.Background(), time.Date(2000, time.January, 1, 0, 0, 0, 0, time.UTC))
	defer stop()
	tests := []struct {
		name   string
		ctx    context.Context
		git    fakeGitSource
		code   string
		ctxErr error
		valid  bool
	}{
		{name: "matching v tag", git: fakeGitSource{clean: true, head: commit, tags: []string{"v1.2.3"}}, valid: true},
		{name: "matching bare tag", git: fakeGitSource{clean: true, head: commit, tags: []string{"1.2.3"}}, valid: true},
		{name: "dirty", git: fakeGitSource{head: commit, tags: []string{"v1.2.3"}}, code: CodeDirtyWorktree},
		{name: "status failure", git: fakeGitSource{cleanErr: errors.New("status unavailable")}, code: CodeGitAccess},
		{name: "head failure", git: fakeGitSource{clean: true, headErr: errors.New("HEAD unavailable")}, code: CodeGitAccess},
		{name: "tag failure", git: fakeGitSource{clean: true, head: commit, tagsErr: errors.New("tags unavailable")}, code: CodeGitAccess},
		{name: "missing tag", git: fakeGitSource{clean: true, head: commit}, code: CodeNoPublishableTag},
		{name: "multiple tags", git: fakeGitSource{clean: true, head: commit, tags: []string{"1.2.3", "v1.2.3"}}, code: CodeAmbiguousTag},
		{name: "mismatch", git: fakeGitSource{clean: true, head: commit, tags: []string{"v1.2.4"}}, code: CodeTagVersion},
		{name: "canceled", ctx: canceled, git: fakeGitSource{clean: true, headErr: context.Canceled}, ctxErr: context.Canceled},
		{name: "deadline", ctx: expired, git: fakeGitSource{cleanErr: context.DeadlineExceeded}, ctxErr: context.DeadlineExceeded},
	}
	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			ctx := test.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			identity, err := resolveIdentity(ctx, ".", "1.2.3", &test.git)
			if test.ctxErr != nil {
				var refusal *Error
				if err != test.ctxErr || errors.As(err, &refusal) {
					t.Fatalf("resolveIdentity() = %v, want %v", err, test.ctxErr)
				}
				return
			}
			if test.valid {
				if err != nil || identity.Commit != commit {
					t.Fatalf("resolveIdentity() = %#v, %v", identity, err)
				}
				return
			}
			var publishErr *Error
			if !errors.As(err, &publishErr) || publishErr.Code != test.code {
				t.Fatalf("resolveIdentity() error = %#v, want code %s", err, test.code)
			}
		})
	}
}

type fakeGitSource struct {
	clean    bool
	head     string
	tags     []string
	files    map[string]File
	err      error
	cleanErr error
	headErr  error
	tagsErr  error
	visible  []string
	inside   bool
	ignored  map[string]bool
}

func (fake *fakeGitSource) Worktree(context.Context, string) (bool, error) { return fake.inside, nil }
func (fake *fakeGitSource) ListWorktree(_ context.Context, _, relative string) ([]string, error) {
	var result []string
	for _, name := range fake.visible {
		if relative == "." || name == relative || strings.HasPrefix(name, relative+"/") {
			result = append(result, name)
		}
	}
	return result, nil
}

func (fake *fakeGitSource) Ignored(_ context.Context, _, name string) (bool, error) {
	return fake.ignored[name], nil
}

func (fake *fakeGitSource) Clean(context.Context, string) (bool, error) {
	if fake.cleanErr != nil {
		return false, fake.cleanErr
	}
	return fake.clean, fake.err
}
func (fake *fakeGitSource) Head(context.Context, string) (string, error) {
	if fake.headErr != nil {
		return "", fake.headErr
	}
	return fake.head, fake.err
}
func (fake *fakeGitSource) TagsAtHead(context.Context, string) ([]string, error) {
	if fake.tagsErr != nil {
		return nil, fake.tagsErr
	}
	return append([]string(nil), fake.tags...), fake.err
}
func (fake *fakeGitSource) Tree(_ context.Context, _, _, relative string, recursive bool) ([]treeEntry, error) {
	if fake.err != nil {
		return nil, fake.err
	}
	var entries []treeEntry
	names := make([]string, 0, len(fake.files))
	for name := range fake.files {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		file := fake.files[name]
		if relative == "." {
			if !strings.Contains(name, "/") {
				entries = append(entries, treeEntry{Path: name, Mode: modeString(file), OID: name})
			}
			continue
		}
		if name == relative {
			return []treeEntry{{Path: name, Mode: modeString(file), OID: name}}, nil
		}
		if strings.HasPrefix(name, relative+"/") {
			if !recursive {
				return []treeEntry{{Path: relative, Mode: "040000", OID: relative}}, nil
			}
			entries = append(entries, treeEntry{Path: name, Mode: modeString(file), OID: name})
		}
	}
	return entries, nil
}
func modeString(file File) string {
	if file.Mode.Perm() == 0o755 {
		return "100755"
	}
	return "100644"
}
func (fake *fakeGitSource) Blob(_ context.Context, _, oid string) ([]byte, error) {
	return fake.files[oid].Content, fake.err
}

func runTestGit(t *testing.T, directory string, args ...string) {
	t.Helper()
	command := exec.Command("git", append([]string{"-C", directory}, args...)...)
	command.Env = append(os.Environ(), "GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z")
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, output)
	}
}
