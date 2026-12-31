package dependency

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packagemode"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// LocalSourceError refuses local access before materialization or state changes.
type LocalSourceError struct {
	Code             string
	Err              error
	path             string
	storeUnavailable bool
}

func (err *LocalSourceError) Error() string { return err.Code + ": " + err.Err.Error() }
func (err *LocalSourceError) Unwrap() error { return err.Err }

// NeedsAuthorization reports whether granting the directory can repair this refusal.
func (err *LocalSourceError) NeedsAuthorization() bool {
	return err.Code == cli.CodeLocalSourceUnauthorized && !err.storeUnavailable
}

// LocalCLIError preserves local refusal codes across application boundaries.
func LocalCLIError(err error) *cli.Error {
	var local *LocalSourceError
	if !errors.As(err, &local) {
		return nil
	}
	return &cli.Error{ExitCode: cli.ExitOperational, Code: local.Code, Message: diagnostic.Escape(err.Error()), Actionable: true, Cause: err}
}

func localNameMismatch(declaration Declaration, source string) error {
	return &LocalSourceError{Code: cli.CodeLocalSourceChanged, Err: diagnostic.WithAdvice(fmt.Errorf("%s at %q: manifest identifies %s", declaration.Source, declaration.Path, source), "Restore the original package name or remove the old declaration before installing the renamed package")}
}

// ErrLocalContentChanged is the cause of a local directory whose content no
// longer matches the lock, as opposed to one whose manifest is unusable.
var ErrLocalContentChanged = errors.New("source content no longer matches the lock")

func localError(project, code string, declaration Declaration, err error) error {
	local := &LocalSourceError{Code: code, path: declaration.Path, Err: fmt.Errorf("%s at %q: %w", declaration.Source, declaration.Path, err)}
	// Never read an unauthorized directory here: the explicit install this
	// prints is the only command that may, and it names any load failure.
	advice := "To authorize and refresh this directory, run " + repairCommand(project, local)
	if code == cli.CodeLocalSourceUnavailable {
		advice = "Restore the local directory first. " + advice
	}
	return diagnostic.WithAdvice(local, advice)
}

func validateLocalPath(requested, value string) error {
	if requested != RequestedLocal {
		if value != "" {
			return errors.New("path is only valid with requested: local")
		}
		return nil
	}
	if value == "" || path.Clean(value) != value || strings.HasPrefix(value, "//") || strings.ContainsAny(value, "\\\x00\r\n") {
		return diagnostic.WithAdvice(errors.New("local path must be a nonempty normalized directory path"), "run explicit path install to refresh")
	}
	return nil
}

func localDirectory(project, value string) string {
	if !filepath.IsAbs(value) {
		return filepath.Join(project, filepath.FromSlash(value))
	}
	return value
}

func localRoot(project, value string) (string, error) {
	absolute, err := filepath.Abs(localDirectory(project, value))
	if err != nil {
		return "", err
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(canonical)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("local source is not a directory")
	}
	return canonical, nil
}

// snapshotLocal copies only the manifest and declared-artifact content closure.
// Implicit root notices are excluded regardless of type. Adapters never see the
// live source tree, and executable bits have the same normalization as an archive.
func snapshotLocal(root string) (MaterializedPackage, LockedDependency, func() error, error) {
	return snapshotLocalBounded(root, "", maxArchiveEntries, maxExtractedBytes)
}

func snapshotLocalBounded(root, tempDir string, entries int, byteLimit int64) (pkg MaterializedPackage, locked LockedDependency, cleanup func() error, err error) {
	source, err := os.OpenRoot(root)
	if err != nil {
		return pkg, locked, nil, err
	}
	var remove func() error
	defer func() {
		err = errors.Join(err, source.Close())
		if err != nil && remove != nil {
			err = errors.Join(err, remove())
		}
	}()
	value, files, err := manifest.LoadPackageBounded(source, entries, byteLimit)
	if err != nil {
		return pkg, locked, nil, manifest.ConsumerError(err)
	}
	temporary, err := os.MkdirTemp(tempDir, "acr-package-*")
	if err != nil {
		return pkg, locked, nil, err
	}
	remove = func() error { return os.RemoveAll(temporary) }
	for _, relative := range files {
		var size int64
		size, err = copyLocalFile(source, relative, temporary, byteLimit)
		if err != nil {
			return pkg, locked, nil, fmt.Errorf("snapshot %s: %w", cli.DiagnosticToken(relative), diagnostic.PathCause(err))
		}
		byteLimit -= size
	}
	copied, err := manifest.Load(temporary)
	if err != nil {
		return pkg, locked, nil, manifest.ConsumerError(err)
	}
	if !reflect.DeepEqual(value, copied) {
		return pkg, locked, nil, diagnostic.WithAdvice(errors.New("manifest changed while snapshotting"), "retry with a stable source")
	}
	digest, err := HashPackageFiles(temporary, copied)
	if err != nil {
		return pkg, locked, nil, err
	}
	locked = LockedDependency{Source: "github:" + copied.Name, Requested: RequestedLocal, Kind: ResolutionLocal, PackageVersion: copied.Version, ContentHash: digest}
	return MaterializedPackage{Root: temporary, Manifest: copied}, locked, remove, nil
}

