package publish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

type gitSource interface {
	Clean(context.Context, string) (bool, error)
	Head(context.Context, string) (string, error)
	TagsAtHead(context.Context, string) ([]string, error)
	Worktree(context.Context, string) (bool, error)
	ListWorktree(context.Context, string, string) ([]string, error)
	Tree(context.Context, string, string, string, bool) ([]treeEntry, error)
	Blob(context.Context, string, string) ([]byte, error)
	// Ignored reports whether Git's ignore rules exclude the untracked path.
	Ignored(context.Context, string, string) (bool, error)
}

type commandGitSource struct{}

// treeEntry is an immutable record from the resolved commit's tree.
type treeEntry struct{ Path, Mode, OID string }

func (commandGitSource) Clean(ctx context.Context, root string) (bool, error) {
	output, err := runGit(ctx, root, "status", "--porcelain=v1", "--untracked-files=all")
	if err != nil {
		return false, err
	}
	return len(output) == 0, nil
}

func (commandGitSource) Head(ctx context.Context, root string) (string, error) {
	output, err := runGit(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(output))
	if len(commit) != 40 {
		return "", fmt.Errorf("Git returned invalid HEAD commit %q", commit)
	}
	return commit, nil
}

func (commandGitSource) TagsAtHead(ctx context.Context, root string) ([]string, error) {
	output, err := runGit(ctx, root, "tag", "--points-at", "HEAD")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil, nil
	}
	sort.Strings(lines)
	return lines, nil
}

func (commandGitSource) Worktree(ctx context.Context, root string) (bool, error) {
	// Leave missing-directory diagnostics to the manifest loader. Other stat
	// failures must not silently disable Git's view.
	if _, err := os.Stat(root); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	output, err := runGit(ctx, root, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		if notAGitWorkTree(err) {
			return false, nil
		}
		return false, err
	}
	// A bare repository, or a directory inside .git, answers false with a
	// successful exit: Git has no work tree there to list.
	switch strings.TrimSpace(string(output)) {
	case "false":
		return false, nil
	case "true":
		// Continue with Git's file listing.
	default:
		return false, fmt.Errorf("git rev-parse --is-inside-work-tree returned unexpected output %q", output)
	}
	return true, nil
}

// notAGitWorkTree reports the two expected reasons Git has no view of a
// directory: no git executable, or no repository around it. Every other
// failure, such as a safe.directory refusal or an unreadable repository, is a
// real error the caller must see.
func notAGitWorkTree(err error) bool {
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	var failure *gitError
	return errors.As(err, &failure) && failure.exitCode == 128 && strings.HasPrefix(failure.diagnostic, "fatal: not a git repository")
}

func (commandGitSource) ListWorktree(ctx context.Context, root, relative string) ([]string, error) {
	output, err := runGit(ctx, root, "--literal-pathspecs", "ls-files", "-z", "--cached", "--others", "--exclude-standard", "--", relative)
	if err != nil {
		return nil, err
	}
	return nulPaths(output)
}

func nulPaths(output []byte) ([]string, error) {
	if len(output) == 0 {
		return nil, nil
	}
	if output[len(output)-1] != 0 {
		return nil, fmt.Errorf("Git returned an unterminated NUL record")
	}
	records := bytes.Split(output[:len(output)-1], []byte{0})
	paths := make([]string, 0, len(records))
	for _, record := range records {
		if len(record) == 0 {
			return nil, fmt.Errorf("Git returned an empty path record")
		}
		paths = append(paths, string(record))
	}
	return paths, nil
}

func (commandGitSource) Ignored(ctx context.Context, root, name string) (bool, error) {
	_, err := runGit(ctx, root, "check-ignore", "-q", "--", name)
	if err == nil {
		return true, nil
	}
	var failure *gitError
	if errors.As(err, &failure) && failure.exitCode == 1 {
		return false, nil
	}
	return false, err
}

