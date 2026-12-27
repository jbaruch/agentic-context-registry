package adapter

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const (
	claudeInstructionAlias  = "CLAUDE.md"
	claudeNestedInstruction = ".claude/CLAUDE.md"
)

const (
	CodeInvalidNativeEvent    = "invalid_native_event"
	CodeMalformedFrontmatter  = "malformed_frontmatter"
	CodeInvalidSkillTree      = "invalid_skill_tree"
	CodeInvalidExecutableMode = "invalid_executable_mode"
)

// NativeValidationError is an adapter-owned validation failure with a stable
// machine-readable code.
type NativeValidationError struct {
	Code    string
	Message string
	text    string
}

func (err *NativeValidationError) Error() string {
	return err.Code + ": " + err.Message
}

// TextMessage keeps the line breaks of the NativeError format.
func (err *NativeValidationError) TextMessage() string {
	if err.text == "" {
		return ""
	}
	return diagnostic.Escape(err.Code) + ": " + err.text
}

// NativeError constructs a stable native validation error. A line break in
// format separates a cause from its remedy, which Message joins with "; ".
func NativeError(code, format string, args ...any) error {
	return &NativeValidationError{Code: code, Message: diagnostic.Messagef(false, format, args...), text: diagnostic.Textf(format, args...)}
}

// NativeArtifactName returns the native directory name for one package artifact.
func NativeArtifactName(source, artifactID string) (string, error) {
	return NativeArtifactFilename(source, artifactID, "")
}

// NativeArtifactFilename bounds selected GitHub and public registry names, including their suffix.
func NativeArtifactFilename(source, artifactID, suffix string) (string, error) {
	scheme, identity, hasScheme := strings.Cut(source, ":")
	owner, repository, found := strings.Cut(identity, "/")
	if !hasScheme || scheme == "" || !found || owner == "" || repository == "" || strings.Contains(repository, "/") {
		return "", fmt.Errorf("source %q must use scheme:owner/repository syntax", source)
	}
	var name string
	compactPrefix := "acr____"
	if scheme == "skills-sh" {
		selection := packageref.SkillsSHSource.FindStringSubmatch(source)
		if selection == nil {
			return "", fmt.Errorf("source %q must use skills-sh:owner/repository#slug", source)
		}
		compactPrefix = "acr____skills-sh__"
		name = compactPrefix + owner + "__" + selection[2] + "__" + selection[3] + "__" + artifactID + suffix
	} else if bare, plugin, selected := strings.Cut(repository, "#"); selected {
		if scheme != "github" || bare == "" || plugin == "" {
			return "", fmt.Errorf("source %q must use github:owner/repository#plugin to select a plugin", source)
		}
		name = "acr___" + owner + "__" + bare + "__" + plugin + "__" + artifactID + suffix
	} else if scheme == "npm" {
		// Four underscores followed by npm distinguish this from selected
		// GitHub names and compact names (which start with a hex digest).
		name = "acr____npm__" + owner + "__" + repository + "__" + artifactID + suffix
	} else if scheme == "tessl" {
		if !packageref.TesslSource.MatchString(source) {
			return "", fmt.Errorf("source %q must use tessl:workspace/package", source)
		}
		compactPrefix = "acr____tessl__"
		name = compactPrefix + owner + "__" + repository + "__" + artifactID + suffix
	} else {
		return "acr__" + owner + "__" + repository + "__" + artifactID + suffix, nil
	}
	if len(name) > realize.MaxNativeComponentBytes {
		digest := sha256.Sum256([]byte(source + "\x00" + artifactID))
		return fmt.Sprintf("%s%x%s", compactPrefix, digest, suffix), nil
	}
	return name, nil
}

// PackageFile is one regular source file beneath an artifact tree.
type PackageFile struct {
	Path    string
	Content []byte
	Mode    fs.FileMode
}

