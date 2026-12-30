package realize

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

const maxTargetBytes = 32 << 20

// FileTooLargeError identifies a regular file that exceeds the bounded reader.
// Callers may discard oversized evidence without discarding other I/O errors.
type FileTooLargeError struct {
	Path string
}

func (err *FileTooLargeError) Error() string       { return err.message(false) }
func (err *FileTooLargeError) TextMessage() string { return err.message(true) }
func (err *FileTooLargeError) message(human bool) string {
	return diagnostic.Messagef(human, "target %q exceeds %d MiB\nreduce the file size and retry", err.Path, maxTargetBytes>>20)
}

type fileSnapshot struct {
	exists     bool
	content    []byte
	mode       os.FileMode
	hash       string
	generation fileGeneration
	security   string
}

// OpenProjectRoot binds realization to the checkout selected at entry.
func OpenProjectRoot(directory string) (*os.Root, error) {
	name, err := filepath.Abs(directory)
	if err != nil {
		return nil, WrapProjectAccessError("resolve project root", err)
	}
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, WrapProjectAccessError("open project directory for realization planning", err)
	}
	return root, nil
}

// VerifyProjectRoot checks that path-based project consumers still name the held directory.
func VerifyProjectRoot(root *os.Root) error {
	held, err := root.Stat(".")
	if err != nil {
		return WrapProjectAccessError("inspect selected project directory", err)
	}
	return verifyProjectBinding(root, held, "verify selected project directory", projectMoveGuidance)
}

// WrapProjectAccessError uses project-relative context and recovery guidance
// for an access failure after the command has located the project.
func WrapProjectAccessError(operation string, cause error) error {
	guidance := "restore directory access or verify --project, then retry"
	if errors.Is(cause, os.ErrNotExist) {
		guidance = "restore the missing path or verify --project, then retry"
	}
	return projectAccessError(operation, cause, guidance)
}

func projectAccessError(operation string, cause error, guidance string) error {
	return diagnostic.WithAdvice(fmt.Errorf("%s in project \".\": %w", operation, diagnostic.FilesystemCause(cause)), guidance)
}

// ReadStateFile reads a bounded regular file using the transaction's path and
// symlink checks. Applications use its bytes and existence as preparation
// preconditions before handing state back to the journal.
func ReadStateFile(projectDirectory, filename string) (StateFile, bool, error) {
	root, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return StateFile{}, false, WrapProjectAccessError("open project directory for transactional state", err)
	}
	defer root.Close()
	return ReadRootStateFile(root, filename)
}

// ReadRootStateFile reads state from an already opened, borrowed project root.
func ReadRootStateFile(root *os.Root, filename string) (StateFile, bool, error) {
	if err := ValidateParentDirectories(root, filename); err != nil {
		return StateFile{}, false, WrapProjectAccessError(fmt.Sprintf("inspect transactional state path %q", filename), err)
	}
	if info, err := rootTransactionInfo(root, filename); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o444 == 0 {
		return StateFile{}, false, WrapProjectAccessError(fmt.Sprintf("inspect transactional state path %q", filename), diagnostic.WithAdvice(fmt.Errorf("transactional state path %q has mode %03o", filename, info.Mode().Perm()), "deliberately restore readable permissions and retry realization"))
	}
	snapshot, err := snapshotFile(root, filename)
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			return StateFile{}, false, diagnostic.WithAdvice(fmt.Errorf("transactional state path %q is unreadable: %w", filename, diagnostic.FilesystemCause(err)), "deliberately restore readable permissions and retry realization")
		}
		return StateFile{}, false, WrapProjectAccessError(fmt.Sprintf("read transactional state path %q", filename), err)
	}
	return StateFile{
		Path: filename, Content: snapshot.content, Mode: uint32(snapshot.mode),
		BeforeExists: snapshot.exists, BeforeContent: append([]byte(nil), snapshot.content...), BeforeMode: uint32(snapshot.mode.Perm()),
	}, snapshot.exists, nil
}