func copyLocalFile(root *os.Root, relative, destination string, limit int64) (size int64, err error) {
	if err := realize.ValidateParentDirectories(root, relative); err != nil {
		return 0, err
	}
	before, err := root.Lstat(relative)
	if err != nil {
		return 0, err
	}
	if !before.Mode().IsRegular() {
		return 0, errors.New("source must be a regular file")
	}
	if before.Size() > limit {
		return 0, diagnostic.WithAdvice(errors.New("local package exceeds byte limit"), "reduce package size")
	}
	file, err := root.Open(relative)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	opened, err := file.Stat()
	if err != nil {
		return 0, err
	}
	if err := realize.ValidateParentDirectories(root, relative); err != nil {
		return 0, err
	}
	current, err := root.Lstat(relative)
	if err != nil {
		return 0, err
	}
	if !current.Mode().IsRegular() || !os.SameFile(before, opened) || !os.SameFile(opened, current) {
		return 0, diagnostic.WithAdvice(errors.New("source changed while opening"), "retry with a stable source")
	}
	target := filepath.Join(destination, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return 0, err
	}
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, output.Close()) }()
	size, err = io.Copy(output, io.LimitReader(file, limit+1))
	if err != nil {
		return 0, err
	}
	if size > limit {
		return 0, diagnostic.WithAdvice(errors.New("local package exceeds byte limit"), "reduce package size")
	}
	if err := output.Chmod(packagemode.Normalize(opened.Mode())); err != nil {
		return 0, err
	}
	return size, nil
}

// A local first install can need the verified copy for both the setup prompt
// and realization. Its caller owns that copy until the single command ends.
type localInstallSnapshot struct {
	root    string
	locked  LockedDependency
	pkg     MaterializedPackage
	cleanup func() error
}

type localInstallSnapshotKey struct{}

// WithLocalInstallSnapshot keeps the explicit install's temporary inventory
// through realization. Release it on every exit, including cancellation.
func WithLocalInstallSnapshot(ctx context.Context) (context.Context, func() error) {
	snapshot := &localInstallSnapshot{}
	return context.WithValue(ctx, localInstallSnapshotKey{}, snapshot), func() error {
		if snapshot.cleanup == nil {
			return nil
		}
		return snapshot.cleanup()
	}
}

type localPreview struct {
	source, path, root string
}

type localPreviewKey struct{}

// PreviewContext lets realization re-read only the explicit install argument
// without publishing machine authorization or trusting paths from the lock.
func (result ChangeResult) PreviewContext(ctx context.Context) context.Context {
	if result.localPreview == nil {
		return ctx
	}
	return context.WithValue(ctx, localPreviewKey{}, result.localPreview)
}

func previewLocal(ctx context.Context, source, path string) *localPreview {
	preview, _ := ctx.Value(localPreviewKey{}).(*localPreview)
	if preview != nil && preview.source == source && preview.path == path {
		return preview
	}
	return nil
}

// LocalInstallNotice uses the same verified source and path as preview materialization.
func LocalInstallNotice(ctx context.Context, project string, declaration Declaration) (message, text string) {
	if preview := previewLocal(ctx, declaration.Source, declaration.Path); preview != nil {
		message = fmt.Sprintf("Would authorize local directory %s on this machine. Nothing was written.", preview.path)
		return message, diagnostic.Escape(message)
	}
	return LocalNotice(project, declaration)
}