// ReadPackageFile reads one regular package file without following a leaf
// symlink or accepting a special file.
func ReadPackageFile(pkg Package, filename string) (PackageFile, error) {
	info, err := fs.Stat(pkg.Root, filename)
	if err != nil {
		return PackageFile{}, err
	}
	if !info.Mode().IsRegular() {
		return PackageFile{}, fmt.Errorf("package path %q must be a regular file", filename)
	}
	content, err := fs.ReadFile(pkg.Root, filename)
	if err != nil {
		return PackageFile{}, err
	}
	return PackageFile{Path: filename, Content: content, Mode: info.Mode()}, nil
}

// ReadPackageTree returns every regular file beneath root that the manifest
// does not exclude, in POSIX lexical order. Symlinks and special entries fail
// closed.
func ReadPackageTree(pkg Package, root string) ([]PackageFile, error) {
	var result []PackageFile
	err := fs.WalkDir(pkg.Root, root, func(filename string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("package tree %q contains symlink %q", root, filename)
		}
		if entry.IsDir() {
			return nil
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("package tree %q contains special entry %q", root, filename)
		}
		if pkg.Manifest.Excluded(filename) {
			return nil
		}
		content, err := fs.ReadFile(pkg.Root, filename)
		if err != nil {
			return err
		}
		result = append(result, PackageFile{Path: filename, Content: content, Mode: info.Mode()})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Path < result[right].Path })
	return result, nil
}

// ExistingEvidence returns sorted regular-file and directory evidence. Missing
// paths are ignored; every other snapshot error is returned. A project-root
// CLAUDE.md symlink that resolves to an in-project regular file is evidence
// for the file's own path; the symlink is not followed by ReadFile.
func ExistingEvidence(snapshot Snapshot, files, directories []string) ([]string, error) {
	var evidence []string
	for _, filename := range files {
		observed, alias, err := readInstructionCandidate(snapshot, filename)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("inspect detection evidence %q: %w", filename, err)
		}
		if alias != "" || observed.Mode.IsRegular() {
			evidence = append(evidence, filename)
		}
	}
	directorySnapshot, supportsDirectories := snapshot.(DirectorySnapshot)
	if supportsDirectories {
		for _, directory := range directories {
			_, err := directorySnapshot.ReadDir(directory)
			if err == nil {
				evidence = append(evidence, directory+"/")
				continue
			}
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("inspect detection evidence %q: %w", directory, err)
			}
		}
	}
	sort.Strings(evidence)
	return evidence, nil
}

// symlinkClassifier is implemented by the production root snapshot. Test
// snapshots that cannot see a symlink as a symlink keep ReadFile's result.
type symlinkClassifier interface {
	classifySymlink(filename string) (isSymlink bool, resolved string, err error)
}

// readInstructionCandidate reads one detection or instruction-root path.
// The supported Claude instruction symlinks return their real file path
// inside the project. Other instruction symlinks stay refused.
func readInstructionCandidate(project Snapshot, filename string) (ObservedFile, string, error) {
	if classifier, ok := project.(symlinkClassifier); ok {
		isLink, resolved, linkErr := classifier.classifySymlink(filename)
		if linkErr != nil && !isLink {
			return ObservedFile{}, "", linkErr
		}
		if isLink {
			if (filename == claudeInstructionAlias || filename == claudeNestedInstruction) && linkErr == nil && acceptedInstructionAlias(resolved) {
				return ObservedFile{}, resolved, nil
			}
			var refusal *NonRegularFileError
			// classifySymlink already wrapped the reason with the path and target.
			if errors.As(linkErr, &refusal) && refusal.Path == filename && refusal.Target != "" {
				return ObservedFile{}, "", linkErr
			}
			target := resolved
			if refusal != nil && refusal.Target != "" {
				target = refusal.Target
			}
			if linkErr != nil && target == "" && refusal == nil {
				return ObservedFile{}, "", linkErr
			}
			return ObservedFile{}, "", &NonRegularFileError{Path: filename, Target: target}
		}
	}
	observed, err := project.ReadFile(filename)
	return observed, "", err
}

