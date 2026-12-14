package dependency

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/nativepath"
	"github.com/jbaruch/agentic-context-registry/internal/packagemode"
)

const (
	maxExtractedBytes = 256 << 20
	maxArchiveEntries = 10000
)

type verifiedPackage struct {
	Version          string
	ContentHash      string
	ManifestFilename string
}

func verifyPackageArchive(ctx context.Context, contents []byte, repository Repository, plugin string, locked LockedDependency, warnings io.Writer) (verifiedPackage, error) {
	// Keep the canonical bare source unquoted in verification diagnostics.
	source := repository.String()
	if plugin != "" {
		source = cli.DiagnosticToken(source + "#" + plugin)
	}
	pkg, hash, cleanup, err := materializePackageArchive(ctx, contents, repository, plugin, source, "verification", locked, warnings)
	if err != nil {
		return verifiedPackage{}, err
	}
	if err := cleanup(); err != nil {
		return verifiedPackage{}, err
	}
	return verifiedPackage{Version: pkg.Manifest.Version, ContentHash: hash, ManifestFilename: pkg.manifestFilename}, nil
}

func materializePackageArchive(ctx context.Context, contents []byte, repository Repository, plugin, diagnosticSource, purpose string, locked LockedDependency, warnings io.Writer) (_ MaterializedPackage, _ string, _ func() error, err error) {
	root, err := os.MkdirTemp("", "acr-package-*")
	if err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("create package %s directory: %w; verify temporary storage is writable and retry", purpose, diagnostic.OpaqueError(err))
	}
	remove := func() error { return diagnostic.OpaqueError(os.RemoveAll(root)) }
	defer func() {
		if err != nil {
			err = errors.Join(err, remove())
		}
	}()

	selectedRoot := ""
	if plugin != "" {
		selectedRoot = "plugins/" + plugin
	}
	modes := make(map[string]os.FileMode)
	if err := extractPackageArchive(contents, root, SchemeGitHub, selectedRoot, modes); err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	var value manifest.Manifest
	var files, notices []string
	manifestFilename := manifest.Filename
	_, hasNative := modes[manifest.Filename]
	_, hasSpec := modes[manifest.AgentPluginsFilename]
	if plugin == "" && !hasNative && hasSpec {
		manifestFilename = manifest.AgentPluginsFilename
		_, hasMCP := modes[manifest.AgentPluginsMCPFilename]
		fallbackVersion := strings.TrimPrefix(locked.Tag, "v")
		if locked.Kind == ResolutionCommit {
			fallbackVersion = "0.0.0+" + locked.Commit
		}
		value, files, notices, err = manifest.LoadAgentPlugins(os.DirFS(root), repository.FullName(), fallbackVersion, hasMCP)
	} else {
		value, err = manifest.Load(root)
	}
	if err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("validate downloaded %s package: %w; fix the package manifest and publish a new release", diagnosticSource, manifest.ConsumerError(err))
	}
	if err := verifyPackageIdentity(value, repository, diagnosticSource, manifestFilename); err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	var hash string
	if files == nil {
		hash, err = hashPackageFiles(root, value, modes)
	} else {
		hash, err = hashFileInventoryWithModes(root, files, modes)
	}
	if err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	for _, notice := range notices {
		message := diagnosticSource + ": " + notice
		if cli.ReportNotice(ctx, cli.Notice{Code: cli.CodeAgentPluginWarning, Message: message}) || warnings == nil {
			continue
		}
		if _, err := fmt.Fprintf(warnings, "warning: %s\n", message); err != nil {
			return MaterializedPackage{}, "", nil, fmt.Errorf("write plugin.json warning: %w", diagnostic.OpaqueError(err))
		}
	}
	return MaterializedPackage{Root: root, Manifest: value, manifestFilename: manifestFilename}, hash, remove, nil
}

