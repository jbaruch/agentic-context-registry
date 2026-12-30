// Package adapter defines the versioned boundary between native agent
// renderers and the transactional realization engine. An adapter inspects
// resolved packages and the project tree and renders data-only Output
// values; it never writes files and never constructs realize.Intent
// directly. compileOutputs is the sole trusted bridge from adapter output to
// realize.Intent.
package adapter

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// BoundaryVersion is the exact adapter/coordinator API and semantic contract
// an adapter implementation was built against.
type BoundaryVersion uint32

// CurrentBoundaryVersion is the boundary this package implements. A signature
// or semantic compatibility break to this package increments it; an
// adapter's own output changes bump Descriptor.Version instead.
const CurrentBoundaryVersion BoundaryVersion = 1

// Descriptor identifies one adapter implementation and its contract version.
type Descriptor struct {
	ID       string
	Version  string
	Boundary BoundaryVersion
}

// ArtifactKind is the manifest-neutral artifact class an adapter may support.
type ArtifactKind string

const (
	ArtifactRule   ArtifactKind = "rule"
	ArtifactSkill  ArtifactKind = "skill"
	ArtifactScript ArtifactKind = "script"
	ArtifactHook   ArtifactKind = "hook"
)

// ObservedFile is one file read from the project tree.
type ObservedFile struct {
	Path    string
	Content []byte
	Mode    fs.FileMode
	Hash    string
}

// Snapshot is read-only access to the project tree an adapter inspects. A
// missing file is reported as an error satisfying errors.Is(err,
// fs.ErrNotExist).
type Snapshot interface {
	ReadFile(path string) (ObservedFile, error)
}

// FileTooLargeError is returned by ReadFile when the file exceeds maxSnapshotBytes.
type FileTooLargeError struct {
	Path string
}

func (err *FileTooLargeError) Error() string       { return err.message(false) }
func (err *FileTooLargeError) TextMessage() string { return err.message(true) }
func (err *FileTooLargeError) message(human bool) string {
	return diagnostic.Messagef(human, "%q exceeds %d MiB\nreduce the file size and retry", err.Path, maxSnapshotBytes>>20)
}

// NonRegularFileError reports a non-regular snapshot leaf or a refused symlink.
// Target is set when the leaf is a symlink and names its canonical target
// when known, otherwise its literal target, including one missing, outside, or
// not a regular file. ReadFile itself leaves Target empty; instruction-root
// and detection inspection fill it before refusing a symlink. A refused chain
// also wraps the reason — the target is missing, it escapes the project, it
// is not a regular file, or the chain takes too many hops — so the message
// says why.
type NonRegularFileError struct {
	Path   string
	Target string
}

func (err *NonRegularFileError) Error() string {
	if err.Target != "" {
		return fmt.Sprintf("%q: refused symlink target %q", err.Path, err.Target)
	}
	return fmt.Sprintf("%q must be a regular file, not a symlink or special file", err.Path)
}

// ObservedEntry is one direct child returned by a snapshot that supports
// directory inspection. Path always uses project-relative POSIX syntax.
type ObservedEntry struct {
	Path string
	Mode fs.FileMode
}

// DirectorySnapshot is the optional directory-inspection extension used for
// native layout detection and validation. Snapshot remains source-compatible
// with read-only test doubles that only model individual files.
type DirectorySnapshot interface {
	Snapshot
	ReadDir(path string) ([]ObservedEntry, error)
}

// EntrySnapshot optionally checks whether a path exists, including symlink
// leaves, without reading its contents.
type EntrySnapshot interface {
	Snapshot
	EntryExists(path string) (bool, error)
}

// LinkSnapshot is the confined extension used when a caller must inventory a
// link itself without following it.
type LinkSnapshot interface {
	Snapshot
	ReadLink(path string) (string, error)
}

// Package is one resolved dependency's manifest plus its declared file tree.
type Package struct {
	// GrokSkillAliases maps equivalent declared IDs to their shared Grok directory.
	GrokSkillAliases map[string]string
	Source           string
	Root             fs.FS
	Manifest         manifest.Manifest
}

