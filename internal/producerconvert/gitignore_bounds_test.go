package producerconvert

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestBoundedIgnoreFileExclusiveLimit(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, "exclude")
	put(t, dir, "exclude", "# inert\n", 0o640)
	expected, err := os.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(name, gitPatternFileLimit-1); err != nil {
		t.Fatal(err)
	}
	data, err := readBoundedIgnoreFile(nil, name, expected)
	if err != nil || len(data) != gitPatternFileLimit-1 || !bytes.HasPrefix(data, []byte("# inert\n")) {
		t.Fatalf("below the limit: read %d bytes, %v", len(data), err)
	}
	if err := os.Truncate(name, gitPatternFileLimit); err != nil {
		t.Fatal(err)
	}
	if data, err := readBoundedIgnoreFile(nil, name, expected); len(data) != 0 || err == nil || !strings.Contains(err.Error(), "100 MiB") {
		t.Fatalf("opened file grew to the limit: read %d bytes, %v", len(data), err)
	}
	put(t, dir, "replacement", "# other inert file\n", 0o640)
	if err := os.Rename(filepath.Join(dir, "replacement"), name); err != nil {
		t.Fatal(err)
	}
	var refusal *Error
	if data, err := readBoundedIgnoreFile(nil, name, expected); len(data) != 0 || !errors.As(err, &refusal) || refusal.Code != "source_changed" {
		t.Fatalf("substituted regular file: read %d bytes, %v", len(data), err)
	}
}

func TestManagedGitignoreRejectsOversizedFilesBeforeWrites(t *testing.T) {
	for _, name := range []string{agentsIgnoreFile, "external-exclude"} {
		t.Run(name, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n")
			ignore := filepath.Join(root, name)
			if name == "external-exclude" {
				ignore = filepath.Join(t.TempDir(), name)
				producerGit(t, root, "config", "core.excludesFile", ignore)
			}
			put(t, filepath.Dir(ignore), filepath.Base(ignore), "", 0o640)
			if err := os.Truncate(ignore, gitPatternFileLimit); err != nil {
				t.Fatal(err)
			}
			assertIgnoreRefusalUnchanged(t, root, opts, name, "100 MiB")
		})
	}
}

func TestStandaloneAliasIgnoreReadIsBounded(t *testing.T) {
	dir := t.TempDir()
	const name = ".Agents/.gitignore"
	put(t, dir, name, "", 0o640)
	if err := os.Truncate(filepath.Join(dir, name), gitPatternFileLimit); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	if _, err := standaloneLockAlias(root, nil, true); err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), "100 MiB") {
		t.Fatalf("standalone alias ignore: %v", err)
	}
}

func TestManagedGitignoreBoundsIndexBlob(t *testing.T) {
	for _, tc := range []struct {
		name, size, body, diagnostic string
	}{
		{"invalid size", "not-a-size", "", "invalid Git blob size"},
		{"metadata at limit", strconv.Itoa(gitPatternFileLimit), "", "100 MiB"},
		{"body disagrees", "1", "printf 'xy'", "Git blob size changed"},
		{"body reaches limit", "1", "head -c 104857600 /dev/zero\nexec sleep 45", "output reached the 100 MiB limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n")
			put(t, root, agentsIgnoreFile, "# inert\n", 0o644)
			producerGit(t, root, "add", "-f", "--", agentsIgnoreFile)
			producerGit(t, root, "update-index", "--skip-worktree", "--", agentsIgnoreFile)
			if err := os.Remove(filepath.Join(root, agentsIgnoreFile)); err != nil {
				t.Fatal(err)
			}
			probe := installIgnoreGitFixture(t, fmt.Sprintf(`
case "$*" in
  *" cat-file -s "*) printf '%%s\n' '%s'; exit 0 ;;
  *" cat-file blob "*)
    printf '%%s\n' "$$" > "$ACR_TEST_IGNORE_PROBE/pids"
    %s
    exit 0 ;;
esac
`, tc.size, tc.body))
			assertIgnoreRefusalUnchanged(t, root, opts, agentsIgnoreFile, tc.diagnostic)
			if tc.body == "" {
				absent(t, probe, "pids")
			} else {
				assertIgnoreGitChildrenGone(t, probe)
			}
			absent(t, root, agentsIgnoreFile)
		})
	}
}