func verifyPackageIdentity(value manifest.Manifest, repository Repository, diagnosticSource, manifestFilename string) error {
	if value.Name != repository.FullName() || value.Source.Repository != "https://github.com/"+repository.FullName() {
		return fmt.Errorf("downloaded package identity %s does not match %s; fix %s and publish a new release", cli.DiagnosticToken(value.Name), diagnosticSource, manifestFilename)
	}
	return nil
}

// ExtractPackageArchive extracts a single-root GitHub-compatible package
// archive without materializing links or special files.
func ExtractPackageArchive(contents []byte, destination string) error {
	return extractPackageArchive(contents, destination, SchemeGitHub, "", nil)
}

// archiveModes optionally records the normalized modes of extracted files
// directly from their headers, independently of the staging filesystem.
func extractPackageArchive(contents []byte, destination string, scheme Scheme, selectedRoot string, archiveModes map[string]os.FileMode) error {
	strict := scheme == SchemeNPM || scheme == SchemeTessl
	gzipReader, err := gzip.NewReader(bytes.NewReader(contents))
	if err != nil {
		if strict {
			return fmt.Errorf("open downloaded archive: %s package must be a gzip tarball", scheme)
		}
		return fmt.Errorf("open downloaded archive: %w; verify the repository provides a valid GitHub tarball and retry", diagnostic.OpaqueError(err))
	}
	defer gzipReader.Close()
	var archive io.Reader = gzipReader
	var limit *io.LimitedReader
	var distributionPaths manifest.DistributionPaths
	if strict {
		// Count headers and padding too, including metadata hidden by archive/tar.
		limit = &io.LimitedReader{R: gzipReader, N: maxExtractedBytes + 1}
		archive = limit
		distributionPaths = make(manifest.DistributionPaths)
	}
	tarReader := tar.NewReader(archive)
	rootName := ""
	seen := make(map[string]struct{})
	var skippedTrees []string
	var extractedBytes int64
	entries := 0
	selectedManifest := false

	for {
		header, err := tarReader.Next()
		if limit != nil && limit.N == 0 {
			return fmt.Errorf("downloaded archive expands beyond %d MiB; reduce package size and retry", maxExtractedBytes>>20)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("read downloaded archive: %w; retry the download or report a malformed package", diagnostic.OpaqueError(err))
		}
		entries++
		if entries > maxArchiveEntries {
			return fmt.Errorf("downloaded archive contains more than %d entries; reduce package size and retry", maxArchiveEntries)
		}
		if isArchiveMetadata(header.Typeflag) {
			// GitHub prefixes every repository tarball with a PAX global
			// header entry named pax_global_header carrying the commit id.
			// It is metadata, not a package root, so it takes part in
			// resource accounting and in nothing else: not root detection,
			// not duplicate detection, not materialization. archive/tar
			// consumes per-file extended headers itself and applies them to
			// the following logical entry; one that still reaches a caller
			// is metadata too.
			continue
		}
		if strict && (header.Typeflag != tar.TypeReg && header.Typeflag != tar.TypeRegA && header.Typeflag != tar.TypeDir) {
			return fmt.Errorf("%s archive entry %s must be a regular file or directory", scheme, cli.DiagnosticToken(header.Name))
		}
		if strict && strings.TrimSuffix(header.Name, "/") != path.Clean(header.Name) {
			return fmt.Errorf("%s archive entry %s must use a normalized path", scheme, cli.DiagnosticToken(header.Name))
		}
		relative, currentRoot := strings.TrimSuffix(header.Name, "/"), rootName
		if scheme == SchemeTessl {
			// Refuse drive paths and alternate streams even on hosts where
			// they are legal spellings. Also enforce the native path rules
			// before joining an untrusted name to the staging directory.
			if _, err := filepath.Localize(relative); err != nil || strings.Contains(relative, ":") ||
				header.Typeflag != tar.TypeDir && header.Name != relative ||
				slices.ContainsFunc(strings.Split(relative, "/"), func(part string) bool {
					return strings.TrimRight(part, ". ") != part
				}) {
				return fmt.Errorf("downloaded archive contains unsafe path %s; publish normalized package paths", cli.DiagnosticToken(relative))
			}
		}
		if scheme != SchemeTessl {
			relative, currentRoot, err = archivePath(header.Name, rootName)
			if err != nil {
				return err
			}
		}
		if rootName == "" {
			if scheme == SchemeNPM && currentRoot != "package" {
				return errors.New(`npm archive must use the "package" root`)
			}
			rootName = currentRoot
		}
		if relative == "" {
			if scheme == SchemeNPM && header.Typeflag != tar.TypeDir {
				return errors.New("npm archive root must be a directory")
			}
			continue
		}
		if belowSkippedTree(relative, skippedTrees) {
			continue
		}
		if _, exists := seen[relative]; exists {
			return fmt.Errorf("downloaded archive repeats path %s; publish an archive with unique paths", cli.DiagnosticToken(relative))
		}
		seen[relative] = struct{}{}
		regular := header.Typeflag == tar.TypeReg || header.Typeflag == tar.TypeRegA
		if regular {
			if header.Size < 0 || header.Size > maxExtractedBytes-extractedBytes {
				return fmt.Errorf("downloaded archive expands beyond %d MiB; reduce package size and retry", maxExtractedBytes>>20)
			}
			extractedBytes += header.Size
		} else if header.Typeflag != tar.TypeDir {
			// Never materialize links or special entries. Declared paths
			// relying on them still fail manifest filesystem checks.
			skippedTrees = append(skippedTrees, relative)
		}
		if selectedRoot != "" {
			within, child := strings.CutPrefix(relative, selectedRoot+"/")
			ancestor := relative == selectedRoot || relative == path.Dir(selectedRoot)
			if !child && !ancestor {
				continue
			}
			// Select by the archive spelling, before case folding by the
			// filesystem or normalization by the archive path validator.
			raw := strings.TrimPrefix(header.Name, "./")
			if header.Typeflag == tar.TypeDir {
				raw = strings.TrimSuffix(raw, "/")
			}
			if raw != rootName+"/"+relative {
				return fmt.Errorf("downloaded archive must spell selected plugin paths exactly; normalize %s and retry", cli.DiagnosticToken(header.Name))
			}
			if ancestor {
				if header.Typeflag != tar.TypeDir {
					return fmt.Errorf("selected plugin path %s must be a directory in the archive; publish the plugin directory and retry", cli.DiagnosticToken(relative))
				}
				continue
			}
			if hasWindowsArchiveVolume(within) {
				return fmt.Errorf("downloaded archive contains unsafe path %s; publish normalized package paths", cli.DiagnosticToken(header.Name))
			}
			if within == manifest.Filename && regular {
				selectedManifest = true
			}
			relative = within
		}
		if strict {
			if err := distributionPaths.Add(relative, header.Typeflag == tar.TypeDir); err != nil {
				return manifest.ConsumerError(err)
			}
		} else if regular || header.Typeflag == tar.TypeDir {
			// Validate the actual staging path, after stripping archive wrappers.
			if err := nativepath.Validate(relative, "package archive"); err != nil {
				return fmt.Errorf("downloaded archive contains unsafe Windows path %s; rename the package entry and republish", cli.DiagnosticToken(relative))
			}
		}
		// Retain presence of special root manifest entries even when they
		// cannot be staged. In particular, a link must not hide mcp.json.
		top, _, nested := strings.Cut(relative, "/")
		if archiveModes != nil && (!regular || nested) && (top == manifest.Filename ||
			top == manifest.AgentPluginsFilename || top == manifest.AgentPluginsMCPFilename) {
			archiveModes[top] = os.ModeIrregular
		}
		target := filepath.Join(destination, filepath.FromSlash(relative))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return fmt.Errorf("create package directory %s: %w; verify temporary storage is writable and retry", cli.DiagnosticToken(relative), diagnostic.PathCause(err))
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := extractRegularFile(target, relative, header, tarReader); err != nil {
				return err
			}
			if archiveModes != nil {
				archiveModes[relative] = packagemode.Normalize(os.FileMode(header.Mode))
			}
		}
	}
	if scheme == SchemeTessl && len(seen) == 0 || scheme != SchemeTessl && rootName == "" {
		return errors.New("downloaded archive is empty; publish package content and retry")
	}
	if selectedRoot != "" && !selectedManifest {
		return fmt.Errorf("downloaded archive is missing the selected plugin manifest %s. Retry with a commit or release that contains a regular file at plugins/<selector>/%s. Use the full selector from your install command in place of <selector>", cli.DiagnosticToken(selectedRoot+"/"+manifest.Filename), manifest.Filename)
	}
	if limit != nil {
		return finishArchiveStream(limit, string(scheme))
	}
	return nil
}

