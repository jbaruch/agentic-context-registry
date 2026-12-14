package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// gitExcludePath is the one file inside .git that ACR writes: uninstall and
// realization own a generated block in it, so a snapshot that dropped it would
// stop proving those promises.
const gitExcludePath = ".git/info/exclude"

// snapshotProjectTree records every product path under root together with the
// evidence a command promise is made of: the content digest, the permission
// bits, the link target of a symlink, and the bare existence of a directory.
// When root is a Git repository it also records that repository's semantic
// state, under the git: keys snapshotGitState writes.
//
// Git's own storage is excluded from the walk. Background maintenance creates
// and removes files such as .git/objects/maintenance.lock while a command runs,
// which made before/after comparisons fail for reasons that had nothing to do
// with the behavior under test (#76). Excluding the storage also hid the index
// and the refs, so a staged mode change or a moved HEAD read as "unchanged";
// snapshotGitState is what puts that evidence back without the noise.
func snapshotProjectTree(t *testing.T, root string) map[string]string {
	t.Helper()
	snapshot := snapshotGitState(t, root)
	err := filepath.WalkDir(root, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(root, filename)
		if err != nil {
			return err
		}
		relative = filepath.ToSlash(relative)
		if relative == "." {
			return nil
		}
		if isTransientGitInternal(relative) {
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(filename)
			if err != nil {
				return err
			}
			snapshot[relative] = "link " + filepath.ToSlash(target)
		case entry.IsDir():
			snapshot[relative] = fmt.Sprintf("dir %04o", info.Mode().Perm())
		default:
			contents, err := os.ReadFile(filename)
			if err != nil {
				return err
			}
			digest := sha256.Sum256(contents)
			snapshot[relative] = fmt.Sprintf("file %04o %s", info.Mode().Perm(), hex.EncodeToString(digest[:]))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot
}

// snapshotGitState records what Git stores about a project as facts rather than
// as bytes: the commit HEAD names, the branch it is on, every index entry with
// its mode and blob, the working-tree status, and the resolved exclude file.
//
// Reading Git's answers rather than Git's files is what separates the evidence
// from the noise. A maintenance lock appearing and disappearing changes none of
// these; staging a mode change, staging content, or moving HEAD changes them
// all, and none of that is visible in the product tree.
//
// The exclude file is resolved through Git, so a linked worktree — whose .git
// is a file and whose info/exclude lives in the common directory — is covered
// by the same key as an ordinary checkout.
func snapshotGitState(t *testing.T, root string) map[string]string {
	t.Helper()
	state := map[string]string{}
	if _, err := os.Lstat(filepath.Join(root, ".git")); err != nil {
		if !os.IsNotExist(err) {
			t.Fatalf("stat %s/.git: %v", root, err)
		}
		state["git:repository"] = "absent"
		return state
	}
	state["git:repository"] = "present"

	if head, err := gitQuery(root, "rev-parse", "HEAD"); err == nil {
		state["git:HEAD"] = head
	} else {
		state["git:HEAD"] = "unborn"
	}
	if branch, err := gitQuery(root, "symbolic-ref", "--quiet", "HEAD"); err == nil {
		state["git:branch"] = branch
	} else {
		state["git:branch"] = "detached"
	}

	staged, err := gitQuery(root, "ls-files", "--stage")
	if err != nil {
		t.Fatalf("read the Git index of %s: %v", root, err)
	}
	for _, line := range strings.Split(staged, "\n") {
		if line == "" {
			continue
		}
		// "<mode> <blob> <stage>\t<path>"
		fields, path, found := strings.Cut(line, "\t")
		if !found {
			t.Fatalf("unreadable index entry %q", line)
		}
		state["git:index "+filepath.ToSlash(path)] = strings.Join(strings.Fields(fields), " ")
	}

	status, err := gitQuery(root, "status", "--porcelain")
	if err != nil {
		t.Fatalf("read the Git status of %s: %v", root, err)
	}
	for _, line := range strings.Split(status, "\n") {
		if len(line) < 4 {
			continue
		}
		state["git:status "+line[3:]] = line[:2]
	}

	excludePath, err := gitQuery(root, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		t.Fatalf("resolve the Git exclude path of %s: %v", root, err)
	}
	if !filepath.IsAbs(excludePath) {
		excludePath = filepath.Join(root, excludePath)
	}
	contents, err := os.ReadFile(excludePath)
	switch {
	case err == nil:
		digest := sha256.Sum256(contents)
		state["git:exclude"] = hex.EncodeToString(digest[:])
	case os.IsNotExist(err):
		state["git:exclude"] = "absent"
	default:
		t.Fatalf("read %s: %v", excludePath, err)
	}
	return state
}

// gitQuery asks Git one question with a fixed identity, fixed dates and no
// global configuration, so the answer is the repository's and not the machine's.
// The identity is there for the probes that have to write a commit to prove the
// snapshot notices one.
func gitQuery(root string, arguments ...string) (string, error) {
	command := exec.Command("git", arguments...)
	command.Dir = root
	command.Env = append(os.Environ(),
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_AUTHOR_NAME=ACR Test", "GIT_AUTHOR_EMAIL=acr@example.invalid",
		"GIT_COMMITTER_NAME=ACR Test", "GIT_COMMITTER_EMAIL=acr@example.invalid",
		"GIT_AUTHOR_DATE=2000-01-01T00:00:00Z", "GIT_COMMITTER_DATE=2000-01-01T00:00:00Z",
	)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", strings.Join(arguments, " "), err, stderr.String())
	}
	return strings.TrimRight(stdout.String(), "\n"), nil
}

// isTransientGitInternal reports whether a path is Git's own storage rather
// than product output. The .git directory itself stays in the snapshot so a
// command that deleted a repository is still caught.
func isTransientGitInternal(relative string) bool {
	switch relative {
	case ".git", ".git/info", gitExcludePath:
		return false
	}
	return strings.HasPrefix(relative, ".git/")
}

// assertTreeUnchanged fails when a command that promised to write nothing
// changed the project.
func assertTreeUnchanged(t *testing.T, before map[string]string, root, what string) {
	t.Helper()
	after := snapshotProjectTree(t, root)
	if reflect.DeepEqual(before, after) {
		return
	}
	for path, value := range after {
		if previous, ok := before[path]; !ok {
			t.Errorf("%s added %s (%s)", what, path, value)
		} else if previous != value {
			t.Errorf("%s changed %s: %s -> %s", what, path, previous, value)
		}
	}
	for path := range before {
		if _, ok := after[path]; !ok {
			t.Errorf("%s removed %s", what, path)
		}
	}
	t.FailNow()
}
