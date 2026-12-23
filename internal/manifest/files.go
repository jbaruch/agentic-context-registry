package manifest

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/nativepath"
	"github.com/jbaruch/agentic-context-registry/internal/tarball"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// ListFiles returns the provider's leaf paths for one validated declaration.
// Directory requests select descendants. An absent required leaf returns no
// paths, so selection retains the authored declaration for local diagnostics.
// The (".", true) query returns package-root leaves for implicit license selection;
// providers may return descendants, which selection ignores for this query.
type ListFiles func(relative string, wantDirectory bool) ([]string, error)

// ContentFiles returns the historical v1 content-hash closure: the manifest and
// declared artifacts, less excluded skill files. Implicit root licenses belong
// only to the distribution.
func ContentFiles(root string, value Manifest) ([]string, error) {
	if err := Validate(root, value); err != nil {
		return nil, err
	}
	return collectContentFilesFS(os.DirFS(root), value, Filename)
}

// LoadListed validates only provider-selected local files and returns their
// distribution inventory. A nil provider preserves the full filesystem walk.
func LoadListed(root string, list ListFiles) (Manifest, []string, error) {
	contents, err := readManifest(root)
	if err != nil {
		return Manifest{}, nil, err
	}
	value, err := decodeManifest(contents, root)
	if err != nil {
		return Manifest{}, nil, err
	}
	if list != nil {
		// Use one inventory per declaration for both local checks and the
		// returned distribution, even if the worktree changes during loading.
		provider := list
		type selection struct {
			path      string
			directory bool
		}
		inventory := map[selection][]string{}
		list = func(relative string, directory bool) ([]string, error) {
			key := selection{relative, directory}
			if paths, found := inventory[key]; found {
				return paths, nil
			}
			paths, err := provider(relative, directory)
			if err != nil {
				return nil, err
			}
			inventory[key] = paths
			return paths, nil
		}
	}
	if err := validateFS(os.DirFS(root), value, true, list); err != nil {
		return Manifest{}, nil, err
	}
	if list == nil {
		files, err := collectPackageFilesFS(os.DirFS(root), value)
		return value, files, err
	}
	files, err := SelectListed(value, list, func(name string) (fs.FileMode, error) {
		info, err := fs.Lstat(os.DirFS(root), name)
		if err != nil {
			return 0, diagnostic.OpaqueError(err)
		}
		return info.Mode(), nil
	})
	return value, files, err
}

// SelectListed applies declarations and implicit root-license inclusion, exact
// deduplication and ordering. Callers validate the manifest before selection.
func SelectListed(value Manifest, list ListFiles, modeOf func(string) (fs.FileMode, error)) ([]string, error) {
	files := map[string]struct{}{}
	selectPath := func(relative string, directory bool) error {
		paths, err := list(relative, directory)
		if err != nil {
			return err
		}
		if !directory && len(paths) == 0 {
			paths = []string{relative}
		}
		for _, name := range paths {
			if !directory || !value.Excluded(name) {
				files[name] = struct{}{}
			}
		}
		return nil
	}
	if err := selectPath(Filename, false); err != nil {
		return nil, err
	}
	for _, rule := range value.Artifacts.Rules {
		if err := selectPath(rule.Path, false); err != nil {
			return nil, err
		}
	}
	for _, script := range value.Artifacts.Scripts {
		if err := selectPath(script.Path, false); err != nil {
			return nil, err
		}
	}
	for _, hook := range value.Artifacts.Hooks {
		if err := selectPath(hook.Path, false); err != nil {
			return nil, err
		}
	}
	for _, skill := range value.Artifacts.Skills {
		if err := selectPath(skill.Path, true); err != nil {
			return nil, err
		}
		if err := selectPath(path.Join(skill.Path, "SKILL.md"), false); err != nil {
			return nil, err
		}
	}
	licenses, err := list(".", true)
	if err != nil {
		return nil, err
	}
	for _, name := range licenses {
		license, err := CheckRootLicense(name, modeOf)
		if err != nil {
			return nil, err
		}
		if license {
			files[name] = struct{}{}
		}
	}
	result := make([]string, 0, len(files))
	for file := range files {
		result = append(result, file)
	}
	sort.Strings(result)
	if err := ValidateDistributionPaths(result); err != nil {
		return nil, err
	}
	return result, nil
}