// ValidateTargetLocation protects reserved state even when the filesystem
// accepts a different spelling or hardlink to it. It inspects metadata only;
// missing entries are allowed so planning can create ordinary targets.
func ValidateTargetLocation(root *os.Root, filename string) error {
	if err := ValidateTargetPath(filename); err != nil {
		return err
	}
	if err := ValidateParentDirectories(root, filename); err != nil {
		return err
	}
	return validateReservedLocations(root, filename, "agents.yaml", ".git", ".agents")
}

// ValidateProjectInstructionTarget protects the active source and its aliases.
func ValidateProjectInstructionTarget(root *os.Root, filename string) error {
	return validateReservedLocations(root, filename, ProjectInstructionsPath)
}

func validateReservedLocations(root *os.Root, filename string, reservedPaths ...string) error {
	for _, reserved := range reservedPaths {
		state, err := root.Lstat(reserved)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("inspect reserved project state %q: %w", reserved, err)
		}
		for current := filename; current != "."; current = path.Dir(current) {
			info, err := rootTransactionInfo(root, current)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				return fmt.Errorf("inspect target location %q: %w", current, err)
			}
			if sameTransactionFile(state, info) {
				return diagnostic.WithAdvice(fmt.Errorf("target %q aliases reserved project state %q", filename, reserved), "choose a target outside reserved project state")
			}
		}
	}
	return nil
}

func snapshotFile(root *os.Root, filename string) (fileSnapshot, error) {
	return snapshotFileLimit(root, filename, maxTargetBytes)
}

func snapshotFileLimit(root *os.Root, filename string, limit int) (fileSnapshot, error) {
	if err := ValidateParentDirectories(root, filename); err != nil {
		return fileSnapshot{}, err
	}
	info, err := rootTransactionInfo(root, filename)
	if errors.Is(err, os.ErrNotExist) {
		return fileSnapshot{}, nil
	}
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("inspect %s: %w", diagnostic.Token(filename), diagnostic.PathCause(err))
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fileSnapshot{}, fmt.Errorf("target %w", &NonRegularFileError{Path: filename, Directory: info.IsDir()})
	}
	file, err := openRegular(root, filename, os.O_RDONLY)
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("open %q: %w", filename, err)
	}
	defer file.Close()
	opened, err := transactionFileInfo(file)
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("inspect opened %q: %w", filename, err)
	}
	beforeRead, err := rootTransactionInfo(root, filename)
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("inspect %q after opening: %w", filename, err)
	}
	if beforeRead.Mode()&os.ModeSymlink != 0 || !beforeRead.Mode().IsRegular() || !sameTransactionFile(opened, beforeRead) {
		return fileSnapshot{}, diagnostic.WithAdvice(fmt.Errorf("target %q changed while being opened", filename), "keep it stable and retry")
	}
	content, err := io.ReadAll(io.LimitReader(file, int64(limit)+1))
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("read %q: %w", filename, err)
	}
	if len(content) > limit {
		if limit != maxTargetBytes {
			return fileSnapshot{}, fmt.Errorf("record %q exceeds %d bytes", filename, limit)
		}
		return fileSnapshot{}, &FileTooLargeError{Path: filename}
	}
	openedAfter, err := transactionFileInfo(file)
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("inspect opened %q after reading: %w", filename, err)
	}
	current, err := rootTransactionInfo(root, filename)
	if err != nil {
		return fileSnapshot{}, fmt.Errorf("inspect %q after reading: %w", filename, err)
	}
	generation := fileGenerationOf(current)
	if current.Mode()&os.ModeSymlink != 0 || !current.Mode().IsRegular() || !sameTransactionFile(openedAfter, current) ||
		fileGenerationOf(opened) != generation || fileGenerationOf(openedAfter) != generation ||
		opened.Size() != openedAfter.Size() || !opened.ModTime().Equal(openedAfter.ModTime()) || opened.Mode() != openedAfter.Mode() || openedAfter.Mode() != current.Mode() {
		return fileSnapshot{}, diagnostic.WithAdvice(fmt.Errorf("target %q changed while being read", filename), "keep it stable and retry")
	}
	security := transactionSecurity(current)
	if transactionSecurity(opened) != security || transactionSecurity(openedAfter) != security {
		return fileSnapshot{}, diagnostic.WithAdvice(fmt.Errorf("security metadata for %q changed while being read", filename), "keep it stable and retry")
	}
	return fileSnapshot{exists: true, content: content, mode: current.Mode().Perm(), hash: contentHash(content), generation: generation, security: security}, nil
}