func (commandGitSource) Tree(ctx context.Context, root, commit, relative string, recursive bool) ([]treeEntry, error) {
	args := []string{"--literal-pathspecs", "ls-tree", "-z"}
	if recursive {
		args = append(args, "-r")
	}
	args = append(args, commit)
	if relative != "." {
		args = append(args, "--", relative)
	}
	output, err := runGit(ctx, root, args...)
	if err != nil {
		return nil, err
	}
	records, err := nulPaths(output)
	if err != nil {
		return nil, err
	}
	entries := make([]treeEntry, 0, len(records))
	for _, record := range records {
		metadata, name, found := strings.Cut(record, "\t")
		fields := strings.Fields(metadata)
		if !found || name == "" || len(fields) != 3 || !validTreeRecord(fields) {
			return nil, fmt.Errorf("Git returned malformed tree record %q", record)
		}
		entries = append(entries, treeEntry{Path: name, Mode: fields[0], OID: fields[2]})
	}
	return entries, nil
}

func validTreeRecord(fields []string) bool {
	if len(fields) != 3 {
		return false
	}
	mode, kind, oid := fields[0], fields[1], fields[2]
	if !(mode == "040000" && kind == "tree" || mode == "160000" && kind == "commit" || (mode == "100644" || mode == "100755" || mode == "120000") && kind == "blob") {
		return false
	}
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for _, c := range oid {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (commandGitSource) Blob(ctx context.Context, root, oid string) ([]byte, error) {
	return runGit(ctx, root, "cat-file", "blob", oid)
}

// PackageListing selects Git's worktree inventory, or the legacy filesystem
// behavior when there is no Git worktree. No filesystem reconciliation occurs.
func PackageListing(ctx context.Context, root string) (manifest.ListFiles, error) {
	return packageListing(ctx, root, commandGitSource{})
}

func packageListing(ctx context.Context, root string, source gitSource) (manifest.ListFiles, error) {
	inside, err := source.Worktree(ctx, root)
	if err != nil {
		return nil, gitAccessError(ctx, "inspect Git worktree", err)
	}
	if !inside {
		return nil, nil
	}
	return func(relative string, directory bool) ([]string, error) {
		names, err := source.ListWorktree(ctx, root, relative)
		if err != nil {
			return nil, gitAccessError(ctx, "list package paths", err)
		}
		if !directory {
			// ls-files also accepts directory selectors. A required file
			// request resolves leaves at its own depth, never descendants of
			// a directory occupying that pathname in the index.
			leaves := make([]string, 0, len(names))
			for _, name := range names {
				if strings.Count(name, "/") == strings.Count(relative, "/") {
					leaves = append(leaves, name)
				}
			}
			names = leaves
		}
		return names, nil
	}, nil
}

func gitAccessError(ctx context.Context, action string, err error) error {
	return gitCommandFailure(ctx, action, "verify repository access and integrity (git fsck), then retry", err)
}

// gitCommandFailure records one Git failure. Cancellation stays the context
// error. A path Git could not read needs permission repair, not the caller's
// advice. Every other failure keeps the caller's recovery advice: a nonzero
// exit does not carry a separate signal that the captured bytes were cut short.
func gitCommandFailure(ctx context.Context, action, advice string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	var unreadable *unreadablePathError
	if errors.As(err, &unreadable) {
		advice = "Git could not read the paths it named, so its file listing, worktree status or ignore decision is incomplete; give the user running acr read access to them (a directory, including each one above a named file, also needs execute permission; relative paths start at the repository root), then retry"
	}
	return publishError(CodeGitAccess, "%s: %v; %s", action, err, advice)
}

func readTreeFiles(ctx context.Context, root string, identity Identity, value manifest.Manifest, source gitSource) ([]File, error) {
	selected := map[string]treeEntry{}
	list := func(relative string, directory bool) ([]string, error) {
		// Resolve the root without a trailing slash: a symlink or gitlink at a
		// skill root must be rejected rather than hidden by recursive selection.
		entries, err := source.Tree(ctx, root, identity.Commit, relative, false)
		if err != nil {
			return nil, gitAccessError(ctx, "select committed package path", err)
		}
		if relative == "." && directory {
			names := make([]string, 0, len(entries))
			for _, entry := range entries {
				if entry.Mode != "040000" {
					selected[entry.Path] = entry
					names = append(names, entry.Path)
				}
			}
			return names, nil
		}
		if len(entries) == 0 {
			if directory {
				// SelectListed also requires this skill's SKILL.md. Diagnose
				// that leaf's absence (and its ignore rule), even when Git
				// has no tree at the root because every descendant is ignored.
				return nil, nil
			}
			ignored, err := source.Ignored(ctx, root, relative)
			if err != nil {
				return nil, gitAccessError(ctx, "inspect ignore rules for absent declaration", err)
			}
			message := fmt.Sprintf("tag %q does not contain %q. ", identity.Tag, relative) +
				"Check the tagged tree for the file's exact committed path spelling. " +
				"If the file is committed under a different spelling, correct the declaration in agent-plugin.yaml, commit and retag."
			if ignored {
				return nil, publishError(CodeUnpublishable, "%s Git ignores %q. If the declared spelling is intentional, stop declaring it in agent-plugin.yaml or intentionally change the ignore rule and track the file. Commit the change and retag", message, relative)
			}
			return nil, publishError(CodeUnpublishable, "%s Otherwise, commit the declared file and retag, or stop declaring it in agent-plugin.yaml", message)
		}
		if len(entries) != 1 {
			return nil, gitAccessError(ctx, "select committed package path", fmt.Errorf("Git returned multiple roots for %q", relative))
		}
		entry := entries[0]
		if entry.Path != relative {
			return nil, publishError(CodeUnpublishable, "agent-plugin.yaml declares %+q but Git stores %+q; correct the declaration in agent-plugin.yaml to Git's exact spelling, commit and retag before publication", relative, entry.Path)
		}
		if directory {
			if entry.Mode != "040000" {
				return nil, unsupportedEntry(entry, true)
			}
			entries, err = source.Tree(ctx, root, identity.Commit, relative, true)
			if err != nil {
				return nil, gitAccessError(ctx, "list committed skill files", err)
			}
		}
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			if entry.Mode != "100644" && entry.Mode != "100755" {
				return nil, unsupportedEntry(entry, false)
			}
			selected[entry.Path] = entry
			names = append(names, entry.Path)
		}
		return names, nil
	}
	names, err := manifest.SelectListed(value, list, func(name string) (fs.FileMode, error) {
		entry, exists := selected[name]
		if !exists {
			return 0, fs.ErrNotExist
		}
		switch entry.Mode {
		case "100644":
			return 0o644, nil
		case "100755":
			return 0o755, nil
		case "120000":
			return fs.ModeSymlink, nil
		default:
			return fs.ModeIrregular, nil
		}
	})
	if err != nil {
		return nil, err
	}
	files := make([]File, 0, len(names))
	for _, name := range names {
		entry := selected[name]

		content, err := source.Blob(ctx, root, entry.OID)
		if err != nil {
			return nil, gitAccessError(ctx, fmt.Sprintf("read Git blob for %q", name), err)
		}
		mode := fs.FileMode(0o644)
		if entry.Mode == "100755" {
			mode = 0o755
		}
		files = append(files, File{Path: name, Mode: mode, Content: content})
	}
	return files, nil
}

func unsupportedEntry(entry treeEntry, directory bool) error {
	kind := "entry"
	switch entry.Mode {
	case "120000":
		kind = "symbolic link"
	case "160000":
		kind = "gitlink"
	case "040000":
		kind = "directory"
	}
	replacement := "regular file"
	if directory {
		replacement = "directory containing regular files"
	}
	return publishError(CodeUnpublishable, "Git tree path %q has unsupported %s mode %s; replace it with a %s committed to the tagged tree, or stop declaring it in agent-plugin.yaml", entry.Path, kind, entry.Mode, replacement)
}

// gitError is a failed git invocation. It keeps the exit status and Git's own
// diagnostic so callers can tell an expected non-result from a tool failure.
type gitError struct {
	args       []string
	exitCode   int
	diagnostic string
	cause      error
}

func (failure *gitError) Error() string {
	return fmt.Sprintf("git %s: %s", strings.Join(failure.args, " "), failure.diagnostic)
}

func (failure *gitError) Unwrap() error { return failure.cause }

// unreadablePathError is a Git command that warned it could not open a
// directory, read an ignore or attributes file, or inspect a tracked file.
// Git still exits as if its answer were complete, but the listing, status or
// ignore decision omits what lies behind that path. It is not a *gitError, so
// no caller mistakes its exit status for an expected answer.
type unreadablePathError struct{ gitError }

// unreadablePathWarnings are the prefixes of Git's warnings that a directory
// could not be opened or an ignore or attributes file could not be read.
var unreadablePathWarnings = []string{"warning: could not open directory '", "warning: unable to access '"}

// deniedPathSuffix ends the line "<path>: Permission denied" that git status
// prints, with exit 0 and no "warning:" prefix, when it cannot lstat a tracked
// file, such as one inside a readable directory without execute permission.
// Status then omits that file's modification.
const deniedPathSuffix = ": Permission denied"

// warnsUnreadablePath reports whether stderr has one of those warnings. Any
// other stderr text leaves a successful command's answer intact.
func warnsUnreadablePath(stderr string) bool {
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasSuffix(line, deniedPathSuffix) {
			return true
		}
		for _, prefix := range unreadablePathWarnings {
			if strings.HasPrefix(line, prefix) {
				return true
			}
		}
	}
	return false
}

