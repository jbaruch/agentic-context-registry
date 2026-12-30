package dependency

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packagemode"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

const vendorContentDomain = "acr-tessl-vendor-v1\x00"

type vendorFileRecord struct {
	path string
	mode fs.FileMode
	size int64
	hash string
}

var hashVendorTreeAfterOpen = func(string) {}

// readVendor validates the declared files before returning a new or verified lock.
func readVendor(project, source string, existing *LockedDependency) (pkg MaterializedPackage, locked LockedDependency, err error) {
	identity, err := ParseVendorSource(source)
	if err != nil {
		return pkg, locked, err
	}
	projectRoot, err := os.OpenRoot(project)
	if err != nil {
		return pkg, locked, diagnostic.OpaqueError(err)
	}
	defer projectRoot.Close()
	relativeRoot := path.Join(".agents/vendor", identity.Workspace, identity.Package)
	if err := realize.ValidateParentDirectories(projectRoot, relativeRoot); err != nil {
		return pkg, locked, fmt.Errorf("vendor_escape: %w", err)
	}
	info, err := projectRoot.Lstat(relativeRoot)
	if err != nil || !info.IsDir() || info.Mode()&fs.ModeSymlink != 0 {
		return pkg, locked, diagnostic.WithAdvice(fmt.Errorf("vendor_escape: %s must be a regular directory", relativeRoot), "restore the vendored tree from version control")
	}
	root := filepath.Join(project, relativeRoot)
	if existing == nil {
		locked = LockedDependency{Source: source, Requested: "vendored", Kind: ResolutionVendor}
		locked.ContentHash, err = HashVendorTree(root)
		if err == nil {
			locked.PackageVersion, err = tesslPackageVersion(projectRoot, root, identity.FullName())
		}
	} else {
		locked = *existing
		err = verifyLockedVendorTree(project, root, locked)
	}
	if err != nil {
		return pkg, locked, err
	}
	value, err := tesslplugin.SynthesizeVendorManifest(os.DirFS(root), identity.FullName(), locked.PackageVersion)
	if err != nil {
		return pkg, locked, fmt.Errorf("synthesize manifest for %s: %w", locked.Source, err)
	}
	if err := manifest.ValidateArtifactsAt(root, value); err != nil {
		return pkg, locked, fmt.Errorf("validate vendored package %s: %w", locked.Source, manifest.ConsumerError(err))
	}
	return MaterializedPackage{Root: root, Manifest: value}, locked, nil
}

func verifyLockedVendorTree(project, root string, locked LockedDependency) error {
	contentHash, err := HashVendorTree(root)
	if err != nil {
		return fmt.Errorf("verify vendored package %s: %w", locked.Source, err)
	}
	if contentHash != locked.ContentHash {
		return diagnostic.WithAdvice(fmt.Errorf("content hash mismatch for %s: expected %s, found %s", locked.Source, locked.ContentHash, contentHash), "restore the vendored tree from version control or rerun `"+cli.ProjectCommand(project, "acr", "migrate", "tessl", "--vendor-unmapped")+"`")
	}
	return nil
}

func tesslPackageVersion(project *os.Root, root, name string) (string, error) {
	// Migration uses the project declaration in preference to package metadata.
	type header struct{ Version string }
	var declaration struct{ Dependencies map[string]header }
	content, err := project.ReadFile("tessl.json")
	if err == nil {
		if err := json.Unmarshal(content, &declaration); err != nil {
			return "", fmt.Errorf("repair tessl.json: %w", diagnostic.OpaqueError(err))
		}
		if version := declaration.Dependencies[name].Version; version != "" {
			return version, nil
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", diagnostic.OpaqueError(err)
	}
	for _, filename := range []string{filepath.Join(root, ".tessl-plugin", "plugin.json"), filepath.Join(root, "tile.json")} {
		content, err := os.ReadFile(filename)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", diagnostic.OpaqueError(err)
		}
		var pkg header
		if err := json.Unmarshal(content, &pkg); err != nil {
			return "", diagnostic.OpaqueError(err)
		}
		if pkg.Version != "" {
			return pkg.Version, nil
		}
	}
	return "", errors.New("restore the package version in tessl.json, plugin.json or tile.json")
}