// DetectRequest is the input to Adapter.Detect.
type DetectRequest struct {
	Project Snapshot
}

// Detection reports whether an adapter's agent is already in use in a
// project. Absence of evidence is not an error.
type Detection struct {
	Detected bool
	Evidence []string
}

// OwnerRef identifies the manifest artifact and event responsible for one
// plan item, output, or ledger entry.
type OwnerRef struct {
	Source     string
	ArtifactID string
	SourcePath string
	Kind       ArtifactKind
	Event      manifest.HookEvent
}

// PlanItem is one native target an adapter intends to render, without its
// final bytes.
type PlanItem struct {
	Owner  OwnerRef
	Target string
	Kind   OutputKind
	Mode   fs.FileMode
}

// NativePlan is the deterministic target map an adapter proposes before
// Render, used for dry-run and check summaries.
type NativePlan struct {
	Adapter Descriptor
	Items   []PlanItem
}

// PlanRequest is the input to Adapter.Plan.
type PlanRequest struct {
	Project  Snapshot
	Packages []Package
	Previous realize.Ledger
}

// RenderRequest is the input to Adapter.Render.
type RenderRequest struct {
	Packages []Package
	Plan     NativePlan
}

// CandidateFile is one compiled, pre-write native file an adapter validates
// before its intents reach realize.Engine.
type CandidateFile struct {
	Path      string
	Content   []byte
	Mode      fs.FileMode
	Ownership realize.Ownership
}

// ValidateRequest is the input to Adapter.Validate.
type ValidateRequest struct {
	Project  Snapshot
	Packages []Package
	Plan     NativePlan
	Files    []CandidateFile
	// Previous is the invocation-scoped ownership ledger, as in PlanRequest.
	Previous realize.Ledger
}

// Adapter renders one native agent's configuration from resolved packages.
// It may inspect the project snapshot but never writes files and never
// returns a realize.Intent directly; compileOutputs is the only bridge.
type Adapter interface {
	Descriptor() Descriptor
	Detect(ctx context.Context, request DetectRequest) (Detection, error)
	SupportedArtifacts() []ArtifactKind
	SupportedEvents() []manifest.HookEvent
	Plan(ctx context.Context, request PlanRequest) (NativePlan, error)
	Render(ctx context.Context, request RenderRequest) ([]Output, error)
	Validate(ctx context.Context, request ValidateRequest) error
}

// FSSnapshot is a read-only Snapshot backed by an fs.FS. It is test-only
// scaffolding, not safe for a real project tree: fs.FS implementations such
// as os.DirFS are permitted to follow a symlink outside their root, so a
// project symlink can make ReadFile return bytes from outside the project.
// Production code must use RootSnapshot instead, which is confined the same
// way internal/realize's own write boundary is.
type FSSnapshot struct {
	fsys fs.FS
}

// NewFSSnapshot returns a test-only Snapshot reading files from fsys.
func NewFSSnapshot(fsys fs.FS) FSSnapshot {
	return FSSnapshot{fsys: fsys}
}

// ReadFile implements Snapshot.
func (snapshot FSSnapshot) ReadFile(path string) (ObservedFile, error) {
	content, err := fs.ReadFile(snapshot.fsys, path)
	if err != nil {
		return ObservedFile{}, diagnostic.OpaqueError(err)
	}
	info, err := fs.Stat(snapshot.fsys, path)
	if err != nil {
		return ObservedFile{}, diagnostic.OpaqueError(err)
	}
	return ObservedFile{Path: path, Content: content, Mode: info.Mode(), Hash: hashContent(content)}, nil
}

// EntryExists implements EntrySnapshot.
func (snapshot FSSnapshot) EntryExists(filename string) (bool, error) {
	_, err := fs.Lstat(snapshot.fsys, filename)
	return entryExists(err)
}

