package realizeapp

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"go.yaml.in/yaml/v4"
)

type grokSkill struct {
	pkg       *adapter.Package
	artifact  manifest.SkillArtifact
	directory string
}

// Coalesce equivalent skills on Grok's own surface before rebasing package
// references. Required native IDs on another agent's surface remain distinct.
func planGrokSkills(packages []adapter.Package, layout adapter.SkillLayout) error {
	groups := map[string][]grokSkill{}
	for i := range packages {
		pkg := &packages[i]
		for _, skill := range pkg.Manifest.Artifacts.Skills {
			dir, err := adapter.NativeArtifactName(pkg.Source, skill.ID)
			if err != nil {
				return err
			}
			descriptor, err := adapter.ReadPackageFile(*pkg, path.Join(skill.Path, "SKILL.md"))
			if err != nil {
				return err
			}
			name, err := grokSkillName(path.Join(adapter.GrokSkillsRoot, dir, "SKILL.md"), descriptor.Content)
			if err != nil {
				return err
			}
			groups[name] = append(groups[name], grokSkill{pkg, skill, dir})
		}
	}
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		group := groups[name]
		if len(group) < 2 {
			continue
		}
		slices.SortFunc(group, func(a, b grokSkill) int { return cmp.Compare(a.directory, b.directory) })
		if !layout.Writes("grok") {
			return cli.Error{Code: "realization_failed", ExitCode: cli.ExitOperational, Actionable: true}.WithMessage("Grok loads both %s and %s as %q from %s. Select packages with distinct skill names or rename one of the declared skills.", group[0].directory, group[1].directory, name, layout.Tree("grok"))
		}
		for _, skill := range group[1:] {
			if skill.pkg.GrokSkillAliases == nil {
				skill.pkg.GrokSkillAliases = map[string]string{}
			}
			skill.pkg.GrokSkillAliases[skill.artifact.ID] = group[0].directory
		}
	}
	for _, name := range slices.Sorted(maps.Keys(groups)) {
		group := groups[name]
		if len(group) < 2 {
			continue
		}
		first, err := group[0].files()
		if err != nil {
			return err
		}
		for _, skill := range group[1:] {
			other, err := skill.files()
			if err != nil {
				return err
			}
			if !slices.EqualFunc(first, other, func(a, b adapter.PackageFile) bool {
				return a.Path == b.Path && a.Mode == b.Mode && bytes.Equal(a.Content, b.Content)
			}) {
				return cli.Error{Code: "realization_failed", ExitCode: cli.ExitOperational, Actionable: true}.WithMessage("Grok loads both %s and %s as %q, but their contents differ. Give the declared skills distinct names in their SKILL.md frontmatter.", group[0].directory, skill.directory, name)
			}
		}
	}
	// Grok discovers nested SKILL.md files as independent skills too.
	// Check the final tree after coalescing equivalent top-level skills.
	files, err := adapter.ProjectSkillFiles(packages, layout.Tree("grok"))
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, file := range files {
		// Any capitalization is a skill once it lands on a case-insensitive disk.
		if !strings.EqualFold(path.Base(file.Target), "SKILL.md") {
			continue
		}
		name, err := grokSkillName(file.Target, file.Content)
		if err != nil {
			return err
		}
		if prior := names[name]; prior != "" && prior != file.Target {
			return cli.Error{Code: "realization_failed", ExitCode: cli.ExitOperational, Actionable: true}.WithMessage("Grok discovers both %s and %s as %q. Give the descriptors distinct names or rename the nested SKILL.md template.", prior, file.Target, name)
		}
		names[name] = file.Target
	}
	return nil
}

func (s grokSkill) files() ([]adapter.PackageFile, error) {
	refs, err := adapter.PackageSkillReferences(*s.pkg, adapter.GrokSkillsRoot)
	if err != nil {
		return nil, err
	}
	files, err := adapter.ReadPackageTree(*s.pkg, s.artifact.Path)
	if err != nil {
		return nil, err
	}
	for i, f := range files {
		files[i].Content = adapter.RebasePackageFileReferences(f, refs)
		files[i].Path = strings.TrimPrefix(f.Path, s.artifact.Path+"/")
		if f.Mode.Perm()&0111 != 0 {
			files[i].Mode = 0755
		} else {
			files[i].Mode = 0644
		}
	}
	return files, nil
}