// gitPipeDrainBound is how long a publish or validate Git command may keep
// waiting on pipes after cancellation or after Git itself has exited. A
// core.fsmonitor helper can inherit those pipes and outlive Git; WaitDelay
// closes them instead of blocking in Command.Output until the helper exits.
const gitPipeDrainBound = time.Second

func runGit(ctx context.Context, root string, args ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// os/exec reaps Git before this drain ends and then stops calling Cancel.
	// The anchor stays unreaped, so a cancellation in that window still
	// signals the group Git joined and cannot name a reused pid.
	anchor, err := startGitGroupAnchor()
	if err != nil {
		return nil, err
	}
	defer anchor.release()
	commandArgs := append([]string{"--no-replace-objects", "-C", root}, args...)
	command := exec.CommandContext(ctx, "git", commandArgs...)
	// Git's diagnostics and warnings are matched as text, so pin their language.
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: anchor.command.Process.Pid}
	command.Cancel = func() error { return anchor.signal() }
	command.WaitDelay = gitPipeDrainBound
	stop := context.AfterFunc(ctx, func() { _ = anchor.signal() })
	defer stop()
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	return finishGitCommand(ctx, command, output, stderr.String(), err, args)
}

// gitGroupAnchorEnv and gitGroupAnchorArg identify the re-executed leader used
// only when cat is not on PATH. Both must match: an inherited environment
// variable or a normal CLI argument is not this process.
const (
	gitGroupAnchorEnv = "ACR_PUBLISH_GIT_ANCHOR"
	gitGroupAnchorArg = "--agentic-context-registry-git-group-anchor"
)

