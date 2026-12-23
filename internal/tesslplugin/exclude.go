package tesslplugin

import (
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// translateIgnored returns the ignore entries that remove at least one file
// from a validated, declared skill, in file order. Other entries never reached
// a skill, so Git selection already leaves their files out. As in Git, the last
// entry matching a file decides it. exclude has no negation, so an entry is
// carried only if no later negation re-includes a file it matches, and
// conversion refuses when an ignored skill file is left uncovered.
func translateIgnored(root *os.Root, value manifest.Manifest, ignored []IgnoredItem) ([]string, error) {
	var files []string
	for _, skill := range value.Artifacts.Skills {
		err := fs.WalkDir(root.FS(), skill.Path, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() && name != path.Join(skill.Path, "SKILL.md") {
				files = append(files, name)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	matcher := func(pattern string) func(string) bool {
		return manifest.Manifest{Exclude: []string{pattern}}.Excluded
	}
	removed := map[string]IgnoredItem{}
	for _, name := range files {
		var decisive IgnoredItem
		for _, item := range ignored {
			if matcher(strings.TrimPrefix(item.Path, "!"))(name) {
				decisive = item
			}
		}
		if decisive.Path != "" && !strings.HasPrefix(decisive.Path, "!") {
			removed[name] = decisive
		}
	}
	var exclude []string
	for _, item := range ignored {
		matches := matcher(item.Path)
		kept := func(name string) bool { _, gone := removed[name]; return matches(name) && !gone }
		if !strings.HasPrefix(item.Path, "!") && !slices.Contains(exclude, item.Path) &&
			slices.ContainsFunc(files, matches) && !slices.ContainsFunc(files, kept) {
			exclude = append(exclude, item.Path)
		}
	}
	carried := manifest.Manifest{Exclude: exclude}
	for _, name := range files {
		if item, gone := removed[name]; gone && !carried.Excluded(name) {
			return nil, conversionError(CodeUnmappedField, "."+item.Reason,
				"skill file %s is ignored by %q, which also matches a file a negated entry re-includes, and exclude has no negation\nreplace the negation with .%s entries that match only the files to leave out, and rerun", name, item.Path, item.Reason)
		}
	}
	return exclude, nil
}