func materializeLocal(ctx context.Context, project string, locked LockedDependency) (MaterializedPackage, func() error, error) {
	declaration := Declaration{Source: locked.Source, Requested: RequestedLocal, Path: locked.Path}
	var root string
	if preview := previewLocal(ctx, locked.Source, locked.Path); preview != nil {
		canonical, err := localRoot(project, preview.path)
		if err != nil {
			return MaterializedPackage{}, nil, localError(project, cli.CodeLocalSourceUnavailable, declaration, err)
		}
		if canonical != preview.root {
			return MaterializedPackage{}, nil, localError(project, cli.CodeLocalSourceUnauthorized, declaration, errors.New("the install path changed directories during preview"))
		}
		root = canonical
	} else {
		var err error
		root, err = authorizeLocal(project, declaration)
		if err != nil {
			return MaterializedPackage{}, nil, err
		}
	}
	// Path authorization still applies. Only this command's exact lock may
	// borrow its verified inventory; the command owns its cleanup.
	if snapshot, ok := ctx.Value(localInstallSnapshotKey{}).(*localInstallSnapshot); ok &&
		snapshot.root == root && reflect.DeepEqual(snapshot.locked, locked) {
		return snapshot.pkg, func() error { return nil }, nil
	}
	pkg, actual, cleanup, err := snapshotLocal(root)
	if err != nil {
		// Authorizing again would refuse for the same reason.
		broken := &LocalSourceError{Code: cli.CodeLocalSourceChanged, path: declaration.Path, Err: fmt.Errorf("%s at %q: %w", declaration.Source, declaration.Path, err)}
		return MaterializedPackage{}, nil, diagnostic.WithAdvice(broken, "Nothing was written. Fix the local package first")
	}
	if !locked.matchesLocalContent(actual) {
		return MaterializedPackage{}, nil, errors.Join(localError(project, cli.CodeLocalSourceChanged, declaration, ErrLocalContentChanged), cleanup())
	}
	return pkg, cleanup, nil
}

func (locked LockedDependency) matchesLocalContent(actual LockedDependency) bool {
	return actual.Source == locked.Source && actual.PackageVersion == locked.PackageVersion && actual.ContentHash == locked.ContentHash
}

// InstallLocal authorizes the named canonical directory, then records the real
// package version and inventory hash without inventing remote provenance.
func (service *Service) InstallLocal(ctx context.Context, project, localPath string, dryRun bool, freshnessChoice ...string) (result ChangeResult, err error) {
	invocation := cli.Invocation{}
	if len(freshnessChoice) > 0 {
		invocation.FreshnessExplicit = true
		invocation.Freshness = cli.FreshnessPolicy(freshnessChoice[0])
	}
	return service.installLocal(ctx, project, localPath, dryRun, &invocation)
}