func init() {
	if os.Getenv(gitGroupAnchorEnv) != "1" || len(os.Args) != 2 || os.Args[1] != gitGroupAnchorArg {
		return
	}
	// Hold the group open until the parent closes stdin.
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		os.Exit(1)
	}
	os.Exit(0)
}

// gitGroupAnchor is the leader of the process group for one Git command.
// Helpers that do not leave the group remain members after Git exits. release
// reaps the leader; signal refuses to run after that reap.
type gitGroupAnchor struct {
	command  *exec.Cmd
	writer   *os.File
	mu       sync.Mutex
	released bool
}

func startGitGroupAnchor() (*gitGroupAnchor, error) {
	// cat on PATH is the leader. A fixed path such as /bin/cat is absent on
	// some hosts that can still run acr. Re-executing this process for every
	// Git command is the leader only when cat cannot be resolved: that start
	// costs more than the pipe-drain bound under the race detector.
	var command *exec.Cmd
	if cat, err := exec.LookPath("cat"); err == nil {
		command = exec.Command(cat)
	} else {
		executable, err := os.Executable()
		if err != nil {
			return nil, err
		}
		command = exec.Command(executable, gitGroupAnchorArg)
		command.Env = []string{gitGroupAnchorEnv + "=1"}
	}
	reader, writer, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	null, err := os.Open(os.DevNull)
	if err != nil {
		reader.Close()
		writer.Close()
		return nil, err
	}
	command.Stdin = reader
	command.Stdout = null
	command.Stderr = null
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := command.Start(); err != nil {
		reader.Close()
		writer.Close()
		null.Close()
		return nil, err
	}
	reader.Close()
	null.Close()
	return &gitGroupAnchor{command: command, writer: writer}, nil
}