// HashVendorTree computes the normalized all-file hash for a vendor root.
func HashVendorTree(root string) (result string, err error) {
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return "", diagnostic.OpaqueError(err)
	}
	if !rootInfo.IsDir() || rootInfo.Mode()&fs.ModeSymlink != 0 {
		return "", fmt.Errorf("vendor_escape: %q must be a regular directory", root)
	}
	vendorRoot, err := os.OpenRoot(root)
	if err != nil {
		return "", fmt.Errorf("open vendor root %q: %w", root, diagnostic.OpaqueError(err))
	}
	defer func() {
		if closeErr := vendorRoot.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close vendor root %q: %w", root, diagnostic.OpaqueError(closeErr)))
		}
	}()
	if err := verifyVendorHashRoot(root, vendorRoot, rootInfo); err != nil {
		return "", err
	}
	var records []vendorFileRecord
	if err := walkVendorHashTree(vendorRoot, ".", &records); err != nil {
		return "", err
	}
	if err := verifyVendorHashRoot(root, vendorRoot, rootInfo); err != nil {
		return "", err
	}
	sort.Slice(records, func(i, j int) bool { return records[i].path < records[j].path })
	hash := sha256.New()
	_, _ = io.WriteString(hash, vendorContentDomain)
	for _, record := range records {
		_, _ = fmt.Fprintf(hash, "%s\x00%04o\x00%d\x00%s\x00", record.path, record.mode.Perm(), record.size, record.hash)
	}
	return "sha256:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func walkVendorHashTree(root *os.Root, directory string, records *[]vendorFileRecord) error {
	entries, err := readVendorHashDirectory(root, directory)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		relative := path.Join(directory, entry.Name())
		info, err := root.Lstat(relative)
		if err != nil {
			return fmt.Errorf("inspect vendor entry %q: %w", relative, diagnostic.OpaqueError(err))
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("vendor_escape: %q is a symbolic link", relative)
		}
		if info.IsDir() {
			if err := walkVendorHashTree(root, relative, records); err != nil {
				return err
			}
			continue
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("vendor_escape: %q is not a regular file", relative)
		}
		record, err := hashVendorFile(root, relative)
		if err != nil {
			return err
		}
		*records = append(*records, record)
	}
	return nil
}

func readVendorHashDirectory(root *os.Root, directory string) (entries []fs.DirEntry, err error) {
	if err := realize.ValidateParentDirectories(root, directory); err != nil {
		return nil, err
	}
	info, err := root.Lstat(directory)
	if err != nil {
		return nil, fmt.Errorf("inspect vendor directory %q: %w", directory, diagnostic.OpaqueError(err))
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return nil, fmt.Errorf("vendor_escape: %q must be a regular directory", directory)
	}
	dir, err := root.Open(directory)
	if err != nil {
		return nil, fmt.Errorf("open vendor directory %q: %w", directory, diagnostic.OpaqueError(err))
	}
	defer func() {
		if closeErr := dir.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close vendor directory %q: %w", directory, diagnostic.OpaqueError(closeErr)))
		}
	}()
	opened, err := dir.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened vendor directory %q: %w", directory, diagnostic.OpaqueError(err))
	}
	current, err := root.Lstat(directory)
	if err != nil {
		return nil, fmt.Errorf("inspect vendor directory %q after opening: %w", directory, diagnostic.OpaqueError(err))
	}
	if current.Mode()&fs.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(opened, current) {
		return nil, diagnostic.WithAdvice(fmt.Errorf("vendor directory %q changed while being opened", directory), "keep it stable and retry")
	}
	entries, err = dir.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("read vendor directory %q: %w", directory, diagnostic.OpaqueError(err))
	}
	openedAfter, err := dir.Stat()
	if err != nil {
		return nil, fmt.Errorf("inspect opened vendor directory %q after reading: %w", directory, diagnostic.OpaqueError(err))
	}
	current, err = root.Lstat(directory)
	if err != nil {
		return nil, fmt.Errorf("inspect vendor directory %q after reading: %w", directory, diagnostic.OpaqueError(err))
	}
	if current.Mode()&fs.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(openedAfter, current) || vendorMetadataChanged(opened, openedAfter) || vendorMetadataChanged(openedAfter, current) {
		return nil, diagnostic.WithAdvice(fmt.Errorf("vendor directory %q changed while being read", directory), "keep it stable and retry")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	return entries, nil
}