// ReadDir implements DirectorySnapshot.
func (snapshot FSSnapshot) ReadDir(directory string) ([]ObservedEntry, error) {
	entries, err := fs.ReadDir(snapshot.fsys, directory)
	if err != nil {
		return nil, diagnostic.OpaqueError(err)
	}
	result := make([]ObservedEntry, 0, len(entries))
	for _, entry := range entries {
		mode, err := directoryEntryMode(entry)
		if err != nil {
			return nil, err
		}
		result = append(result, ObservedEntry{Path: path.Join(directory, entry.Name()), Mode: mode})
	}
	return result, nil
}

func directoryEntryMode(entry fs.DirEntry) (fs.FileMode, error) {
	info, err := entry.Info()
	if err != nil {
		return 0, diagnostic.OpaqueError(err)
	}
	return info.Mode() | entry.Type(), nil
}

// maxSnapshotBytes bounds one RootSnapshot read, matching
// internal/realize's own per-target size limit.
const maxSnapshotBytes = 32 << 20

// RootSnapshot is the production-safe, read-only Snapshot: it is backed by
// os.OpenRoot, so no path component and no symlink it follows can resolve
// outside the project directory, matching the confinement
// internal/realize's write boundary already relies on. It rejects symlinks
// and special files at the leaf, rejects symlinks in parent path components,
// and caps the content returned by ReadFile.
type RootSnapshot struct {
	removedHosts []string
	root         *os.Root
	agents       []string
}

// NewRootSnapshot opens dir as a root-confined project Snapshot. The caller
// must Close it when done.
func NewRootSnapshot(dir string) (*RootSnapshot, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, realize.WrapProjectAccessError("resolve project root", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, realize.WrapProjectAccessError("open project root for instruction scanning", err)
	}
	return &RootSnapshot{root: root}, nil
}

// SnapshotFromRoot borrows the invocation's directory for confined snapshot reads.
func SnapshotFromRoot(root *os.Root, agents ...string) Snapshot {
	return &RootSnapshot{root: root, agents: agents}
}

// SnapshotAfterMigration previews the working tree after init's instructed
// removal of tracked hosts. The coordinator receives their migrated source.
func SnapshotAfterMigration(root *os.Root, hosts []string) Snapshot {
	return &RootSnapshot{root: root, removedHosts: hosts}
}

// RootPath returns the absolute project directory for resolving native includes.
// Reads still go through the confined snapshot methods using relative paths.
func (snapshot *RootSnapshot) RootPath() string {
	return snapshot.root.Name()
}

// Close releases the underlying root directory handle.
func (snapshot *RootSnapshot) Close() error {
	return diagnostic.OpaqueError(snapshot.root.Close())
}

// ReadFile implements Snapshot. It mirrors internal/realize's own
// snapshotFile hardening: every parent path component is rejected if it is
// a symlink or special file — including one that stays inside root, since
// os.Root follows those by design — and the opened file is bound to the
// pre/post Lstat with os.SameFile so a concurrent replacement is detected
// rather than silently read past.
func (snapshot *RootSnapshot) ReadFile(path string) (ObservedFile, error) {
	if slices.Contains(snapshot.removedHosts, path) {
		return ObservedFile{}, fs.ErrNotExist
	}
	return snapshot.readFile(path, openRegularFile)
}

// EntryExists implements EntrySnapshot without following a symlink leaf.
func (snapshot *RootSnapshot) EntryExists(filename string) (bool, error) {
	if slices.Contains(snapshot.removedHosts, filename) {
		return false, nil
	}
	if err := realize.ValidateParentDirectories(snapshot.root, filename); err != nil {
		return false, err
	}
	_, err := snapshot.root.Lstat(filename)
	return entryExists(err)
}

func entryExists(err error) (bool, error) {
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, diagnostic.OpaqueError(err)
}

