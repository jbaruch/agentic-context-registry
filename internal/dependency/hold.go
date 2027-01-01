package dependency

import (
	"fmt"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

// Hold is the reviewable rollback intent recorded on a latest declaration. A
// held dependency keeps requesting latest while ACR resolves Pin instead, and
// Rejected is the resume barrier no automatic reconcile may cross.
type Hold struct {
	Pin      string `yaml:"pin" json:"pin"`
	Rejected string `yaml:"rejected" json:"rejected"`
	Reason   string `yaml:"reason,omitempty" json:"reason,omitempty"`
}

// LockHold records the resolved identity of the rejected release. agents.yaml
// carries tag names only, so the lock is where a retag becomes detectable.
type LockHold struct {
	RejectedTag       string `yaml:"rejectedTag" json:"rejectedTag"`
	RejectedReleaseID int64  `yaml:"rejectedReleaseId,omitempty" json:"rejectedReleaseId,omitempty"`
	RejectedCommit    string `yaml:"rejectedCommit,omitempty" json:"rejectedCommit,omitempty"`
}

func validateHold(hold *Hold, requested string, scheme Scheme) error {
	if hold == nil {
		return nil
	}
	if requested != "latest" {
		return diagnostic.WithAdvice(fmt.Errorf("hold is only valid on a latest declaration, not %q", requested), "remove the hold to keep the exact requested version as a permanent pin")
	}
	if scheme == SchemeNPM && (!isNPMVersion(hold.Pin) || !isNPMVersion(hold.Rejected) || !tagStrictlyNewer(hold.Rejected, hold.Pin)) {
		return fmt.Errorf("npm hold.pin and hold.rejected must be exact stable versions and hold.pin must precede hold.rejected")
	}
	if scheme == SchemeTessl && (!packageref.TesslVersion.MatchString(hold.Pin) || !isStableTesslVersion(hold.Rejected) || !tagStrictlyNewer(hold.Rejected, hold.Pin)) {
		return fmt.Errorf("Tessl hold.pin must be an exact version that precedes the stable hold.rejected version")
	}
	if err := validateHeldReference("pin", hold.Pin); err != nil {
		return err
	}
	if err := validateHeldReference("rejected", hold.Rejected); err != nil {
		return err
	}
	if isCommitRequest(hold.Rejected) {
		// This fires while the state loads, so the recovery has to be an edit the
		// operator makes before any command can run.
		return diagnostic.WithAdvice(fmt.Errorf("hold.rejected must be a release tag, not a commit SHA"), fmt.Sprintf("edit %s so hold.rejected names the tag of the rejected release, then reinstall the declared dependencies", ProjectFilename))
	}
	if hold.Pin == hold.Rejected {
		return diagnostic.WithAdvice(fmt.Errorf("hold.pin and hold.rejected are both %q", hold.Pin), "a rollback must pin a different reference than the one it rejected")
	}
	if strings.TrimSpace(hold.Reason) != hold.Reason {
		return diagnostic.WithAdvice(fmt.Errorf("hold.reason must not begin or end with whitespace"), "trim the reason and retry")
	}
	return nil
}

func validateHeldReference(field, value string) error {
	if value == "latest" {
		return fmt.Errorf("hold.%s must name a fixed release tag or commit, not latest", field)
	}
	if err := validateRequested(value); err != nil {
		return fmt.Errorf("hold.%s: %w", field, err)
	}
	return nil
}

func validateLockHold(directory, source string, hold *Hold, lockHold *LockHold) error {
	if hold == nil {
		if lockHold != nil {
			return diagnostic.WithAdvice(fmt.Errorf("locked dependency %q records rejected release %q that %s does not declare", source, lockHold.RejectedTag, ProjectFilename), fmt.Sprintf("restore the hold in %s, or delete the lock entry and run `%s` to accept that release", ProjectFilename, cli.ProjectCommand(directory, "acr", "install")))
		}
		return nil
	}
	if lockHold == nil {
		return nil
	}
	// Every command that could repair these loads the same state first, so the
	// recovery has to be an edit the operator makes before running one.
	if lockHold.RejectedTag != hold.Rejected {
		return diagnostic.WithAdvice(fmt.Errorf("locked dependency %q records rejected release %q but %s rejects %q", source, lockHold.RejectedTag, ProjectFilename, hold.Rejected), fmt.Sprintf("delete this dependency's entry from %s and reinstall to rebuild it from the declared barrier, or edit %s so hold.rejected names %q", LockFilename, ProjectFilename, lockHold.RejectedTag))
	}
	if lockHold.RejectedCommit != "" && !fullCommitPattern.MatchString(lockHold.RejectedCommit) {
		return diagnostic.WithAdvice(fmt.Errorf("locked dependency %q has an invalid rejectedCommit", source), fmt.Sprintf("delete the rejectedCommit line from its hold in %s, or replace it with the full 40-character commit, then reinstall the declared dependencies", LockFilename))
	}
	return nil
}

func cloneHold(hold *Hold) *Hold {
	if hold == nil {
		return nil
	}
	copied := *hold
	return &copied
}

func cloneLockHold(hold *LockHold) *LockHold {
	if hold == nil {
		return nil
	}
	copied := *hold
	return &copied
}
