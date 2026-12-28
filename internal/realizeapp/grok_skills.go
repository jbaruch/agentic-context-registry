package realizeapp

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// Grok reads the descriptor's name even when an upgrade changes the native
// directory. Inspect every enabled project tree, including the destination.
func grokSkillCopies(root *os.Root, roots []string, skills map[string][]string, intents []realize.Intent) ([]string, error) {
	if len(roots) == 0 || len(skills) == 0 {
		return nil, nil
	}
	project := adapter.SnapshotFromRoot(root)
	planned := map[string][]byte{}
	for _, intent := range intents {
		if intent.Action == realize.ActionEnsure && path.Base(intent.Path) == "SKILL.md" {
			planned[intent.Path] = intent.Content
		}
	}
	names := map[string]bool{}
	expected := map[string]bool{}
	for directory, trees := range skills {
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
			names[name] = true
		}
	}
	var copies []string
	for _, tree := range roots {
		err := fs.WalkDir(root.FS(), tree, func(filename string, entry fs.DirEntry, err error) error {
			if filename == tree && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			if entry.IsDir() || entry.Name() != "SKILL.md" || expected[filename] {
				return nil
			}
			source := filename
			if entry.Type()&fs.ModeSymlink != 0 {
				// Grok follows descriptor links. Read the confined regular
				// target, but report the directory Grok discovered.
				source, err = skillLinkTarget(root, filename)
				if errors.Is(err, fs.ErrNotExist) {
					return nil
				}
				if err != nil {
					return err
				}
			}
			file, err := project.ReadFile(source)
			if err != nil {
				return err
			}
			dir := path.Dir(filename)
			sameID := path.Dir(dir) == tree && skills[path.Base(dir)] != nil
			name, err := grokSkillName(filename, file.Content)
			if err != nil {
				return err
			}
			if sameID || names[name] {
				copies = append(copies, filename)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return copies, nil
}

var grokSkillSeparators = regexp.MustCompile(`[^a-z0-9]+`)

func grokSkillName(filename string, content []byte) (string, error) {
	normalize := func(value string) string {
		return strings.Trim(grokSkillSeparators.ReplaceAllString(strings.ToLower(value), "-"), "-")
	}
	first, _, _ := bytes.Cut(content, []byte("\n"))
	if bytes.Equal(bytes.TrimSuffix(first, []byte("\r")), []byte("---")) {
		fields, _, err := adapter.ParseFrontmatter(content, filename)
		if err != nil {
			return "", fmt.Errorf("cannot verify Grok skill name: %w; correct the YAML frontmatter and retry", err)
		}
		name, _ := fields["name"].(string)
		if normalized := normalize(name); normalized != "" && len(normalized) <= 64 {
			return normalized, nil
		}
	}
	return normalize(path.Base(path.Dir(filename))), nil
}

func skillLinkTarget(root *os.Root, filename string) (string, error) {
	project, err := filepath.EvalSymlinks(root.Name())
	if err != nil {
		return "", err
	}
	target, err := filepath.EvalSymlinks(filepath.Join(project, filename))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(project, target)
	if err != nil || !filepath.IsLocal(rel) {
		return "", fmt.Errorf("cannot verify Grok skill %s outside the project; move the skill into the project and retry", filename)
	}
	return filepath.ToSlash(rel), nil
}