func checkArchiveStreamSize(size int64) error {
	if size < 0 || size > maxExtractedBytes {
		return fmt.Errorf("downloaded archive expands beyond %d MiB; reduce package size and retry", maxExtractedBytes>>20)
	}
	return nil
}

func finishArchiveStream(limit *io.LimitedReader, kind string) error {
	// Finish the gzip checksum and permit only tar's zero padding.
	var padding [4096]byte
	for {
		n, err := limit.Read(padding[:])
		if err := checkArchiveStreamSize(maxExtractedBytes + 1 - limit.N); err != nil {
			return err
		}
		if len(bytes.Trim(padding[:n], "\x00")) != 0 {
			return fmt.Errorf("%s archive contains unexpected data after the tar stream", kind)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("finish downloaded %s archive: %w", kind, diagnostic.OpaqueError(err))
		}
	}
	return nil
}

func extractRegularFile(target, relative string, header *tar.Header, tarReader *tar.Reader) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return fmt.Errorf("create parent for package file %s: %w; verify temporary storage is writable and retry", cli.DiagnosticToken(relative), diagnostic.PathCause(err))
	}
	file, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("create package file %s: %w; retry with a valid archive", cli.DiagnosticToken(relative), diagnostic.PathCause(err))
	}
	_, copyErr := io.CopyN(file, tarReader, header.Size)
	chmodErr := file.Chmod(packagemode.Normalize(os.FileMode(header.Mode)))
	closeErr := file.Close()
	if copyErr != nil {
		return fmt.Errorf("extract package file %s: %w; retry the download", cli.DiagnosticToken(relative), diagnostic.PathCause(copyErr))
	}
	if chmodErr != nil {
		return fmt.Errorf("set package file mode %s: %w; verify temporary storage and retry", cli.DiagnosticToken(relative), diagnostic.PathCause(chmodErr))
	}
	if closeErr != nil {
		return fmt.Errorf("close package file %s: %w; verify temporary storage and retry", cli.DiagnosticToken(relative), diagnostic.PathCause(closeErr))
	}
	return nil
}