// acceptedInstructionAlias rejects a resolved path that is not a project-relative
// regular-file path. Classification already enforces this; the check is the backstop
// before that path is used as an instruction root.
func acceptedInstructionAlias(resolved string) bool {
	if resolved == "" || resolved == "." || resolved == ".." || path.IsAbs(resolved) {
		return false
	}
	if strings.HasPrefix(resolved, "../") || strings.Contains(resolved, "/../") || strings.HasSuffix(resolved, "/..") {
		return false
	}
	return resolved == path.Clean(resolved)
}

// MatchInstructionSpelling binds an already resolved native include to its
// on-disk name under the opened project. This is metadata-only: callers still
// read the returned path through the snapshot.
func (snapshot *RootSnapshot) MatchInstructionSpelling(nativeRoot, filename string) (string, error) {
	confinedRoot, err := snapshot.root.Stat(".")
	if err != nil {
		return "", err
	}
	nativeInfo, err := os.Stat(nativeRoot)
	if err != nil {
		return "", err
	}
	if !os.SameFile(confinedRoot, nativeInfo) {
		return "", errors.New("include project directory changed during inspection")
	}
	if err := realize.ValidateTargetPath(filename); err != nil {
		return "", err
	}
	nativeLeaf, err := os.Lstat(filepath.Join(nativeRoot, filepath.FromSlash(filename)))
	if err != nil {
		return "", err
	}
	resolved, err := snapshot.observedInstructionSpelling(filename, nativeLeaf)
	if err != nil {
		return "", err
	}
	if err := realize.ValidateTargetLocation(snapshot.root, resolved); err != nil {
		return "", err
	}
	return resolved, nil
}

// observedInstructionSpelling prefers exact entries. A non-exact component
// needs exactly one case-equivalent entry and matching rooted metadata. A
// hardlink elsewhere does not establish the spelling of a directory entry.
func (snapshot *RootSnapshot) observedInstructionSpelling(filename string, expected fs.FileInfo) (string, error) {
	if err := realize.ValidateTargetPath(filename); err != nil {
		return "", err
	}
	directory := "."
	components := strings.Split(filename, "/")
	for index, component := range components {
		entries, err := snapshot.ReadDir(directory)
		if err != nil {
			return "", err
		}
		var stored string
		matches := 0
		for _, entry := range entries {
			name := path.Base(entry.Path)
			if name == component {
				stored, matches = name, 1
				break
			}
			if strings.EqualFold(name, component) {
				stored = name
				matches++
			}
		}
		if matches != 1 {
			return "", diagnostic.WithAdvice(fmt.Errorf("path %q has no unique on-disk spelling for %q", filename, component), "use the exact directory-entry name")
		}
		actual := path.Join(directory, stored)
		info, err := snapshot.root.Lstat(actual)
		if err != nil {
			return "", err
		}
		leaf := index == len(components)-1
		if (!leaf && !info.IsDir()) || (leaf && !info.Mode().IsRegular()) {
			return "", diagnostic.WithAdvice(fmt.Errorf("path %q needs ordinary directories and a regular file", filename), fmt.Sprintf("inspect %q", actual))
		}
		if leaf && expected != nil && (!expected.Mode().IsRegular() || !os.SameFile(expected, info)) {
			return "", fmt.Errorf("instruction target %q changed during inspection", filename)
		}
		if stored != component {
			written, err := snapshot.root.Lstat(path.Join(directory, component))
			if err != nil {
				return "", err
			}
			if !os.SameFile(written, info) {
				return "", diagnostic.WithAdvice(fmt.Errorf("path %q does not match the on-disk entry %q", filename, actual), "use its exact spelling")
			}
		}
		directory = actual
	}
	return directory, nil
}