func (service *Service) installLocal(ctx context.Context, project, localPath string, dryRun bool, invocation *cli.Invocation) (result ChangeResult, err error) {
	if err := validateLocalPath(RequestedLocal, localPath); err != nil {
		return result, err
	}
	root, err := localRoot(project, localPath)
	if err != nil {
		missing := &LocalSourceError{Code: cli.CodeLocalSourceUnavailable, path: localPath, Err: fmt.Errorf("cannot open local directory %q: %w", localPath, err)}
		return result, &packageRepair{diagnostic.WithAdvice(missing, "Nothing was written. Check the path")}
	}
	target, err := os.Stat(root)
	if err != nil {
		return result, err
	}
	pkg, locked, cleanup, err := snapshotLocal(root)
	if err != nil {
		return result, &packageRepair{diagnostic.WithAdvice(err, "Nothing was written. Fix the local package first")}
	}
	locked.Path = localPath
	invocation.Source = locked.Source
	if snapshot, ok := ctx.Value(localInstallSnapshotKey{}).(*localInstallSnapshot); ok {
		*snapshot = localInstallSnapshot{root: root, locked: locked, pkg: pkg, cleanup: cleanup}
		cleanup = func() error { return nil } // The command owns this snapshot.
	}
	if err := releaseVerified(ctx, locked.Source, locked.ContentHash, pkg, cleanup); err != nil {
		return result, err
	}
	var setup *cli.InstallSetup
	if invocation.ChooseInstallSetup != nil {
		setup, err = invocation.ChooseInstallSetup(pkg.Manifest.Artifacts.LayoutContents())
		if err != nil {
			return result, err
		}
	}
	opened, err := openStateRoot(project)
	if err != nil {
		return result, err
	}
	defer opened.Close()
	var beforeFiles []realize.StateFile
	var state State
	plan := func() error {
		state, beforeFiles, err = LoadRootStateForEdit(opened)
		if err != nil {
			return err
		}
		for _, declared := range state.Project.Dependencies {
			if declared.Path == "" || declared.Source == locked.Source {
				continue
			}
			// An unreadable path cannot be the directory being installed.
			if info, err := os.Stat(localDirectory(project, declared.Path)); err == nil && os.SameFile(target, info) {
				return localNameMismatch(declared, locked.Source)
			}
		}
		before := cloneState(state)
		if err := ApplyOfferedAgents(&state.Project, beforeFiles[0], invocation); err != nil {
			return err
		}
		state.Project.applyInstallPolicy(invocation)
		if setup != nil {
			if beforeFiles[0].BeforeExists {
				return stateChanged(ProjectFilename)
			}
			state.Project.applyInstallSetup(setup)
		}
		declaration := Declaration{Source: locked.Source, Requested: RequestedLocal, Path: localPath}
		if index, found := findDeclaration(state.Project.Dependencies, locked.Source); found {
			previous := state.Project.Dependencies[index]
			if previous.Hold != nil {
				return diagnostic.WithAdvice(fmt.Errorf("%s has a rollback hold", locked.Source), fmt.Sprintf("run `%s` or install its pin with --pin first", cli.ProjectCommand(project, "acr", "resume", locked.Source)))
			}
			declaration.Extra = previous.Extra
			state.Project.Dependencies[index] = declaration
		} else {
			state.Project.Dependencies = append(state.Project.Dependencies, declaration)
		}
		if index, found := findLock(state.Lock.Dependencies, locked.Source); found {
			state.Lock.Dependencies[index] = locked
		} else {
			state.Lock.Dependencies = append(state.Lock.Dependencies, locked)
		}
		state.Project.SchemaVersion = max(state.Project.SchemaVersion, LocalSchemaVersion)
		state.Lock.SchemaVersion = max(state.Lock.SchemaVersion, LocalSchemaVersion)
		// Only this explicit argument is authorized by this invocation. Other rows
		// are retained, never adopted or refreshed as a side effect.
		sortState(&state.Project, &state.Lock)
		if err := service.checkInstall(ctx, opened, &state, beforeFiles[0].BeforeContent, invocation); err != nil {
			return err
		}
		result = ChangeResult{Changed: state.UpgradeFrom != 0 || !reflect.DeepEqual(before, state), Dependencies: state.Lock.Dependencies, proposed: &state}
		return nil
	}
	if dryRun {
		if err := plan(); err != nil {
			return result, err
		}
		result.localPreview = &localPreview{source: locked.Source, path: localPath, root: root}
		return result, nil
	}
	// In a healthy checkout, check capabilities before staging local authorization.
	// A pending journal can replace the state, so explicit repair must plan after recovery.
	var pending *realize.PendingTransactionError
	if _, inspectErr := realize.InspectRootTransactions(opened); inspectErr != nil {
		if !errors.As(inspectErr, &pending) {
			return result, inspectErr
		}
	} else {
		if err := plan(); err != nil {
			return result, err
		}
	}
	apply := func() error {
		if setup == nil {
			rolledBack, err := realize.RecoverRootTransactions(ctx, opened)
			if rolledBack {
				cli.ReportNotice(ctx, cli.Notice{Code: "transaction_rolled_back", Message: "Rolled back the interrupted transaction."})
			}
			if err != nil {
				return err
			}
		}
		if result.proposed == nil {
			if err := plan(); err != nil {
				return err
			}
		}
		if !result.Changed {
			return checkClaimedState(ctx, opened, beforeFiles)
		}
		if setup != nil {
			edits, err := stateFileEdits(beforeFiles, state)
			if err != nil {
				return err
			}
			return realize.CommitSelectedInstall(ctx, opened, setup.Track, edits)
		}
		return writeExpectedLocalState(ctx, opened, beforeFiles, state)
	}
	err = changeLocalAuthorization(project, locked.Source, &localAuthorization{SchemaVersion: 1, Path: localPath, SourceRoot: root}, apply)
	return result, err
}

func hasLocalDeclarations(state State) bool {
	for _, declaration := range state.Project.Dependencies {
		if declaration.Requested == RequestedLocal {
			return true
		}
	}
	return false
}