func TestManagedGitignoreLateStagingTimeoutRollsBack(t *testing.T) {
	root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n!/.agents/registry.lock\n")
	producerGit(t, root, "config", "core.ignoreCase", "true")
	producerGit(t, root, "add", "--", "rules/guide.md")
	put(t, root, agentsLockFile, "inert\n", 0o644)
	probe := installIgnoreGitFixture(t, `
if [[ -f "$ACR_TEST_IGNORE_PROBE/late" && "$*" == *" ls-files --others --exclude-standard "* ]]; then
  sleep 45 &
  printf '%s %s\n' "$$" "$!" > "$ACR_TEST_IGNORE_PROBE/pids"
  exit 0
fi
`)
	plan, err := Prepare(opts)
	if err != nil {
		t.Fatal(err)
	}
	before, index := treeAt(t, root), read(t, root, ".git/index")
	report, err := plan.apply(transactionHooks{Before: func(phase, _ string) error {
		if phase == "commit" {
			put(t, probe, "late", "", 0o600)
		}
		return nil
	}})
	if report.Wrote || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "Git ls-files timed out") {
		t.Fatalf("late staging check: wrote=%t, %v", report.Wrote, err)
	}
	assertIgnoreGitChildrenGone(t, probe)
	if !matches(before, treeAt(t, root)) || read(t, root, ".git/index") != index {
		t.Fatal("rollback changed the source or index")
	}
	absent(t, root, ReceiptPath)
	absent(t, root, transactionPath)
}

func TestManagedGitignoreLateFileLimitRollsBack(t *testing.T) {
	root, opts := gitignoreProducer(t, fixtureManagedGitignore+"\n!/.agents/\n")
	source := filepath.Join(t.TempDir(), "excludes")
	put(t, filepath.Dir(source), filepath.Base(source), "# inert\n", 0o644)
	producerGit(t, root, "config", "core.excludesFile", source)
	producerGit(t, root, "add", "--", "rules/guide.md")
	plan, err := Prepare(opts)
	if err != nil {
		t.Fatal(err)
	}
	before, index := treeAt(t, root), read(t, root, ".git/index")
	report, err := plan.apply(transactionHooks{Before: func(phase, _ string) error {
		if phase == "commit" {
			return os.Truncate(source, gitPatternFileLimit)
		}
		return nil
	}})
	if report.Wrote || err == nil || !strings.Contains(err.Error(), source) || !strings.Contains(err.Error(), "100 MiB") {
		t.Fatalf("late exclude read: wrote=%t, %v", report.Wrote, err)
	}
	if !matches(before, treeAt(t, root)) || read(t, root, ".git/index") != index {
		t.Fatal("rollback changed the source or index")
	}
	absent(t, root, ReceiptPath)
	absent(t, root, transactionPath)
}

func installIgnoreGitFixture(t *testing.T, body string) string {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	probe := t.TempDir()
	put(t, probe, "git", "#!/bin/bash\nset -euo pipefail\n"+body+"\nexec \"$ACR_TEST_IGNORE_GIT\" \"$@\"\n", 0o700)
	t.Setenv("ACR_TEST_IGNORE_GIT", git)
	t.Setenv("ACR_TEST_IGNORE_PROBE", probe)
	t.Setenv("PATH", probe+string(os.PathListSeparator)+os.Getenv("PATH"))
	return probe
}

func assertIgnoreRefusalUnchanged(t *testing.T, root string, opts Options, name, diagnostic string) {
	t.Helper()
	before := treeAt(t, root)
	index := producerGit(t, root, "ls-files", "--stage")
	for _, dryRun := range []bool{true, false} {
		opts.DryRun = dryRun
		if report, err := Convert(opts); report.Wrote || err == nil || !strings.Contains(err.Error(), name) || !strings.Contains(err.Error(), diagnostic) {
			t.Fatalf("dry-run=%t: wrote=%t, %v", dryRun, report.Wrote, err)
		}
		if !matches(before, treeAt(t, root)) || producerGit(t, root, "ls-files", "--stage") != index {
			t.Fatal("refusal changed the source or index")
		}
		absent(t, root, ReceiptPath)
		absent(t, root, transactionPath)
	}
}

func assertIgnoreGitChildrenGone(t *testing.T, probe string) {
	t.Helper()
	for i, raw := range strings.Fields(read(t, probe, "pids")) {
		pid, err := strconv.Atoi(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(pid, 0); errors.Is(err, syscall.ESRCH) {
			continue
		} else if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			t.Fatalf("Git fixture PID %d was not reaped", pid)
		}
		// Wait for the orphan to finish exiting. Its new parent may not have
		// reaped it yet, so a zombie counts as stopped, not as a live helper.
		deadline := time.After(time.Second)
		for {
			state, err := exec.Command("ps", "-o", "stat=", "-p", raw).Output()
			var exit *exec.ExitError
			if strings.HasPrefix(strings.TrimSpace(string(state)), "Z") || errors.As(err, &exit) && exit.ExitCode() == 1 {
				break
			}
			select {
			case <-deadline:
				t.Fatalf("Git fixture child PID %d not stopped: %q (%v)", pid, state, err)
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
}