// NativeDataMode maps ordinary non-executable output to Windows' writable
// data mode. It does not pretend Windows can represent executable intent.
func NativeDataMode(mode uint32) uint32 {
	if runtime.GOOS == "windows" && mode == 0o644 {
		return 0o666
	}
	return mode
}

// FileDrift identifies a missing or modified tracked output.
type FileDrift struct {
	Target  Target
	Missing bool
}

func (e *FileDrift) Error() string {
	if e.Missing {
		return fmt.Sprintf("realized file %q is missing", e.Target.Path)
	}
	return fmt.Sprintf("realized file %q differs from its recorded SHA-256", e.Target.Path)
}

// VerifyLedgerFiles checks all committed inventory entries using the same
// bounded, rooted snapshots as the planner. Git carries the owner executable
// bit, not the other permission bits.
func VerifyLedgerFiles(projectDirectory string, ledger Ledger) error {
	if err := ValidateLedger(ledger); err != nil {
		return err
	}
	root, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return WrapProjectAccessError("open project directory for verification", err)
	}
	defer root.Close()
	for _, target := range ledger.Targets {
		if target.Owner != OwnerCoordinator {
			if err := ValidateTargetLocation(root, target.Path); err != nil {
				return err
			}
		}
		snapshot, err := snapshotFile(root, target.Path)
		if err != nil {
			return err
		}
		switch {
		case !snapshot.exists:
			return &FileDrift{Target: target, Missing: true}
		case snapshot.hash != target.OutputHash:
			return &FileDrift{Target: target}
		case uint32(snapshot.mode)&0o100 != target.Mode&0o100:
			return fmt.Errorf("realized file %q differs from its recorded executable mode", target.Path)
		}
	}
	return nil
}

// Open the same regular file that supplied the verified before-state, with
// the access required by the platform's durability check.
func openMatchedFileForSync(root *os.Root, filename string, mode os.FileMode, generation fileGeneration, security string) (*os.File, error) {
	if err := ValidateParentDirectories(root, filename); err != nil {
		return nil, err
	}
	file, err := openRegular(root, filename, syncFileAccess)
	if err != nil {
		return nil, fmt.Errorf("open %q before syncing: %w", filename, err)
	}
	opened, err := transactionFileInfo(file)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("inspect opened %q before syncing: %w", filename, err), file.Close())
	}
	if !opened.Mode().IsRegular() || opened.Mode().Perm() != mode ||
		generation == (fileGeneration{}) || fileGenerationOf(opened) != generation || transactionSecurity(opened) != security {
		return nil, errors.Join(diagnostic.WithAdvice(fmt.Errorf("%q changed before syncing", filename), "keep it stable and retry"), file.Close())
	}
	return file, nil
}

// Sync only the regular file that supplied the verified bytes and mode.
func syncMatchedFile(root *os.Root, filename string, mode os.FileMode, generation fileGeneration, security string) (err error) {
	file, err := openMatchedFileForSync(root, filename, mode, generation, security)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if err := file.Sync(); err != nil {
		return fmt.Errorf("sync %q: %w", filename, err)
	}
	current, err := rootTransactionInfo(root, filename)
	if err != nil {
		return fmt.Errorf("inspect %q after syncing: %w", filename, err)
	}
	if !current.Mode().IsRegular() || current.Mode().Perm() != mode ||
		fileGenerationOf(current) != generation || transactionSecurity(current) != security {
		return diagnostic.WithAdvice(fmt.Errorf("%q changed during sync", filename), "keep it stable and retry")
	}
	return nil
}