// ReadLink returns a leaf symlink target without following it.
func (snapshot *RootSnapshot) ReadLink(filename string) (string, error) {
	if err := realize.ValidateParentDirectories(snapshot.root, filename); err != nil {
		return "", err
	}
	info, err := snapshot.root.Lstat(filename)
	if err != nil {
		return "", diagnostic.OpaqueError(err)
	}
	if info.Mode()&fs.ModeSymlink == 0 {
		return "", fmt.Errorf("%q is not a symbolic link", filename)
	}
	target, err := snapshot.root.Readlink(filename)
	return target, diagnostic.OpaqueError(err)
}

// ReadDir implements DirectorySnapshot without following a symlinked
// directory or accepting a special-file directory target.
func (snapshot *RootSnapshot) ReadDir(directory string) (result []ObservedEntry, err error) {
	if err := realize.ValidateParentDirectories(snapshot.root, directory); err != nil {
		return nil, err
	}
	info, err := snapshot.root.Lstat(directory)
	if err != nil {
		return nil, diagnostic.OpaqueError(err)
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("%q must be a directory, not a symlink or special file", directory)
	}
	dir, err := snapshot.root.Open(directory)
	if err != nil {
		return nil, diagnostic.OpaqueError(err)
	}
	defer func() {
		if closeErr := dir.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close project directory %q: %w", directory, diagnostic.OpaqueError(closeErr)))
		}
	}()
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return nil, diagnostic.OpaqueError(err)
	}
	result = make([]ObservedEntry, 0, len(entries))
	for _, entry := range entries {
		if directory == "." && slices.Contains(snapshot.removedHosts, entry.Name()) {
			continue
		}
		mode, err := directoryEntryMode(entry)
		if err != nil {
			return nil, err
		}
		result = append(result, ObservedEntry{Path: path.Join(directory, entry.Name()), Mode: mode})
	}
	return result, nil
}

// ReadRegularFile lends a confined file reader for the duration of consume.
// A missing path or nonregular leaf before open is a clean skip. The caller
// must not publish consumed data until the stability check and close succeed.
func (snapshot *RootSnapshot) ReadRegularFile(path string, consume func(io.ReadSeeker) error) (skip bool, err error) {
	return snapshot.readRegularFile(path, openRegularFile, consume)
}

func (snapshot *RootSnapshot) readRegularFile(path string, open openSnapshotFile, consume func(io.ReadSeeker) error) (skip bool, err error) {
	_, skipCause, err := snapshot.withRegularFile(path, open, consume)
	return skipCause != nil, err
}

func (snapshot *RootSnapshot) readFile(path string, open openSnapshotFile) (ObservedFile, error) {
	var content []byte
	mode, skipCause, err := snapshot.withRegularFile(path, open, func(reader io.ReadSeeker) error {
		var readErr error
		content, readErr = io.ReadAll(io.LimitReader(reader, maxSnapshotBytes+1))
		if readErr != nil {
			return fmt.Errorf("read %q: %w", path, diagnostic.OpaqueError(readErr))
		}
		if len(content) > maxSnapshotBytes {
			return &FileTooLargeError{Path: path}
		}
		return nil
	})
	if err != nil {
		return ObservedFile{}, err
	}
	if skipCause != nil {
		return ObservedFile{}, skipCause
	}
	return ObservedFile{Path: path, Content: content, Mode: mode, Hash: hashContent(content)}, nil
}

type snapshotFile interface {
	io.ReadSeeker
	Stat() (fs.FileInfo, error)
	Close() error
}

// Per-call opener lets lifecycle tests fault a real rooted handle.
type openSnapshotFile func(*os.Root, string) (snapshotFile, error)

// borrowedFile exposes only reading and seeking, including through type assertions.
type borrowedFile struct{ file io.ReadSeeker }

func (borrowed borrowedFile) Read(p []byte) (int, error) { return borrowed.file.Read(p) }

func (borrowed borrowedFile) Seek(offset int64, whence int) (int64, error) {
	return borrowed.file.Seek(offset, whence)
}

