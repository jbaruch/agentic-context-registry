package tesslplugin

import (
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/gitpattern"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// translateIgnored returns the ignore entries that remove at least one file
// from a validated, declared skill, in file order. Other entries never reached
// a skill, so Git selection already leaves their files out. exclude has no
// negation, so an entry is carried only if every file it matches stays out
// under Tessl, and conversion refuses when an ignored skill file is left
// uncovered.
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
	removed := map[string]IgnoredItem{}
	for _, name := range files {
		if decisive := tesslIgnoredBy(ignored, name); decisive.Path != "" {
			removed[name] = decisive
		}
	}
	var exclude []string
	for _, item := range ignored {
		matches := manifest.Manifest{Exclude: []string{item.Path}}.Excluded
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

// tesslIgnoredBy returns the entry that leaves name out, or a zero item when
// it ships. As in Git, the last entry matching a path decides it, and nothing
// below an ignored directory can be re-included.
func tesslIgnoredBy(ignored []IgnoredItem, name string) IgnoredItem {
	for end := 0; end <= len(name); end++ {
		if end < len(name) && name[end] != '/' {
			continue
		}
		var decisive IgnoredItem
		for _, item := range ignored {
			if gitpattern.MatchLine(strings.TrimPrefix(item.Path, "!"), name[:end], end < len(name)) {
				decisive = item
			}
		}
		if decisive.Path != "" && !strings.HasPrefix(decisive.Path, "!") {
			return decisive
		}
	}
	return IgnoredItem{}
}
