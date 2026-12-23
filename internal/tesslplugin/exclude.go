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
// negation, so a negated entry that reaches a skill file is refused.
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
		pattern, negated := strings.CutPrefix(item.Path, "!")
		candidate := manifest.Manifest{Exclude: []string{pattern}}
		index := slices.IndexFunc(files, candidate.Excluded)
		switch {
		case index < 0 || slices.Contains(exclude, pattern):
		case negated:
			return nil, conversionError(CodeUnmappedField, "."+item.Reason,
				"negated entry %q re-includes skill file %s, and exclude has no negation\nnarrow the earlier .%s entries so they do not match it, remove %q and rerun", item.Path, files[index], item.Reason, item.Path)
		default:
			exclude = append(exclude, pattern)
		}
	}
	return exclude, nil
}