// Grok reads the descriptor's name even when an upgrade changes the native
// directory. Inspect every enabled project tree, including the destination.
func grokSkillCopies(root *os.Root, roots []string, skills map[string][]string, intents []realize.Intent) ([]string, error) {
	if len(roots) == 0 || len(skills) == 0 {
		return nil, nil
	}
	project := adapter.SnapshotFromRoot(root)
	planned := map[string][]byte{}
	for _, intent := range intents {
		if intent.Action == realize.ActionEnsure {
			planned[intent.Path] = intent.Content
		}
	}
	type descriptor struct{ directory, filename string }
	names := map[string]descriptor{}
	expected := map[string]bool{}
	for _, directory := range slices.Sorted(maps.Keys(skills)) {
		trees := skills[directory]
		for _, tree := range trees {
			if !slices.ContainsFunc(roots, func(root string) bool { return tree == root || strings.HasPrefix(tree, root+"/") }) {
				continue
			}
			filename := path.Join(tree, directory, "SKILL.md")
			content, ok := planned[filename]
			if !ok {
				file, err := project.ReadFile(filename)
				if err != nil {
					return nil, err
				}
				content = file.Content
			}
			name, err := grokSkillName(filename, content)
			if err != nil {
				return nil, err
			}
			expected[filename] = true
			if prior := names[name]; prior.filename != "" && prior.directory != directory {
				return nil, fmt.Errorf("Grok loads both %s and %s as %q; give the declared skills distinct names in their SKILL.md frontmatter", prior.filename, filename, name)
			}
			names[name] = descriptor{directory, filename}
		}
	}
	copies := map[string]bool{}
	walk := grokSkillWalk{root: root, planned: planned, visited: map[string]bool{}, revisitsLeft: 10_000}
	for _, tree := range roots {
		sourceTree := tree
		parent := path.Dir(tree)
		info, err := root.Lstat(parent)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		if info != nil && info.Mode()&fs.ModeSymlink != 0 {
			parent, err = skillLinkTarget(root, parent, planned, false, path.Base(tree))
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, err
			}
			sourceTree = path.Join(parent, path.Base(tree))
		}
		err = walk.directory(tree, sourceTree, map[string]bool{}, func(filename, source string) error {
			if expected[filename] {
				return nil
			}
			content, ok := planned[source]
			if !ok {
				file, err := project.ReadFile(source)
				if err != nil {
					return err
				}
				content = file.Content
			}
			dir := path.Dir(filename)
			sameID := path.Dir(dir) == tree && skills[path.Base(dir)] != nil
			name, err := grokSkillName(filename, content)
			if err != nil {
				return err
			}
			if sameID || names[name].filename != "" {
				copies[filename] = true
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return slices.Sorted(maps.Keys(copies)), nil
}

type grokSkillWalk struct {
	root         *os.Root
	planned      map[string][]byte
	visited      map[string]bool
	revisitsLeft int
}

// Follow linked directories under the project while retaining the discovery
// path in reports. An ancestor link ends that branch, while two distinct
// aliases of the same directory remain two discovery paths.
func (walk *grokSkillWalk) directory(visible, source string, ancestors map[string]bool, visit func(string, string) error) error {
	root, planned := walk.root, walk.planned
	aliasedRoot := visible != source && len(ancestors) == 0
	info, err := root.Lstat(source)
	if errors.Is(err, fs.ErrNotExist) {
		if !aliasedRoot {
			return nil
		}
	} else if err != nil {
		return err
	}
	linked := info != nil && info.Mode()&fs.ModeSymlink != 0
	if linked {
		source, err = skillLinkTarget(root, source, planned, !strings.EqualFold(path.Base(visible), "SKILL.md"), "")
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	if linked && source == "" {
		return nil
	}
	if linked || aliasedRoot {
		if ancestors[source] {
			return nil
		}
		// A linked destination exposes planned descriptors even before its
		// directory exists. A link to a descriptor can also supply SKILL.md.
		prefix := source + "/"
		if source == "." {
			prefix = ""
		}
		for filename := range planned {
			alias := visible
			if rel, ok := strings.CutPrefix(filename, prefix); ok {
				alias = path.Join(visible, rel)
			} else if filename != source {
				continue
			}
			if path.Base(alias) != "SKILL.md" {
				continue
			}
			if err := visit(alias, filename); err != nil {
				return err
			}
		}
		info, err = root.Stat(source)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	if !info.IsDir() {
		if path.Base(visible) == "SKILL.md" {
			return visit(visible, source)
		}
		return nil
	}
	if ancestors[source] {
		return nil
	}
	// Fresh directories are unlimited. Bound repeated scans through aliases
	// across all roots while keeping distinct discovery paths in the report.
	if walk.visited[source] {
		if walk.revisitsLeft == 0 {
			return fmt.Errorf("too many repeated Grok skill directories at %s; remove redundant directory links and retry", visible)
		}
		walk.revisitsLeft--
	}
	walk.visited[source] = true
	ancestors[source] = true
	defer delete(ancestors, source)
	entries, err := fs.ReadDir(root.FS(), source)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		// Grok opens SKILL.md by name, so on a case-insensitive disk any
		// spelling of that same file counts.
		if name != "SKILL.md" && strings.EqualFold(name, "SKILL.md") {
			opened, openErr := root.Lstat(path.Join(source, "SKILL.md"))
			listed, listErr := entry.Info()
			if openErr == nil && listErr == nil && os.SameFile(opened, listed) {
				name = "SKILL.md"
			}
		}
		if !entry.IsDir() && entry.Type()&fs.ModeSymlink == 0 && name != "SKILL.md" {
			continue
		}
		if err := walk.directory(path.Join(visible, name), path.Join(source, name), ancestors, visit); err != nil {
			return err
		}
	}
	return nil
}

var grokFieldName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)
var grokMappingSeparator = regexp.MustCompile(`:[ \t]`)
var grokHintArguments = regexp.MustCompile(`^\[[^\[\]]+\](?:[ \t]+\[[^\[\]]+\])+(?:[ \t]+#[^\r\n]*)?$`)
var grokSkillSeparators = regexp.MustCompile(`[^a-z0-9]+`)

// Grok accepts plain text containing mapping separators and bracketed
// argument hints. Quote those values for YAML without changing the file.
func grokMetadataLine(line []byte) []byte {
	key, value, found := bytes.Cut(line, []byte(":"))
	if !found || !grokFieldName.Match(key) || string(key) == "name" || len(value) == 0 || value[0] != ' ' && value[0] != '\t' {
		return line
	}
	value = bytes.TrimSpace(value)
	if string(key) != "argument-hint" || !grokHintArguments.Match(value) {
		if !grokMappingSeparator.Match(value) {
			return line
		}
		// Keep quoted, structured and tagged YAML intact. Only plain
		// scalars become text when the mapping separators are masked.
		var probe yaml.Node
		if err := yaml.Unmarshal(grokMappingSeparator.ReplaceAllLiteral(value, []byte("꞉ ")), &probe); err != nil ||
			len(probe.Content) != 1 || probe.Content[0].Kind != yaml.ScalarNode || probe.Content[0].Style != 0 {
			return line
		}
	}
	return []byte(string(key) + ": " + strconv.Quote(string(value)))
}

var grokHeaderEnd = regexp.MustCompile(`(?m)^---[ \t]*\r?$`)

func grokMetadataName(header []byte) (string, error) {
	end := grokHeaderEnd.FindIndex(header)
	if end == nil {
		return "", errors.New("frontmatter has no closing marker")
	}
	header = header[:end[0]]
	var metadata struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal(header, &metadata); err != nil {
		var document bytes.Buffer
		for line := range bytes.Lines(header) {
			document.Write(grokMetadataLine(bytes.TrimRight(line, "\r\n")))
			document.WriteByte('\n')
		}
		if err := yaml.Unmarshal(document.Bytes(), &metadata); err != nil {
			return "", err
		}
	}
	return metadata.Name, nil
}

func grokSkillName(filename string, content []byte) (string, error) {
	normalize := func(value string) string {
		return strings.Trim(grokSkillSeparators.ReplaceAllString(strings.ToLower(value), "-"), "-")
	}
	// Grok ignores space before the header and after either marker.
	first, header, _ := bytes.Cut(bytes.TrimSpace(content), []byte("\n"))
	if bytes.Equal(bytes.TrimRight(first, " \t\r"), []byte("---")) {
		name, err := grokMetadataName(header)
		if err != nil {
			return "", cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Cause: err, Actionable: true}.WithMessage("cannot verify Grok skill name in %s: %v; correct the YAML frontmatter and retry", filename, err)
		}
		if normalized := normalize(name); normalized != "" && len(normalized) <= 64 {
			return normalized, nil
		}
	}
	return normalize(path.Base(path.Dir(filename))), nil
}

func skillLinkTarget(root *os.Root, filename string, planned map[string][]byte, ignoreExternalFile bool, child string) (string, error) {
	project, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return "", err
	}
	created := map[string]bool{}
	for filename := range planned {
		file := filepath.Join(project, filename)
		created[file] = false
		for p := filepath.Dir(file); p != project; p = filepath.Dir(p) {
			created[p] = true
		}
	}
	link := filepath.Join(project, filename)
	target, err := filepath.EvalSymlinks(link)
	if errors.Is(err, fs.ErrNotExist) && len(created) > 0 {
		// Bound all expansions for this lookup, including repeated completed links.
		remaining := 40
		target, err = plannedSkillLink(link, created, &remaining)
	}
	if err != nil {
		return "", err
	}
	target, err = plannedSkillSpelling(target, created)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(project, target)
	if err != nil || !filepath.IsLocal(rel) {
		if child != "" {
			filename = path.Join(filename, child)
			external := filepath.Join(target, child)
			_, err := os.Stat(external)
			if errors.Is(err, fs.ErrNotExist) {
				if _, willCreate := created[filepath.Join(project, filename)]; !willCreate {
					remaining := 40
					_, err = plannedSkillLink(external, created, &remaining)
				} else {
					err = nil
				}
			}
			if err != nil {
				return "", err
			}
			return "", fmt.Errorf("cannot verify Grok skill %s outside the project; remove or redirect the discovery link and retry", filename)
		}
		if ignoreExternalFile {
			info, err := os.Stat(target)
			if err != nil {
				return "", err
			}
			if info.Mode().IsRegular() {
				return "", nil
			}
		}
		return "", fmt.Errorf("cannot verify Grok skill %s outside the project; move the skill into the project and retry", filename)
	}
	return filepath.ToSlash(rel), nil
}

// Resolve a dangling link against files and directories in the plan. Each missing
// component must actually be created, including one traversed before "..".
func plannedSkillLink(link string, created map[string]bool, remaining *int) (string, error) {
	if *remaining == 0 {
		return "", fmt.Errorf("too many symbolic links resolving Grok skill path %s; shorten the link chain and retry", link)
	}
	*remaining--

	target, err := os.Readlink(link)
	if err != nil {
		return "", err
	}
	base := filepath.Dir(link)
	if filepath.IsAbs(target) {
		volume := filepath.VolumeName(target)
		base = volume + string(filepath.Separator)
		target = strings.TrimPrefix(target, volume)
	} else {
		// Discovery roots can themselves have a linked parent.
		base, err = filepath.EvalSymlinks(base)
		if err != nil {
			return "", err
		}
	}
	parts := strings.Split(filepath.ToSlash(target), "/")
	for i, part := range parts {
		if part == "" || part == "." {
			continue
		}
		base = filepath.Join(base, part)
		info, err := os.Lstat(base)
		if errors.Is(err, fs.ErrNotExist) {
			spelling, spellingErr := plannedSkillSpelling(base, created)
			if spellingErr != nil {
				return "", spellingErr
			}
			if directory, ok := created[spelling]; ok && (directory || i == len(parts)-1) {
				base = spelling
				continue
			}
		}
		if err != nil {
			return "", err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			base, err = plannedSkillLink(base, created, remaining)
			if err != nil {
				return "", err
			}
		}
	}
	return base, nil
}

// Match a planned name using the destination directory's filesystem semantics.
func plannedSkillSpelling(name string, created map[string]bool) (string, error) {
	if _, exact := created[name]; exact {
		return name, nil
	}
	for candidate := range created {
		if !strings.EqualFold(candidate, name) {
			continue
		}
		dir, observed := filepath.Dir(candidate), filepath.Dir(name)
		var parent fs.FileInfo
		for {
			var err error
			parent, err = os.Stat(dir)
			if err == nil {
				break
			}
			if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(dir) == dir {
				return "", err
			}
			dir, observed = filepath.Dir(dir), filepath.Dir(observed)
		}
		other, err := os.Stat(observed)
		if errors.Is(err, fs.ErrNotExist) || err == nil && !os.SameFile(parent, other) {
			continue
		}
		if err != nil {
			return "", err
		}
		if strings.TrimPrefix(candidate, dir) == strings.TrimPrefix(name, observed) {
			return candidate, nil
		}
		folds, err := skillDirectoryFoldsCase(dir)
		if err != nil {
			return "", err
		}
		if folds {
			return candidate, nil
		}
	}
	return name, nil
}
