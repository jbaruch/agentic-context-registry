package dependency

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

const maxSkillDescriptor = 1 << 20

type skillNotInPackageError struct {
	slug string
}

func (err *skillNotInPackageError) Error() string       { return err.message("; ") }
func (err *skillNotInPackageError) TextMessage() string { return err.message("\n") }
func (err *skillNotInPackageError) message(separator string) string {
	return "skill " + cli.DiagnosticToken(err.slug) + " is missing" + separator + "select a commit with an exact non-root skill directory"
}

type skillArchiveEntry struct {
	path string
	kind byte
	size int64
}

func (entry skillArchiveEntry) regular() bool {
	return entry.kind == tar.TypeReg || entry.kind == tar.TypeRegA
}

// walkSkillArchive exposes logical entries after tar metadata, but charges
// the bytes below tar, including skipped files, padding and the final drain.
func walkSkillArchive(contents []byte, visit func(string, *tar.Header, *tar.Reader) error) (int64, error) {
	if len(contents) > maxArchiveBytes {
		return 0, fmt.Errorf("skill archive exceeds %d MiB compressed", maxArchiveBytes>>20)
	}
	stream, err := gzip.NewReader(bytes.NewReader(contents))
	if err != nil {
		return 0, fmt.Errorf("open skill archive: %w", diagnostic.OpaqueError(err))
	}
	defer stream.Close()
	limit := &io.LimitedReader{R: stream, N: maxExtractedBytes + 1}
	reader := tar.NewReader(limit)
	root := ""
	explicitRoot := false
	for count := 0; ; count++ {
		header, err := reader.Next()
		if err := checkArchiveStreamSize(maxExtractedBytes + 1 - limit.N); err != nil {
			return 0, err
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, fmt.Errorf("read skill archive: %w", diagnostic.OpaqueError(err))
		}
		if count >= maxArchiveEntries {
			return 0, fmt.Errorf("skill archive exceeds %d entries", maxArchiveEntries)
		}
		if isArchiveMetadata(header.Typeflag) {
			continue
		}
		wrapper, relative, err := skillArchivePath(header)
		if err != nil {
			return 0, err
		}
		if root != "" && wrapper != root {
			return 0, errors.New("skill archive must contain one repository root")
		}
		root = wrapper
		if relative == "" {
			if explicitRoot || header.Typeflag != tar.TypeDir {
				return 0, errors.New("skill archive root must be a single directory")
			}
			explicitRoot = true
			continue
		}
		if err := visit(relative, header, reader); err != nil {
			return 0, err
		}
	}
	if err := finishArchiveStream(limit, "skill"); err != nil {
		return 0, err
	}
	return maxExtractedBytes + 1 - limit.N, nil
}

func skillArchivePath(header *tar.Header) (string, string, error) {
	name := header.Name
	if header.Typeflag == tar.TypeDir {
		name = strings.TrimSuffix(name, "/")
	}
	if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\x00\\") {
		return "", "", diagnostic.WithAdvice(fmt.Errorf("unsafe skill archive path %s", cli.DiagnosticToken(name)), "use normalized relative paths")
	}
	if _, err := filepath.Localize(name); err != nil {
		return "", "", fmt.Errorf("skill archive path %s cannot be staged on this system", cli.DiagnosticToken(name))
	}
	for component := range strings.SplitSeq(name, "/") {
		if hasWindowsArchiveVolume(component) {
			return "", "", fmt.Errorf("unsafe volume in skill archive path %s", cli.DiagnosticToken(name))
		}
	}
	wrapper, relative, _ := strings.Cut(name, "/")
	return wrapper, relative, nil
}

