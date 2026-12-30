package realize

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const (
	gitDiscoverOperation   = "discover Git worktree metadata with git rev-parse --show-toplevel"
	gitVerifyOperation     = "verify Git worktree metadata"
	gitIndexOperation      = "inspect tracked realization targets with git ls-files"
	gitAliasIndexOperation = "inspect tracked receipt spellings with git ls-files"
)

type gitComponent string

const (
	gitWorktree     gitComponent = "worktree layout"
	gitMarker       gitComponent = ".git"
	gitPrivateDir   gitComponent = "private Git directory"
	gitCommonDir    gitComponent = "common Git directory"
	gitCommonMarker gitComponent = "commondir"
	gitExclude      gitComponent = "info/exclude"
	gitIndex        gitComponent = "index"
	gitFence        gitComponent = "Git recovery record"
	gitRegistration gitComponent = "linked-worktree registration"
)

type gitMetadataReason string

const (
	gitDenied       gitMetadataReason = "permission denied"
	gitMissing      gitMetadataReason = "metadata is missing"
	gitInvalid      gitMetadataReason = "metadata is invalid"
	gitChanged      gitMetadataReason = "metadata changed during inspection"
	gitStale        gitMetadataReason = "registration no longer points to the same checkout"
	gitBare         gitMetadataReason = "selected directory is outside the working tree"
	gitNoWorktree   gitMetadataReason = "no Git worktree found"
	gitEnterProject gitMetadataReason = "could not enter the selected project directory"
	gitNoCommand    gitMetadataReason = "Git is not available on PATH"
	gitCanceled     gitMetadataReason = "context canceled"
	gitDeadline     gitMetadataReason = "context deadline exceeded"
	gitPipeStall    gitMetadataReason = "Git output pipes did not close"
	gitUnknown      gitMetadataReason = "could not verify metadata"
)

// GitMetadataError renders only Git inspection context and classified causes.
// The native error remains available for programmatic inspection, not display.
type GitMetadataError struct {
	operation string
	component gitComponent
	reason    gitMetadataReason
	cause     error
}

func (err *GitMetadataError) Unwrap() error { return err.cause }

func (err *GitMetadataError) Error() string       { return err.message(false) }
func (err *GitMetadataError) TextMessage() string { return err.message(true) }
func (err *GitMetadataError) message(human bool) string {
	action := "repair the worktree metadata and retry"
	switch err.reason {
	case gitNoWorktree, gitBare:
		return "This directory is outside a Git worktree. Run this command in a Git checkout."
	case gitDenied:
		action = "restore read and directory search permissions for the Git metadata and retry"
	case gitMissing:
		action = "restore the missing Git metadata or repair the worktree metadata and retry"
	case gitInvalid:
		if err.component == gitMarker {
			action = "check .git and the commondir file if this is a linked worktree, then repair the worktree metadata and retry"
		}
	case gitChanged:
		action = "restore the original Git metadata or repair the worktree metadata, keep it stable, and retry"
	case gitEnterProject:
		action = "restore directory access or verify --project, then retry"
	case gitNoCommand:
		action = "install Git or make it available on PATH and retry"
	case gitCanceled, gitDeadline, gitPipeStall:
		action = "check for blocked Git inspection reads in this worktree and retry"
	case gitStale:
		action = "preserve any journal and recovery record and return the same checkout to its original location before retrying. Repair the Git registration only if you can verify it points to the same checkout and metadata"
	case gitUnknown:
		if err.operation == gitDiscoverOperation && err.component == gitCommonMarker {
			action = "check that the linked worktree's commondir is readable, nonempty, and points to the correct common Git directory, then repair or restore the metadata before retrying"
		} else if err.component == gitIndex {
			action = "verify the Git worktree and inspect the index before retrying"
		} else if err.component == gitFence {
			action = "preserve the recovery record and restore access to the original record before retrying"
		} else {
			action = "verify the Git worktree and repair the worktree metadata before retrying"
		}
	}
	detail := string(err.reason)
	var exitErr *exec.ExitError
	if errors.As(err.cause, &exitErr) && exitErr.ExitCode() >= 0 {
		detail += fmt.Sprintf(" (exit status %d)", exitErr.ExitCode())
	}
	return diagnostic.Messagef(human, "%s (%s): %s\n%s", err.operation, err.component, detail, action)
}

func gitMetadata(operation string, component gitComponent, reason gitMetadataReason, cause error) *GitMetadataError {
	if reason == "" {
		component, reason, cause = classifyGitMetadata(component, cause)
	}
	return &GitMetadataError{operation: operation, component: component, reason: reason, cause: cause}
}

func classifyGitMetadata(component gitComponent, cause error) (gitComponent, gitMetadataReason, error) {
	switch {
	case errors.Is(cause, context.Canceled):
		return component, gitCanceled, cause
	case errors.Is(cause, context.DeadlineExceeded):
		return component, gitDeadline, cause
	case errors.Is(cause, exec.ErrWaitDelay):
		return component, gitPipeStall, cause
	case errors.Is(cause, exec.ErrNotFound):
		return component, gitNoCommand, cause
	case errors.Is(cause, os.ErrPermission):
		return component, gitDenied, cause
	case errors.Is(cause, os.ErrNotExist), errors.Is(cause, syscall.ENOTDIR):
		return component, gitMissing, cause
	}
	var exitErr *exec.ExitError
	if !errors.As(cause, &exitErr) || exitErr.ExitCode() != 128 {
		return component, gitUnknown, cause
	}
	line, _, _ := bytes.Cut(exitErr.Stderr, []byte{'\n'})
	message := string(line)
	switch {
	case strings.HasPrefix(message, "fatal: cannot change to "):
		return component, gitEnterProject, cause
	case strings.HasPrefix(message, "fatal: this operation must be run in a work tree"):
		return component, gitBare, cause
	case strings.HasPrefix(message, "fatal: not a git repository (or any "):
		return component, gitNoWorktree, cause
	case strings.HasPrefix(message, "fatal: invalid gitfile format: "),
		strings.HasPrefix(message, "fatal: gitfile does not point to a valid repository: "):
		return gitMarker, gitInvalid, cause
	case strings.HasPrefix(message, "fatal: not a git repository: "):
		return component, gitInvalid, cause
	case strings.HasPrefix(message, "fatal: failed to read "),
		strings.HasPrefix(message, "fatal: failed to open "),
		strings.HasPrefix(message, "fatal: error opening "):
		if strings.Contains(message, "/commondir") {
			component = gitCommonMarker
		} else if strings.Contains(message, "/.git") && component == gitWorktree {
			component = gitMarker
		}
		if strings.HasSuffix(message, ": Permission denied") {
			return component, gitDenied, errors.Join(cause, os.ErrPermission)
		}
		if strings.HasSuffix(message, ": No such file or directory") {
			return component, gitMissing, errors.Join(cause, os.ErrNotExist)
		}
	}
	return component, gitUnknown, cause
}
