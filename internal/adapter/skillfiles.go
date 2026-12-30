package adapter

import (
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

// GrokSkillsRoot is the private skill tree owned by Grok.
const GrokSkillsRoot = ".grok/skills"

// SkillFile is a projected file in a native skill tree.
type SkillFile struct {
	Owner   OwnerRef
	Target  string
	Mode    fs.FileMode
	Content []byte
}

// ProjectSkillFiles is the one skill projection Plan and Render both emit.
func ProjectSkillFiles(packages []Package, root string) ([]SkillFile, error) {
	var files []SkillFile
	for _, pkg := range SortedPackages(packages) {
		references, err := PackageSkillReferences(pkg, root)
		if err != nil {
			return nil, err
		}
		skills := append([]manifest.SkillArtifact(nil), pkg.Manifest.Artifacts.Skills...)
		sort.SliceStable(skills, func(left, right int) bool { return skills[left].ID < skills[right].ID })
		for _, skill := range skills {
			if root == GrokSkillsRoot && pkg.GrokSkillAliases[skill.ID] != "" {
				continue
			}
			name, err := NativeArtifactName(pkg.Source, skill.ID)
			if err != nil {
				return nil, err
			}
			tree, err := ReadPackageTree(pkg, skill.Path)
			if err != nil {
				return nil, fmt.Errorf("read skill %q from %s: %w", skill.ID, pkg.Source, err)
			}
			for _, file := range tree {
				relative := strings.TrimPrefix(strings.TrimPrefix(file.Path, skill.Path), "/")
				mode := fs.FileMode(0o644)
				if file.Mode.Perm()&0o111 != 0 {
					mode = 0o755
				}
				files = append(files, SkillFile{
					Owner:   OwnerRef{Source: pkg.Source, ArtifactID: skill.ID, SourcePath: file.Path, Kind: ArtifactSkill},
					Target:  path.Join(root, name, relative),
					Mode:    mode,
					Content: RebasePackageFileReferences(file, references),
				})
			}
		}
	}
	return files, nil
}