// classifySymlink resolves the project-root CLAUDE.md link or a regular
// .claude/CLAUDE.md under a linked .claude directory. It never reads through
// these aliases. Other paths keep the existing no-symlink-parent boundary.
func (snapshot *RootSnapshot) classifySymlink(filename string) (isSymlink bool, resolved string, err error) {
	link := filename
	if filename == claudeNestedInstruction {
		parent, err := snapshot.root.Lstat(".claude")
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, "", err
		}
		if err == nil && parent.Mode()&fs.ModeSymlink != 0 {
			link = ".claude"
		}
	}
	linkedParent := link != filename
	var info fs.FileInfo
	if !linkedParent {
		if err := realize.ValidateParentDirectories(snapshot.root, filename); err != nil {
			return false, "", err
		}
		info, err = snapshot.root.Lstat(filename)
		if errors.Is(err, fs.ErrNotExist) {
			return false, "", nil
		}
		if err != nil {
			return false, "", err
		}
		if info.Mode()&fs.ModeSymlink == 0 {
			return false, "", nil
		}
	}

	// A missing link target is a refusal, not an absent instruction root.
	target := link
	defer func() {
		if err == nil || !isSymlink {
			return
		}
		cause := symlinkEvalError(err)
		remedy := "replace the link with a regular file"
		if filename == claudeInstructionAlias {
			remedy = "point project-root CLAUDE.md to a regular file inside the project"
		} else if linkedParent {
			cause = fmt.Errorf("parent %q must be a directory inside the project or a symlink to one: %w", link, cause)
			remedy = "point .claude to a directory inside the project with a regular CLAUDE.md"
		}
		err = diagnostic.WithAdvice(fmt.Errorf("%w: %w", &NonRegularFileError{Path: filename, Target: target}, cause), fmt.Sprint(remedy))
	}()
	raw, err := snapshot.root.Readlink(link)
	if err != nil {
		return true, "", err
	}
	target = raw
	if filename != claudeInstructionAlias && !linkedParent {
		return true, "", errors.New("symlinks are not supported at this instruction host")
	}

	project, err := filepath.Abs(snapshot.root.Name())
	if err != nil {
		return true, "", err
	}
	project, err = filepath.EvalSymlinks(project)
	if err != nil {
		return true, "", err
	}
	alias := filepath.Join(project, filename)
	if !linkedParent {
		// Stat enforces the OS's symlink and non-directory traversal limits.
		info, err = os.Stat(alias)
		if err != nil {
			return true, "", err
		}
		if !info.Mode().IsRegular() {
			return true, "", errSymlinkNotRegular
		}
	}
	canonical, err := filepath.EvalSymlinks(filepath.Join(project, link))
	if err != nil {
		return true, "", err
	}
	if linkedParent {
		canonical = filepath.Join(canonical, filepath.Base(filename))
	}
	target = canonical
	rootInfo, err := snapshot.root.Stat(".")
	if err != nil {
		return true, "", err
	}
	// Containment is directory identity, not pathname spelling or leaf identity:
	// a differently cased project prefix can be inside, an outside hardlink cannot.
	relative := filepath.Base(canonical)
	for ancestor := filepath.Dir(canonical); ; ancestor = filepath.Dir(ancestor) {
		ancestorInfo, err := os.Stat(ancestor)
		if err != nil {
			return true, "", err
		}
		if os.SameFile(rootInfo, ancestorInfo) {
			break
		}
		if filepath.Dir(ancestor) == ancestor {
			return true, "", errSymlinkEscapes
		}
		relative = filepath.Join(filepath.Base(ancestor), relative)
	}
	resolved = filepath.ToSlash(relative)
	if err := realize.ValidateTargetLocation(snapshot.root, resolved); err != nil {
		return true, "", err
	}
	leaf, err := snapshot.root.Lstat(resolved)
	if linkedParent {
		// Only the parent may be linked. Compare native metadata with the
		// confined destination before publishing its path to the graph.
		var aliasErr error
		info, aliasErr = os.Lstat(alias)
		if errors.Is(err, fs.ErrNotExist) && errors.Is(aliasErr, fs.ErrNotExist) {
			return false, "", fs.ErrNotExist
		}
		if aliasErr != nil {
			return true, "", aliasErr
		}
	}
	if err != nil {
		return true, "", err
	}
	if !leaf.Mode().IsRegular() {
		return true, "", errSymlinkNotRegular
	}
	if !os.SameFile(info, leaf) {
		return true, "", errors.New("symlink target changed during inspection")
	}
	if linkedParent {
		stored, err := snapshot.observedInstructionSpelling(resolved, info)
		if err != nil {
			return true, "", err
		}
		if err := realize.ValidateTargetLocation(snapshot.root, stored); err != nil {
			return true, "", err
		}
		return true, stored, nil
	}
	// The graph and writer use directory-entry names. Refuse layouts that
	// require case-equivalent destinations rather than recovering spellings or
	// merging hardlinks, which must remain separate rename destinations.
	paths := []string{resolved}
	for _, host := range []string{"CLAUDE.md", claudeNestedInstruction, "AGENTS.md", "AGENTS.override.md"} {
		if host == claudeNestedInstruction {
			parent, err := snapshot.root.Lstat(".claude")
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				return true, "", err
			}
			if err == nil && parent.Mode()&fs.ModeSymlink != 0 {
				continue // Its own alias classification checks the resolved path.
			}
		}
		info, err := snapshot.root.Lstat(host)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return true, "", err
		}
		if info.Mode().IsRegular() {
			paths = append(paths, host)
		}
	}
	for _, filename := range paths {
		directory := "."
		for _, component := range strings.Split(filename, "/") {
			entries, err := snapshot.ReadDir(directory)
			if err != nil {
				return true, "", err
			}
			exact := false
			for _, entry := range entries {
				if path.Base(entry.Path) == component {
					exact = true
					break
				}
			}
			if !exact {
				return true, "", diagnostic.WithAdvice(fmt.Errorf("case-equivalent instruction destination spellings are unsupported: path %q component %q has no exact on-disk name", filename, component), "align on-disk native-host names and link-target spelling")
			}
			directory = path.Join(directory, component)
		}
	}
	return true, resolved, nil
}

