package dependency

import (
	"errors"
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"os"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"go.yaml.in/yaml/v4"
)

// AuthorizeLocalRecovery checks both independently readable state documents
// and verified journal before-images. Cross-file validation cannot precede
// this check: interruption can leave two individually valid but mismatched
// local paths. A readable nonlocal after-state can also conceal a local
// before-state that recovery would restore.
func AuthorizeLocalRecovery(project string) error {
	return authorizeLocalRecovery(project, false)
}

// AuthorizePendingLocalRecovery checks local authorization only when a pending
// project journal can restore state. Journal-free migration and removal retain
// their ordinary rules, including removal of an unavailable local source.
// Call before staging this operation's own pending authorization grant.
func AuthorizePendingLocalRecovery(project string) error {
	return authorizeLocalRecovery(project, true)
}

// Implicit dependency writes need this gate when they can recover a journal.
// Without a journal, their ordinary resolution gates apply; in particular an
// explicit GitHub replacement can remove an unavailable, unauthorized local row.
func authorizeLocalRecovery(project string, pendingOnly bool) (err error) {
	root, err := os.OpenRoot(project)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			if pendingOnly {
				return nil
			}
			return realize.WrapProjectAccessError("open project directory for local recovery authorization", err)
		}
		return realize.WrapProjectAccessError("inspect project transactions before recovery", err)
	}
	defer func() { err = errors.Join(err, root.Close()) }()
	return authorizeRootRecovery(root, pendingOnly)
}

// AuthorizeRootRecovery checks live and recoverable local rows in the same checkout.
func AuthorizeRootRecovery(root *os.Root) error {
	return authorizeRootRecovery(root, false)
}

// AuthorizePendingRootRecovery checks pending recovery against an already opened checkout.
func AuthorizePendingRootRecovery(root *os.Root) error {
	return authorizeRootRecovery(root, true)
}

func authorizeRootRecovery(root *os.Root, pendingOnly bool) (err error) {
	// Machine-local grants use the project's canonical name. Check the
	// binding after reading them and before the caller can act on the result.
	defer func() {
		if bindingErr := realize.VerifyProjectRoot(root); bindingErr != nil {
			err = bindingErr
		}
	}()
	before, committed, err := realize.RootRecoveryBeforeImages(root, ProjectFilename, LockFilename)
	if err != nil {
		return err
	}
	if pendingOnly && before == nil {
		return nil
	}
	project := root.Name()
	if _, err := validateStateDirectory(root); err != nil {
		return err
	}
	for _, name := range []string{ProjectFilename, LockFilename} {
		restored, hasBefore := before[name]
		// Check recovered local requirements even when the live file is malformed.
		if hasBefore {
			if err := authorizeRecoveryDocument(project, name, restored); err != nil {
				return err
			}
		}
		contents, _, readErr := readRegularFile(root, name)
		if errors.Is(readErr, os.ErrNotExist) {
			continue
		}
		if readErr != nil {
			return readErr
		}
		declarations, decodeErr := recoveryLocalDeclarations(contents)
		if decodeErr != nil {
			if hasBefore {
				// The checked journal proves these live bytes are an owned before/after
				// image and replaces them. The decoded before-image governs recovery.
				// This preserves nonlocal recovery of a malformed written after-image.
				continue
			}
			if name == LockFilename {
				if conflict := committed.CommittedLockDecodeConflict(contents, decodeErr); conflict != nil {
					return conflict
				}
			} else {
				decodeErr = &ProjectDecodeError{contents: contents, err: decodeErr}
			}
			return diagnostic.WithAdvice(fmt.Errorf("inspect %s before recovery: %w", name, decodeErr), "for a local plugin run `"+cli.ProjectCommand(project, "acr", "install", "file:PATH")+"` to authorize and repair explicitly")
		}
		if err := authorizeRecoveryDeclarations(project, declarations); err != nil {
			return err
		}
	}
	return nil
}

func authorizeRecoveryDocument(project, filename string, contents []byte) error {
	declarations, err := recoveryLocalDeclarations(contents)
	if err != nil {
		return diagnostic.WithAdvice(fmt.Errorf("inspect recovered %s: %w", filename, err), "repair explicitly before realization")
	}
	return authorizeRecoveryDeclarations(project, declarations)
}

func recoveryLocalDeclarations(contents []byte) ([]Declaration, error) {
	var document struct {
		Dependencies []struct {
			Source    string         `yaml:"source"`
			Requested string         `yaml:"requested"`
			Kind      ResolutionKind `yaml:"kind"`
			Path      string         `yaml:"path"`
		} `yaml:"dependencies"`
	}
	if err := yaml.Unmarshal(contents, &document); err != nil {
		return nil, err
	}
	var declarations []Declaration
	for _, row := range document.Dependencies {
		if row.Requested == RequestedLocal || row.Kind == ResolutionLocal || row.Path != "" {
			declarations = append(declarations, Declaration{Source: row.Source, Requested: RequestedLocal, Path: row.Path})
		}
	}
	return declarations, nil
}

func authorizeRecoveryDeclarations(project string, declarations []Declaration) error {
	for _, declaration := range declarations {
		if err := validateLocalPath(RequestedLocal, declaration.Path); err != nil {
			return localError(project, cli.CodeLocalSourceUnauthorized, declaration, err)
		}
		if _, err := authorizeLocal(project, declaration); err != nil {
			return err
		}
	}
	return nil
}