// NonRegularFileError identifies a refused leaf and, when known, its symlink target.
type NonRegularFileError struct {
	Path      string
	Target    string
	Directory bool
}

func (err *NonRegularFileError) Error() string {
	if err.Directory {
		return fmt.Sprintf("%q is a directory (expected a regular file)", err.Path)
	}
	if err.Target != "" {
		return fmt.Sprintf("%q: refused symlink target %q", err.Path, err.Target)
	}
	return fmt.Sprintf("%q must be a regular file, not a symlink or special file", err.Path)
}

// BlockingPath identifies the entry to move, including a parent that blocks multiple files.
func BlockingPath(target string, err error) (string, string) {
	if leaf, ok := errors.AsType[*NonRegularFileError](err); ok {
		if leaf.Directory {
			return leaf.Path, "is a directory (expected a regular file)"
		}
		return leaf.Path, "symlink or special file"
	}
	if parent, ok := errors.AsType[*NonDirectoryParentError](err); ok {
		if parent.Path != target {
			return parent.Path, "expected a directory for " + target
		}
		return parent.Path, "expected a directory"
	}
	return "", ""
}

// NonDirectoryParentError identifies the ancestor obstructing a target.
type NonDirectoryParentError struct {
	Path string
}

func (err *NonDirectoryParentError) Error() string {
	return fmt.Sprintf("parent %q must be a directory, not a symlink or special file", err.Path)
}

// ValidateParentDirectories rejects a symlink or special file at any parent
// path component of filename within root, even one that stays inside root
// (os.Root follows in-root symlinks by design). It is exported so callers
// that need the same parent-component hardening outside the write boundary
// — such as internal/adapter's RootSnapshot — do not duplicate the logic.
func ValidateParentDirectories(root *os.Root, filename string) error {
	if err := validateNativePath(filename); err != nil {
		return err
	}
	directory := path.Dir(filename)
	if directory == "." {
		return nil
	}
	current := ""
	for _, component := range strings.Split(directory, "/") {
		if current == "" {
			current = component
		} else {
			current = path.Join(current, component)
		}
		info, err := rootTransactionInfo(root, current)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("inspect parent %s: %w", diagnostic.Token(current), diagnostic.PathCause(err))
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return &NonDirectoryParentError{Path: current}
		}
	}
	return nil
}

func contentHash(content []byte) string {
	digest := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(digest[:])
}

// ComparisonLedger builds compiler comparison metadata without changing the
// committed target inventory, ownership, exclusion policy or attribution. The
// second result is eligible evidence, including evidence for omitted agents
// whose current bytes need not match. Neither result grants new ownership.
// A committed byte/mode match always wins over a receipt match.
func ComparisonLedger(projectDirectory string, committed, applied Ledger) (Ledger, Ledger, error) {
	if len(applied.Targets) == 0 {
		return committed, canonicalLedger(applied), nil
	}
	root, err := os.OpenRoot(projectDirectory)
	if err != nil {
		return Ledger{}, Ledger{}, WrapProjectAccessError("open project directory for ledger comparison", err)
	}
	defer root.Close()
	return RootComparisonLedger(root, committed, applied)
}

// RootComparisonLedger compares the two ledgers against a borrowed checkout.
func RootComparisonLedger(root *os.Root, committed, applied Ledger) (Ledger, Ledger, error) {
	return rootComparisonLedger(root, committed, applied, nil)
}

