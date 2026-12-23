package tesslplugin

import (
	"io/fs"
	"os"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// translateIgnored returns the ignore entries that match at least one file in
// a validated, declared skill, in file order. Other entries never reached a
// skill, so Git selection already leaves their files out. exclude has no
// negation, so conversion refuses when a negated entry reaches a skill file.
func translateIgnored(root *os.Root, value manifest.Manifest, ignored []IgnoredItem) ([]string, error) {
	var files []string
	for _, skill := range value.Artifacts.Skills {
		err := fs.WalkDir(root.FS(), skill.Path, func(name string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !entry.IsDir() {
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
		matches := manifest.Manifest{Exclude: []string{pattern}}.Excluded
		if !slices.ContainsFunc(files, matches) {
			continue
		}
		if negated {
			return nil, conversionError(CodeUnmappedField, "."+item.Reason,
				"entry %q re-includes a skill file, and exclude has no negation\nedit .%s so its entries match only the skill files to leave out, and rerun", item.Path, item.Reason)
		}
		if !slices.Contains(exclude, item.Path) {
			exclude = append(exclude, item.Path)
		}
	}
	return exclude, nil
}