// PlannedPackageFiles selects the same distribution files before manifest creation.
func PlannedPackageFiles(root string, value Manifest) ([]string, error) {
	return PlannedPackageFilesFS(os.DirFS(root), value)
}

// PlannedPackageFilesFS validates and walks the caller's opened package image.
func PlannedPackageFilesFS(packageFS fs.FS, value Manifest) ([]string, error) {
	if err := ValidatePlannedFS(packageFS, value); err != nil {
		return nil, err
	}
	return collectPackageFilesFS(packageFS, value)
}

func collectPackageFilesFS(packageFS fs.FS, value Manifest) ([]string, error) {
	files, err := collectContentFilesFS(packageFS, value, Filename)
	if err != nil {
		return nil, err
	}
	entries, err := fs.ReadDir(packageFS, ".")
	if err != nil {
		return nil, fmt.Errorf("list package root for licenses: %w", diagnostic.OpaqueError(err))
	}
	selected := make(map[string]struct{}, len(files))
	for _, name := range files {
		selected[name] = struct{}{}
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			names = append(names, entry.Name())
		}
	}
	for _, name := range names {
		license, err := CheckRootLicense(name, func(name string) (fs.FileMode, error) {
			info, err := fs.Lstat(packageFS, name)
			if err != nil {
				return 0, diagnostic.OpaqueError(err)
			}
			return info.Mode(), nil
		})
		if err != nil {
			return nil, err
		}
		if license {
			if _, exists := selected[name]; !exists {
				files = append(files, name)
			}
		}
	}

	sort.Strings(files)
	if err := ValidateDistributionPaths(files); err != nil {
		return nil, err
	}
	return files, nil
}

// IsRootLicense reports the exact package-root names included implicitly.
func IsRootLicense(name string) bool {
	switch name {
	case "LICENSE", "LICENSE.md", "LICENSE.txt", "LICENCE", "LICENCE.md", "LICENCE.txt",
		"COPYING", "COPYING.md", "COPYING.txt", "UNLICENSE", "UNLICENSE.md", "UNLICENSE.txt":
		return true
	}
	return false
}

// CheckRootLicense checks metadata only for an implicitly selected root license.
func CheckRootLicense(name string, modeOf func(string) (fs.FileMode, error)) (bool, error) {
	if !IsRootLicense(name) {
		return false, nil
	}
	mode, err := modeOf(name)
	code := CodeInvalidArtifactType
	var issue ValidationError
	switch {
	case errors.Is(err, fs.ErrNotExist):
		code = CodePathNotFound
		issue = validationErrorf(code, name, "root license %q is missing\nACR automatically includes root license files\nrestore the file or commit its deletion before retrying", name)
	case err != nil:
		issue = validationErrorf(code, name, "cannot inspect root license %q: %v\nACR automatically includes root license files\nmake the file accessible before retrying", name, err)
	case mode&fs.ModeSymlink != 0:
		issue = validationErrorf(code, name, "root license %q is a symbolic link\nACR automatically includes root license files\nreplace it with a regular-file copy or rename it to a name outside the supported root license allowlist", name)
	case !mode.IsRegular():
		issue = validationErrorf(code, name, "root license %q is not a regular file\nACR automatically includes root license files\nreplace it with a regular file or rename it to a name outside the supported root license allowlist", name)
	default:
		return true, nil
	}
	return false, &ValidationErrors{Issues: []ValidationError{issue}}
}

// ValidateDistributionPaths rejects lexical violations and collisions under
// canonical normalization and Unicode full case folding. It compares leaves
// and their ancestors without changing the original names.
func ValidateDistributionPaths(paths []string) error {
	ordered := append([]string(nil), paths...)
	sort.Strings(ordered)
	occupied := make(DistributionPaths)
	for _, leaf := range slices.Compact(ordered) {
		if err := occupied.Add(leaf, false); err != nil {
			return err
		}
	}
	return nil
}