// receiptPaths records the original receipt path for each substituted tuple.
func rootComparisonLedger(root *os.Root, committed, applied Ledger, receiptPaths map[string]string) (Ledger, Ledger, error) {
	if len(applied.Targets) == 0 {
		return committed, canonicalLedger(applied), nil
	}
	info := func(filename string) (os.FileInfo, error) {
		if err := ValidateParentDirectories(root, filename); err != nil {
			return nil, WrapProjectAccessError(fmt.Sprintf("inspect comparison target %q", filename), err)
		}
		value, err := rootTransactionInfo(root, filename)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		if err != nil {
			return nil, WrapProjectAccessError(fmt.Sprintf("inspect comparison target %q", filename), err)
		}
		return value, nil
	}
	committedInfo := make([]os.FileInfo, len(committed.Targets))
	var err error
	for i, target := range committed.Targets {
		committedInfo[i], err = info(target.Path)
		if err != nil {
			return Ledger{}, Ledger{}, err
		}
	}
	// Filesystem identity handles case aliases and hardlinks without assuming
	// anything about GOOS or core.ignorecase. Missing leaves cannot supply a
	// matching observed tuple; their normalized ledger paths still compare.
	same := func(a, b Target, ai, bi os.FileInfo) bool {
		return a.Path == b.Path || (ai != nil && bi != nil && sameTransactionFile(ai, bi))
	}
	appliedInfo := make([]os.FileInfo, len(applied.Targets))
	for i, target := range applied.Targets {
		appliedInfo[i], err = info(target.Path)
		if err != nil {
			return Ledger{}, Ledger{}, err
		}
		for j := 0; j < i; j++ {
			if same(target, applied.Targets[j], appliedInfo[i], appliedInfo[j]) {
				return Ledger{}, Ledger{}, fmt.Errorf("receipt targets %q and %q alias the same destination", target.Path, applied.Targets[j].Path)
			}
		}
	}
	view := Ledger{SchemaVersion: committed.SchemaVersion, Targets: append([]Target(nil), committed.Targets...)}
	eligible := Ledger{SchemaVersion: applied.SchemaVersion}
	for i, target := range committed.Targets {
		if target.Ownership != OwnershipGenerated {
			continue
		}
		for j, evidence := range applied.Targets {
			if evidence.Ownership != OwnershipGenerated || !same(target, evidence, committedInfo[i], appliedInfo[j]) || !sameArtifactIdentity(target, evidence) {
				continue
			}
			// Shared ownership wins even if its spelling differs from the
			// generated target or evidence. Ambiguous ownership grants nothing.
			ambiguous := false
			for k, other := range committed.Targets {
				if k != i && same(other, evidence, committedInfo[k], appliedInfo[j]) {
					ambiguous = true
					break
				}
			}
			if ambiguous {
				continue
			}
			// Retain only comparison data on top of committed metadata.
			comparison := target
			comparison.OutputHash, comparison.Mode = evidence.OutputHash, evidence.Mode
			comparison.Entries = append([]Entry(nil), target.Entries...)
			for k, entry := range comparison.Entries {
				for _, prior := range evidence.Entries {
					if entryIdentity(entry) == entryIdentity(prior) {
						comparison.Entries[k].ManagedHash = prior.ManagedHash
					}
				}
			}
			observed, err := snapshotFile(root, target.Path)
			if err != nil {
				return Ledger{}, Ledger{}, WrapProjectAccessError(fmt.Sprintf("read comparison target %q", target.Path), err)
			}
			matches := func(candidate Target) bool {
				return observed.exists && observed.hash == candidate.OutputHash && uint32(observed.mode.Perm()) == candidate.Mode
			}
			if !matches(target) && matches(comparison) {
				view.Targets[i] = comparison
				if receiptPaths != nil {
					receiptPaths[target.Path] = evidence.Path
				}
			}
			evidence.Path = target.Path
			eligible.Targets = append(eligible.Targets, evidence)
			break
		}
	}
	return view, canonicalLedger(eligible), nil
}

// Hashes and adapterVersion describe a realization, not logical identity.
func entryIdentity(entry Entry) [5]string {
	return [5]string{entry.Source, entry.ArtifactID, string(entry.ArtifactKind), entry.SourcePath, entry.Adapter}
}

func sameArtifactIdentity(committed, evidence Target) bool {
	if committed.Owner != evidence.Owner || len(committed.Entries) != len(evidence.Entries) {
		return false
	}
	identities := make(map[[5]string]bool, len(committed.Entries))
	for _, entry := range committed.Entries {
		identities[entryIdentity(entry)] = true
	}
	for _, entry := range evidence.Entries {
		if !identities[entryIdentity(entry)] {
			return false
		}
	}
	return true
}