// isArchiveMetadata reports whether an entry carries PAX metadata rather than
// package content.
func isArchiveMetadata(typeflag byte) bool {
	return typeflag == tar.TypeXGlobalHeader || typeflag == tar.TypeXHeader
}

func belowSkippedTree(relative string, skipped []string) bool {
	for _, prefix := range skipped {
		if strings.HasPrefix(relative, prefix+"/") {
			return true
		}
	}
	return false
}

func archivePath(name, expectedRoot string) (string, string, error) {
	if name == "" || strings.ContainsRune(name, '\x00') || strings.Contains(name, "\\") || strings.HasPrefix(name, "/") {
		return "", "", fmt.Errorf("downloaded archive contains unsafe path %s; publish a normalized archive", cli.DiagnosticToken(name))
	}
	clean := path.Clean(strings.TrimPrefix(name, "./"))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", "", fmt.Errorf("downloaded archive contains unsafe path %s; publish a normalized archive", cli.DiagnosticToken(name))
	}
	parts := strings.Split(clean, "/")
	root := parts[0]
	if expectedRoot != "" && root != expectedRoot {
		return "", "", fmt.Errorf("downloaded archive has multiple roots %s and %s; verify the downloaded archive and the source it was built from, then retry", cli.DiagnosticToken(expectedRoot), cli.DiagnosticToken(root))
	}
	if len(parts) == 1 {
		return "", root, nil
	}
	relative := strings.Join(parts[1:], "/")
	if relative == "." || relative == ".." || strings.HasPrefix(relative, "../") || hasWindowsArchiveVolume(relative) || path.Clean(relative) != relative {
		return "", "", fmt.Errorf("downloaded archive contains unsafe path %s; publish normalized package paths", cli.DiagnosticToken(name))
	}
	return relative, root, nil
}

