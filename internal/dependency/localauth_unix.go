//go:build !windows

package dependency

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

func changeLocalAuthorizationWith(project, source string, next *localAuthorization, operation func() error, write func(*localAuthorizationDirectory, string, []byte) error) (err error) {
	authFailure, completed := true, false
	defer func() {
		if err == nil {
			return
		}
		if completed {
			err = diagnostic.WithAdvice(fmt.Errorf("project operation and authorization completed, but coordination cleanup failed: %w", err), "inspect current state before retrying")
		}
		var local *LocalSourceError
		if authFailure && !errors.As(err, &local) {
			err = &LocalSourceError{Code: cli.CodeLocalAuthorizationUnwritable, Err: err}
		}
	}()

	filename, identity, err := localAuthorizationPath(project, source)
	if err != nil {
		return &LocalSourceError{Code: cli.CodeLocalAuthorizationUnwritable, Err: err}
	}
	if next == nil {
		if _, readErr := os.Lstat(filename); errors.Is(readErr, os.ErrNotExist) {
			parent := filepath.Dir(filename)
			if _, parentErr := os.Lstat(parent); errors.Is(parentErr, os.ErrNotExist) {
				// Offline removal must not create a store just to acquire a lock.
				// A writer can create it while the project operation runs. Preserve
				// that writer's record, but never report successful revocation.
				authFailure = false
				if err := operation(); err != nil {
					return err
				}
				if _, inspectErr := os.Lstat(parent); !errors.Is(inspectErr, os.ErrNotExist) {
					return &LocalSourceError{Code: cli.CodeLocalAuthorizationUnwritable, Err: errors.Join(
						diagnostic.WithAdvice(diagnostic.WithAdvice(errors.New("project operation completed but authorization directory appeared concurrently or could not be checked"), "retained concurrent authorization"), "inspect project and ACR_STATE_HOME before retrying"), inspectErr)}
				}
				return nil
			} else if parentErr != nil {
				return parentErr
			}
			// An existing parent can coordinate ordinary writers even when the
			// record is missing. Lock below, then re-read before staging removal.
		} else if readErr != nil {
			return &LocalSourceError{Code: cli.CodeLocalAuthorizationUnwritable, Err: readErr}
		}
	} else if withinDirectory(next.SourceRoot, filename) {
		return &LocalSourceError{Code: cli.CodeLocalAuthorizationUnwritable, Err: errors.New("ACR_STATE_HOME must be outside the local source tree")}
	}
	directory, err := openAuthorizationDirectory(filename, next != nil)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, directory.Close()) }()
	name := filepath.Base(filename)
	if err := directory.verify(); err != nil {
		return err
	}
	lock, err := directory.root().OpenFile(name+".lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, lock.Close()) }()
	opened, err := lock.Stat()
	if err != nil {
		return err
	}
	current, err := directory.root().Lstat(name + ".lock")
	if err != nil {
		return err
	}
	if !current.Mode().IsRegular() || !os.SameFile(opened, current) || current.Mode().Perm() != 0o600 {
		return diagnostic.WithAdvice(errors.New("local authorization lock is unsafe"), "repair ACR_STATE_HOME")
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("%w: %w", diagnostic.WithAdvice(errors.New("local authorization is busy"), "retry"), err)
	}
	defer func() { err = errors.Join(err, syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)) }()
	before, err := directory.read(name)
	absent := errors.Is(err, os.ErrNotExist)
	if err != nil && !absent {
		return &LocalSourceError{Code: cli.CodeLocalAuthorizationUnwritable, Err: err}
	}
	if !absent {
		info, err := directory.root().Lstat(name)
		if err != nil {
			return err
		}
		directory.record = &authorizationRecord{info: info, data: before}
	}
	pending := localAuthorization{SchemaVersion: 1, Project: identity, Source: source, Pending: true}
	if next != nil {
		pending = *next
		pending.Project = identity
		pending.Source = source
		pending.SourceRoot = localDigest("acr-local-source-v1\x00" + next.SourceRoot)
		pending.Pending = true
	}
	staged, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if err := write(directory, name, staged); err != nil {
		return &LocalSourceError{Code: cli.CodeLocalAuthorizationUnwritable, Err: err}
	}
	pendingInfo, err := directory.root().Lstat(name)
	if err != nil {
		return err
	}
	pendingOwnership := func() error {
		info, err := directory.root().Lstat(name)
		if err != nil {
			return err
		}
		if !os.SameFile(pendingInfo, info) {
			return errors.New("pending authorization file was replaced concurrently")
		}
		return nil
	}
	// A pending record grants no access, even if the process exits during the
	// project write. Failure restores only this operation's own pending bytes.
	restore := func(cause error) error {
		live, readErr := directory.read(name)
		ownershipErr := pendingOwnership()
		if readErr != nil || !bytes.Equal(live, staged) || ownershipErr != nil {
			return errors.Join(cause, readErr, ownershipErr, diagnostic.WithAdvice(diagnostic.WithAdvice(errors.New("authorization changed concurrently"), "retained current record"), "inspect ACR_STATE_HOME and rerun explicit install"))
		}
		var restoreErr error
		if absent {
			restoreErr = directory.remove(name)
		} else {
			restoreErr = write(directory, name, before)
		}
		if restoreErr != nil {
			return errors.Join(cause, diagnostic.WithAdvice(diagnostic.WithAdvice(fmt.Errorf("restore authorization failed: %w", restoreErr), "pending record grants no new access"), "rerun explicit install"))
		}
		return cause
	}
	if err := directory.checkRecord(name); err != nil {
		return restore(err)
	}
	if err := operation(); err != nil {
		authFailure = false
		return restore(err)
	}
	live, err := directory.read(name)
	ownershipErr := pendingOwnership()
	if err != nil || !bytes.Equal(live, staged) || ownershipErr != nil {
		return errors.Join(err, ownershipErr, diagnostic.WithAdvice(diagnostic.WithAdvice(errors.New("project operation completed but authorization changed concurrently"), "kept concurrent record"), "inspect state before retrying"))
	}
	if next == nil {
		err = directory.remove(name)
	} else {
		pending.Pending = false
		var data []byte
		data, err = json.Marshal(pending)
		if err == nil {
			err = write(directory, name, data)
		}
	}
	if err != nil {
		return restore(&LocalSourceError{Code: cli.CodeLocalAuthorizationUnwritable, Err: diagnostic.WithAdvice(diagnostic.WithAdvice(fmt.Errorf("project operation completed but authorization could not be finalized: %w", err), "project state may have changed"), "inspect it and rerun explicit install")})
	}
	completed = true
	return nil
}