func materializeSkillArchive(contents []byte, source, slug string) (MaterializedPackage, string, func() error, error) {
	var entries []skillArchiveEntry
	var descriptor []byte
	directory := ""
	streamBytes, err := walkSkillArchive(contents, func(relative string, header *tar.Header, reader *tar.Reader) error {
		entry := skillArchiveEntry{path: relative, kind: header.Typeflag, size: header.Size}
		entries = append(entries, entry)
		// Include implied directories. A second SKILL.md that is itself a
		// directory still makes the selection ambiguous, regardless of order.
		for start := 0; start < len(relative); {
			component, rest, _ := strings.Cut(relative[start:], "/")
			end := start + len(component)
			if component == slug && (rest == "SKILL.md" || strings.HasPrefix(rest, "SKILL.md/")) {
				if directory != "" && directory != relative[:end] {
					return diagnostic.WithAdvice(fmt.Errorf("multiple skill directories match %s", cli.DiagnosticToken(slug)), "select a commit with one exact match")
				}
				directory = relative[:end]
				if rest == "SKILL.md" && entry.regular() && header.Size >= 0 && header.Size <= maxSkillDescriptor {
					content, err := io.ReadAll(reader)
					if err != nil {
						return fmt.Errorf("read skill descriptor: %w", diagnostic.OpaqueError(err))
					}
					descriptor = content
				}
			}
			start = end + 1
		}
		return nil
	})
	if err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	if directory == "" {
		return MaterializedPackage{}, "", nil, &skillNotInPackageError{slug: slug}
	}
	if descriptor == nil {
		return MaterializedPackage{}, "", nil, errors.New("selected SKILL.md must be a regular file of at most 1 MiB")
	}
	values, _, err := adapter.ParseFrontmatter(descriptor, "selected skill")
	name, _ := values["name"].(string)
	description, _ := values["description"].(string)
	if err != nil || name != slug || strings.TrimSpace(description) == "" {
		return MaterializedPackage{}, "", nil, fmt.Errorf("selected SKILL.md must declare the name %s and a nonblank string description", cli.DiagnosticToken(slug))
	}
	files, err := selectedSkillFiles(entries, directory)
	if err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	return stageSkillFiles(contents, source, manifest.SkillArtifact{ID: slug, Path: directory}, files, streamBytes)
}

func selectedSkillFiles(entries []skillArchiveEntry, directory string) ([]skillArchiveEntry, error) {
	seen := make(map[string]bool)
	occupied := make(manifest.DistributionPaths)
	var files []skillArchiveEntry
	for _, entry := range entries {
		remainder, target := entry.path, directory
		related := true
		for remainder != "" && target != "" {
			var actual, want string
			actual, remainder, _ = strings.Cut(remainder, "/")
			want, target, _ = strings.Cut(target, "/")
			if actual != want {
				if manifest.PortableComponentKey(actual) == manifest.PortableComponentKey(want) {
					return nil, fmt.Errorf("skill archive path %s aliases the selected directory or an ancestor", cli.DiagnosticToken(entry.path))
				}
				related = false
				break
			}
		}
		if !related {
			continue
		}
		if seen[entry.path] {
			return nil, fmt.Errorf("skill archive repeats path %s", cli.DiagnosticToken(entry.path))
		}
		seen[entry.path] = true
		isDir := entry.kind == tar.TypeDir
		if !isDir && (!entry.regular() || remainder == "") {
			return nil, diagnostic.WithAdvice(fmt.Errorf("invalid entry type at %s", cli.DiagnosticToken(entry.path)), "use directories and regular skill files")
		}
		if err := occupied.Add(entry.path, isDir); err != nil {
			return nil, manifest.ConsumerError(err)
		}
		if !isDir {
			files = append(files, entry)
		}
	}
	return files, nil
}

// Metadata is complete before staging. Each effective file size must fit in
// the remaining logical budget even when tar supplies bytes independently of gzip.
func stageSkillFiles(contents []byte, source string, skill manifest.SkillArtifact, files []skillArchiveEntry, streamBytes int64) (_ MaterializedPackage, _ string, _ func() error, err error) {
	if err := checkArchiveStreamSize(streamBytes); err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	remaining := int64(maxExtractedBytes)
	inventory := make(map[string]bool, len(files))
	var paths []string
	for _, file := range files {
		if file.size < 0 || file.size > remaining {
			return MaterializedPackage{}, "", nil, fmt.Errorf("selected skill files exceed the %d MiB logical size budget", maxExtractedBytes>>20)
		}
		remaining -= file.size
		inventory[file.path] = true
		paths = append(paths, file.path)
	}

	root, err := os.MkdirTemp("", "acr-skill-*")
	if err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("create skill staging directory: %w", diagnostic.PathCause(err))
	}
	remove := func() error { return diagnostic.OpaqueError(os.RemoveAll(root)) }
	defer func() {
		if err != nil {
			err = errors.Join(err, remove())
		}
	}()
	_, err = walkSkillArchive(contents, func(relative string, header *tar.Header, reader *tar.Reader) error {
		if !inventory[relative] {
			return nil
		}
		return extractRegularFile(filepath.Join(root, filepath.FromSlash(relative)), relative, header, reader)
	})
	if err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	value := manifest.Manifest{
		SchemaVersion: manifest.CurrentSchemaVersion,
		Name:          source,
		Artifacts:     manifest.Artifacts{Skills: []manifest.SkillArtifact{skill}},
	}
	if err := manifest.ValidateArtifactsAt(root, value); err != nil {
		return MaterializedPackage{}, "", nil, fmt.Errorf("validate selected skill: %w", manifest.ConsumerError(err))
	}
	hash, err := hashFileInventory(root, paths)
	if err != nil {
		return MaterializedPackage{}, "", nil, err
	}
	return MaterializedPackage{Root: root, Manifest: value}, hash, remove, nil
}