// Only pre-open refusals can return a skip cause. Once a handle is acquired,
// no error (including one joined at close) can be classified as a skip.
func (snapshot *RootSnapshot) withRegularFile(path string, open openSnapshotFile, consume func(io.ReadSeeker) error) (_ fs.FileMode, skipCause, err error) {
	if err := realize.ValidateParentDirectories(snapshot.root, path); err != nil {
		return 0, nil, err
	}
	info, err := snapshot.root.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, diagnostic.OpaqueError(err), nil
	}
	if err != nil {
		return 0, nil, diagnostic.OpaqueError(err)
	}
	if !info.Mode().IsRegular() {
		return 0, &NonRegularFileError{Path: path}, nil
	}
	file, err := open(snapshot.root, path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, diagnostic.OpaqueError(err), nil
	}
	if err != nil {
		return 0, nil, diagnostic.OpaqueError(err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close project file %q: %w", path, diagnostic.OpaqueError(closeErr)))
		}
	}()

	opened, err := file.Stat()
	if err != nil {
		return 0, nil, fmt.Errorf("inspect opened %q: %w", path, diagnostic.OpaqueError(err))
	}
	beforeRead, err := snapshot.root.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil, diagnostic.WithAdvice(fmt.Errorf("%q was removed while being opened", path), "keep it stable and retry")
	}
	if err != nil {
		return 0, nil, fmt.Errorf("inspect %q after opening: %w", path, diagnostic.OpaqueError(err))
	}
	if !beforeRead.Mode().IsRegular() || !os.SameFile(opened, beforeRead) {
		return 0, nil, diagnostic.WithAdvice(fmt.Errorf("%q changed while being opened", path), "keep it stable and retry")
	}
	if err := consume(borrowedFile{file}); err != nil {
		return 0, nil, err
	}

	openedAfter, err := file.Stat()
	if err != nil {
		return 0, nil, fmt.Errorf("inspect opened %q after reading: %w", path, diagnostic.OpaqueError(err))
	}
	current, err := snapshot.root.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, nil, diagnostic.WithAdvice(fmt.Errorf("%q was removed while being read", path), "keep it stable and retry")
	}
	if err != nil {
		return 0, nil, fmt.Errorf("inspect %q after reading: %w", path, diagnostic.OpaqueError(err))
	}
	if !current.Mode().IsRegular() || !os.SameFile(openedAfter, current) ||
		opened.Size() != current.Size() || opened.Size() != openedAfter.Size() ||
		!opened.ModTime().Equal(current.ModTime()) || !opened.ModTime().Equal(openedAfter.ModTime()) ||
		opened.Mode() != openedAfter.Mode() || opened.Mode() != current.Mode() {
		return 0, nil, diagnostic.WithAdvice(fmt.Errorf("%q changed while being read", path), "keep it stable and retry")
	}
	return current.Mode(), nil, nil
}

var errFileNotFound = fs.ErrNotExist

// readOptional reads path from snapshot, returning a zero-value, non-existent
// ObservedFile when the file is absent rather than propagating that as an
// error to the caller.
func readOptional(snapshot Snapshot, path string) (ObservedFile, bool, error) {
	observed, err := snapshot.ReadFile(path)
	if err == nil {
		return observed, true, nil
	}
	if errors.Is(err, errFileNotFound) {
		return ObservedFile{}, false, nil
	}
	return ObservedFile{}, false, fmt.Errorf("read %s: %w", diagnostic.Token(path), diagnostic.PathCause(err))
}

func hashContent(content []byte) string {
	digest := sha256.Sum256(content)
	return "sha256:" + hex.EncodeToString(digest[:])
}

var (
	adapterIDPattern = regexp.MustCompile(`^[a-z][a-z0-9]*(?:-[a-z0-9]+)*$`)
	// semverPattern is the official semver.org regular expression.
	semverPattern = regexp.MustCompile(`^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)(?:-((?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*)(?:\.(?:0|[1-9]\d*|\d*[a-zA-Z-][0-9a-zA-Z-]*))*))?(?:\+([0-9a-zA-Z-]+(?:\.[0-9a-zA-Z-]+)*))?$`)
)