func symlinkEvalError(err error) error {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return errSymlinkDangling
	case errors.Is(err, syscall.ENOTDIR):
		return errSymlinkNotRegular
	case errors.Is(err, syscall.ELOOP):
		return errSymlinkHops
	default:
		return err
	}
}

var (
	errSymlinkEscapes    = errors.New("symlink escapes the project")
	errSymlinkDangling   = errors.New("symlink target is missing")
	errSymlinkNotRegular = errors.New("symlink target is not a regular file")
	errSymlinkHops       = errors.New("too many symlink hops")
)

// WalkSnapshot returns the complete tree beneath root without following
// symlinked directories. A symlink is returned as an entry so validation can
// reject it with its adapter-owned error code.
func WalkSnapshot(snapshot Snapshot, root string) ([]ObservedEntry, error) {
	directorySnapshot, ok := snapshot.(DirectorySnapshot)
	if !ok {
		return nil, fmt.Errorf("snapshot does not support directory inspection")
	}
	var result []ObservedEntry
	var walk func(string) error
	walk = func(directory string) error {
		entries, err := directorySnapshot.ReadDir(directory)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			result = append(result, entry)
			if entry.Mode.IsDir() && entry.Mode&fs.ModeSymlink == 0 {
				if err := walk(entry.Path); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := walk(root); err != nil {
		return nil, err
	}
	sort.Slice(result, func(left, right int) bool { return result[left].Path < result[right].Path })
	return result, nil
}

// SourceBasename returns a package source path's POSIX basename.
func SourceBasename(sourcePath string) string { return path.Base(sourcePath) }

// SkillRebase maps an authored skill root to its native root.
type SkillRebase = packageref.SkillRebase

// SkillReferences holds the package's owned skill roots and identities.
type SkillReferences = packageref.SkillReferences

// PackageSkillReferences resolves one package's skills against a native
// skills root. Rebases are ordered longest source root first so a nested
// skill tree is matched before the ancestor containing it, and a file may
// address any skill in its own package, so every caller applies the whole
// value to every file it renders.
func PackageSkillReferences(pkg Package, nativeSkillsRoot string) (SkillReferences, error) {
	references := SkillReferences{Rebases: make([]SkillRebase, 0, len(pkg.Manifest.Artifacts.Skills))}
	for _, skill := range pkg.Manifest.Artifacts.Skills {
		name, err := NativeArtifactName(pkg.Source, skill.ID)
		if err != nil {
			return SkillReferences{}, err
		}
		references.Rebases = append(references.Rebases, SkillRebase{SourceRoot: skill.Path, NativeRoot: path.Join(nativeSkillsRoot, name)})
	}
	sort.SliceStable(references.Rebases, func(left, right int) bool {
		return len(references.Rebases[left].SourceRoot) > len(references.Rebases[right].SourceRoot)
	})
	for _, identity := range []string{pkg.Manifest.Source.TesslIdentity, pkg.Manifest.Name} {
		if identity == "" || slices.Contains(references.Identities, identity) {
			continue
		}
		references.Identities = append(references.Identities, identity)
	}
	return references, nil
}

// RebaseSkillReferences preserves the original two-root adapter boundary.
func RebaseSkillReferences(content []byte, sourceRoot, nativeRoot string) []byte {
	return packageref.RebaseSkillReferences(content, sourceRoot, nativeRoot)
}

// RebasePackageReferences rewrites supported owned package references.
func RebasePackageReferences(content []byte, references SkillReferences) []byte {
	return packageref.RebasePackageReferences(content, references)
}

// RebasePackageFileReferences selects the structured operand contracts for
// shipped Markdown and Python skill files.
func RebasePackageFileReferences(file PackageFile, references SkillReferences) []byte {
	if file.Mode&0o111 == 0 && strings.EqualFold(path.Ext(file.Path), ".md") {
		return packageref.RebaseMarkdownReferences(file.Content, references)
	}
	if path.Ext(file.Path) == ".py" {
		return packageref.RebasePythonReferences(file.Content, references)
	}
	return RebasePackageReferences(file.Content, references)
}

// RebaseMarkdownReferences applies Markdown boundaries to a rendered rule body.
func RebaseMarkdownReferences(content []byte, references SkillReferences) []byte {
	return packageref.RebaseMarkdownReferences(content, references)
}

// namespacedOutput checks the exact destination this adapter reserves for
// the artifact. A similar name in a project directory proves nothing.
func namespacedOutput(id, target string, owner OwnerRef) bool {
	root := nativeRoot(id)
	if root == "" {
		return false
	}
	if id == "cursor" && owner.Kind == ArtifactRule {
		name, err := NativeArtifactFilename(owner.Source, owner.ArtifactID, ".mdc")
		return err == nil && target == root+"/rules/"+name
	}
	name, err := NativeArtifactName(owner.Source, owner.ArtifactID)
	if err != nil {
		return false
	}
	switch owner.Kind {
	case ArtifactSkill:
		return id != "antigravity" && strings.HasPrefix(target, root+"/skills/"+name+"/")
	case ArtifactScript:
		return id != "antigravity" && id != "grok" && id != "copilot" && target == root+"/scripts/"+name+"/"+SourceBasename(owner.SourcePath)
	case ArtifactHook:
		return target == root+"/hooks/"+name+"/"+SourceBasename(owner.SourcePath)
	}
	return false
}

func nativeRoot(id string) string {
	switch id {
	case "claude-code":
		return ".claude"
	case "codex", "cursor", "grok":
		return "." + id
	case "antigravity":
		return ".agent"
	case "copilot":
		return ".github"
	}
	return ""
}

// NamespacedLedgerFile checks the native destination separately from a
// checkout receipt's path and digest before missing-lock removal.
func NamespacedLedgerFile(target string, entry realize.Entry) bool {
	if entry.ArtifactKind != realize.ArtifactFile {
		return false
	}
	name, err := NativeArtifactName(entry.Source, entry.ArtifactID)
	if err != nil {
		return false
	}
	if entry.Adapter == SharedSkillsAdapter {
		relative, ok := strings.CutPrefix(target, realize.SharedSurfaceRoot+"/"+name+"/")
		return ok && strings.HasSuffix(entry.SourcePath, "/"+relative)
	}
	for _, kind := range []ArtifactKind{ArtifactRule, ArtifactSkill, ArtifactScript, ArtifactHook} {
		owner := OwnerRef{Source: entry.Source, ArtifactID: entry.ArtifactID, SourcePath: entry.SourcePath, Kind: kind}
		if namespacedOutput(entry.Adapter, target, owner) {
			return true
		}
	}
	return false
}
