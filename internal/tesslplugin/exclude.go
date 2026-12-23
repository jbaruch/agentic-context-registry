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
// a skill, so Git selection already leaves their files out. exclude has no
// negation, so conversion refuses when a negated entry would re-include a skill
// file that a carried entry removes.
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
	var exclude []string
	for _, item := range ignored {
		matches := manifest.Manifest{Exclude: []string{item.Path}}.Excluded
		if !strings.HasPrefix(item.Path, "!") && !slices.Contains(exclude, item.Path) && slices.ContainsFunc(files, matches) {
			exclude = append(exclude, item.Path)
		}
	}
	carried := manifest.Manifest{Exclude: exclude}
	for _, name := range files {
		// As in Git, the last entry matching a file decides it.
		var decisive IgnoredItem
		for _, item := range ignored {
			pattern := strings.TrimPrefix(item.Path, "!")
			if (manifest.Manifest{Exclude: []string{pattern}}).Excluded(name) {
				decisive = item
			}
		}
		if carried.Excluded(name) && strings.HasPrefix(decisive.Path, "!") {
			return nil, conversionError(CodeUnmappedField, "."+decisive.Reason,
				"negated entry %q re-includes skill file %s that an earlier entry ignores, and exclude has no negation\nnarrow the earlier .%s entries so they do not match it, remove %q and rerun", decisive.Path, name, decisive.Reason, decisive.Path)
		}
	}
	return exclude, nil
}