func hashVendorFile(root *os.Root, relative string) (record vendorFileRecord, err error) {
	if err := realize.ValidateParentDirectories(root, relative); err != nil {
		return vendorFileRecord{}, err
	}
	info, err := root.Lstat(relative)
	if err != nil {
		return vendorFileRecord{}, fmt.Errorf("inspect vendor file %q: %w", relative, diagnostic.OpaqueError(err))
	}
	if info.Mode()&fs.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return vendorFileRecord{}, fmt.Errorf("vendor_escape: %q must be a regular file", relative)
	}
	file, err := root.Open(relative)
	if err != nil {
		return vendorFileRecord{}, fmt.Errorf("open vendor file %q: %w", relative, diagnostic.OpaqueError(err))
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close vendor file %q: %w", relative, diagnostic.OpaqueError(closeErr)))
		}
	}()
	opened, err := file.Stat()
	if err != nil {
		return vendorFileRecord{}, fmt.Errorf("inspect opened vendor file %q: %w", relative, diagnostic.OpaqueError(err))
	}
	hashVendorTreeAfterOpen(relative)
	current, err := root.Lstat(relative)
	if err != nil {
		return vendorFileRecord{}, fmt.Errorf("inspect vendor file %q after opening: %w", relative, diagnostic.OpaqueError(err))
	}
	if current.Mode()&fs.ModeSymlink != 0 || !current.Mode().IsRegular() || !os.SameFile(opened, current) {
		return vendorFileRecord{}, diagnostic.WithAdvice(fmt.Errorf("vendor file %q changed while being opened", relative), "keep it stable and retry")
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return vendorFileRecord{}, fmt.Errorf("hash vendor file %q: %w", relative, diagnostic.OpaqueError(err))
	}
	openedAfter, err := file.Stat()
	if err != nil {
		return vendorFileRecord{}, fmt.Errorf("inspect opened vendor file %q after hashing: %w", relative, diagnostic.OpaqueError(err))
	}
	current, err = root.Lstat(relative)
	if err != nil {
		return vendorFileRecord{}, fmt.Errorf("inspect vendor file %q after hashing: %w", relative, diagnostic.OpaqueError(err))
	}
	if current.Mode()&fs.ModeSymlink != 0 || !current.Mode().IsRegular() || !os.SameFile(openedAfter, current) || vendorMetadataChanged(opened, openedAfter) || vendorMetadataChanged(openedAfter, current) {
		return vendorFileRecord{}, diagnostic.WithAdvice(fmt.Errorf("vendor file %q changed while being hashed", relative), "keep it stable and retry")
	}
	mode := packagemode.Normalize(current.Mode())
	return vendorFileRecord{path: relative, mode: mode, size: current.Size(), hash: hex.EncodeToString(digest.Sum(nil))}, nil
}

func verifyVendorHashRoot(rootName string, root *os.Root, expected fs.FileInfo) error {
	opened, err := root.Open(".")
	if err != nil {
		return fmt.Errorf("open vendor root for verification: %w", diagnostic.OpaqueError(err))
	}
	openedInfo, statErr := opened.Stat()
	closeErr := opened.Close()
	if statErr != nil || closeErr != nil {
		return fmt.Errorf("inspect vendor root: %w", errors.Join(diagnostic.OpaqueError(statErr), diagnostic.OpaqueError(closeErr)))
	}
	current, err := os.Lstat(rootName)
	if err != nil {
		return fmt.Errorf("inspect vendor root after opening: %w", diagnostic.OpaqueError(err))
	}
	if current.Mode()&fs.ModeSymlink != 0 || !current.IsDir() || !os.SameFile(expected, openedInfo) || !os.SameFile(openedInfo, current) {
		return diagnostic.WithAdvice(fmt.Errorf("vendor root %q changed while being read", rootName), "keep it stable and retry")
	}
	return nil
}

func vendorMetadataChanged(before, after fs.FileInfo) bool {
	return before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) || before.Mode() != after.Mode()
}