func (anchor *gitGroupAnchor) signal() error {
	anchor.mu.Lock()
	defer anchor.mu.Unlock()
	if anchor.released {
		return os.ErrProcessDone
	}
	return signalOwnedGitGroup(anchor.command.Process)
}

func (anchor *gitGroupAnchor) release() {
	anchor.mu.Lock()
	anchor.released = true
	writer := anchor.writer
	command := anchor.command
	anchor.mu.Unlock()
	writer.Close()
	// The anchor's status is not the Git result. Cancellation kills it on purpose.
	_ = command.Wait()
}

// finishGitCommand classifies one finished Git process. Cancellation that is
// already done wins, including when a helper closes the pipes after Git exits
// and Output returns the copied bytes with a nil error. A warning that Git
// could not read a path comes next, whatever the exit status. Go returns
// ErrWaitDelay only after a successful status, once the copy has every byte
// already written and a helper still holds the pipe, so that output is
// complete. A nonzero exit does not also report ErrWaitDelay, and nothing
// else distinguishes a truncated capture from an ordinary Git failure.
func finishGitCommand(ctx context.Context, command *exec.Cmd, output []byte, stderr string, err error, args []string) ([]byte, error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	succeeded := err == nil || errors.Is(err, exec.ErrWaitDelay) && command != nil && command.ProcessState != nil && command.ProcessState.Success()
	if succeeded {
		err = nil
	}
	diagnostic := strings.TrimSpace(stderr)
	failure := gitError{args: args, diagnostic: diagnostic, cause: err}
	var exit *exec.ExitError
	switch {
	case succeeded:
	case errors.As(err, &exit):
		failure.exitCode = exit.ExitCode()
	default:
		failure.exitCode = -1
	}
	// The warning makes the answer incomplete whatever the exit status, such
	// as check-ignore reporting "not ignored" after skipping a .gitignore.
	if warnsUnreadablePath(stderr) {
		return nil, &unreadablePathError{failure}
	}
	if succeeded {
		return output, nil
	}
	if failure.diagnostic == "" {
		failure.diagnostic = err.Error()
	}
	return nil, &failure
}

// signalOwnedGitGroup signals the process group whose leader is process.
// Setpgid makes that process the leader, so the group id is its pid.
// Kill(-1) would signal every process the caller may signal, so a missing or
// implausible pid is refused instead of being negated.
func signalOwnedGitGroup(process *os.Process) error {
	if process == nil || process.Pid <= 1 {
		return os.ErrInvalid
	}
	err := syscall.Kill(-process.Pid, syscall.SIGKILL)
	if errors.Is(err, syscall.ESRCH) {
		return os.ErrProcessDone
	}
	return err
}