func hasWindowsArchiveVolume(relative string) bool {
	return len(relative) >= 2 && relative[1] == ':' && (relative[0] >= 'A' && relative[0] <= 'Z' || relative[0] >= 'a' && relative[0] <= 'z')
}

// HashPackageFiles returns the canonical digest of the manifest-declared
// package files rooted at root. File paths, modes, sizes, and byte digests are
// all part of the hash so publishers and consumers agree on package identity.
func HashPackageFiles(root string, value manifest.Manifest) (string, error) {
	return hashPackageFiles(root, value, nil)
}

func hashPackageFiles(root string, value manifest.Manifest, archiveModes map[string]os.FileMode) (string, error) {
	files, err := manifest.ContentFiles(root, value)
	if err != nil {
		return "", fmt.Errorf("enumerate package content: %w; fix the package and publish a new release", err)
	}
	return hashFileInventoryWithModes(root, files, archiveModes)
}

func hashFileInventory(root string, files []string) (string, error) {
	return hashFileInventoryWithModes(root, files, nil)
}

func hashFileInventoryWithModes(root string, files []string, archiveModes map[string]os.FileMode) (string, error) {
	sort.Strings(files)
	hash := sha256.New()
	if _, err := io.WriteString(hash, "acr-package-content-v1\x00"); err != nil {
		return "", fmt.Errorf("initialize package content hash: %w; retry archive verification", diagnostic.OpaqueError(err))
	}
	for _, relative := range files {
		filename := filepath.Join(root, filepath.FromSlash(relative))
		info, err := os.Lstat(filename)
		if err != nil {
			return "", fmt.Errorf("inspect package file %s: %w; retry archive verification", cli.DiagnosticToken(relative), diagnostic.PathCause(err))
		}
		if !info.Mode().IsRegular() {
			return "", fmt.Errorf("package file %s is not regular; replace links or special files and publish a new release", cli.DiagnosticToken(relative))
		}
		file, err := os.Open(filename)
		if err != nil {
			return "", fmt.Errorf("open package file %s: %w; retry archive verification", cli.DiagnosticToken(relative), diagnostic.PathCause(err))
		}
		fileHash := sha256.New()
		if _, err := io.Copy(fileHash, file); err != nil {
			file.Close()
			return "", fmt.Errorf("hash package file %s: %w; retry archive verification", cli.DiagnosticToken(relative), diagnostic.PathCause(err))
		}
		if err := file.Close(); err != nil {
			return "", fmt.Errorf("close package file %s: %w; retry archive verification", cli.DiagnosticToken(relative), diagnostic.PathCause(err))
		}
		mode := info.Mode().Perm()
		if archiveModes != nil {
			var ok bool
			mode, ok = archiveModes[relative]
			if !ok {
				return "", fmt.Errorf("package file %s has no archive mode; publish the file at the exact declared path and retry", cli.DiagnosticToken(relative))
			}
		}
		if _, err := fmt.Fprintf(hash, "%s\x00%04o\x00%d\x00%s\x00", relative, mode, info.Size(), hex.EncodeToString(fileHash.Sum(nil))); err != nil {
			return "", fmt.Errorf("record package file hash %s: %w; retry archive verification", cli.DiagnosticToken(relative), diagnostic.OpaqueError(err))
		}
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}