type distributionEntry struct {
	name     string
	children DistributionPaths // nil for a file
}

// DistributionPaths indexes the children of one directory by their portable names.
type DistributionPaths map[string]distributionEntry

// Add checks an entry and its implicit parent directories against earlier entries.
func (occupied DistributionPaths) Add(leaf string, directory bool) error {
	invalid := func(reason string) error {
		return &ValidationErrors{Issues: []ValidationError{validationErrorf(CodeInvalidPath, leaf,
			"distribution path %q %s\nrename the conflicting or unsafe source path and update its declarations before retrying", leaf, reason)}}
	}
	if err := tarball.ValidateName(leaf); err != nil {
		return invalid(err.Error())
	}
	if err := nativepath.Validate(leaf, "package distribution"); err != nil {
		return invalid(err.Error())
	}
	for start := 0; start < len(leaf); {
		name, _, hasChild := strings.Cut(leaf[start:], "/")
		isDir := hasChild || directory
		key := PortableComponentKey(name)
		entry, exists := occupied[key]
		if !exists {
			// Retain only this component, even when the strings slice a longer path.
			entry.name = strings.Clone(name)
			if isDir {
				entry.children = make(DistributionPaths)
			}
			occupied[strings.Clone(key)] = entry
		} else if entry.name != name || (entry.children != nil) != isDir {
			return invalid(fmt.Sprintf("occupies %q, which conflicts with %q under canonical normalization and Unicode full case folding (including file/directory occupancy)", leaf[:start+len(name)], leaf[:start]+entry.name))
		}
		occupied = entry.children
		start += len(name) + 1
	}
	return nil
}

// PortableComponentKey compares one path component using the distribution's
// normalization and case-folding rules, without changing the staged spelling.
func PortableComponentKey(name string) string {
	// Go's simple-fold tables cover case pairs newer than x/text's tables.
	simple := strings.Map(func(r rune) rune {
		representative := r
		for next := unicode.SimpleFold(r); next != r; next = unicode.SimpleFold(next) {
			if next < representative {
				representative = next
			}
		}
		return representative
	}, norm.NFD.String(name))
	return norm.NFC.String(cases.Fold().String(simple))
}

func collectContentFilesFS(packageFS fs.FS, value Manifest, filename string) ([]string, error) {
	files := map[string]struct{}{filename: {}}
	for _, rule := range value.Artifacts.Rules {
		files[rule.Path] = struct{}{}
	}
	for _, script := range value.Artifacts.Scripts {
		files[script.Path] = struct{}{}
	}
	for _, hook := range value.Artifacts.Hooks {
		files[hook.Path] = struct{}{}
	}
	for _, skill := range value.Artifacts.Skills {
		skillFiles, err := collectSkillFilesFS(packageFS, skill.Path)
		if err != nil {
			return nil, err
		}
		for _, skillFile := range skillFiles {
			if !value.Excluded(skillFile) {
				files[skillFile] = struct{}{}
			}
		}
		files[path.Join(skill.Path, "SKILL.md")] = struct{}{}
	}

	result := make([]string, 0, len(files))
	for file := range files {
		result = append(result, file)
	}
	sort.Strings(result)
	return result, nil
}

func collectSkillFiles(root, relative string) ([]string, error) {
	return collectSkillFilesFS(os.DirFS(root), relative)
}

func collectSkillFilesFS(packageFS fs.FS, relative string) ([]string, error) {
	var files []string
	err := fs.WalkDir(packageFS, relative, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return fmt.Errorf("walk skill directory %s: %w", diagnostic.Token(current), diagnostic.PathCause(walkErr))
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			return diagnostic.WithAdvice(fmt.Errorf("skill %s contains symbolic link %s", diagnostic.Token(relative), diagnostic.Token(current)), "replace it with a regular file or directory")
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("inspect skill entry %s: %w", diagnostic.Token(current), diagnostic.PathCause(err))
		}
		if !info.Mode().IsRegular() {
			return diagnostic.WithAdvice(fmt.Errorf("skill %s contains non-regular file %s", diagnostic.Token(relative), diagnostic.Token(current)), "keep only regular files and directories")
		}
		files = append(files, current)
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}
