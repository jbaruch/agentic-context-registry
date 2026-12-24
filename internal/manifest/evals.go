package manifest

import (
	"fmt"
	"strings"

	"go.yaml.in/yaml/v4"
)

func validateEvalsShape(root *yaml.Node, version int) error {
	node, present := mappingEntry(root, "evals")
	if !present {
		return nil
	}
	if version < SchemaVersionEvals {
		return compatibilityFieldError(CodeInvalidEvals, "evals", "set schemaVersion to 5 or omit evals")
	}
	node = resolveAlias(node)
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag != "!!str" || node.Value == "" {
		return compatibilityFieldError(CodeInvalidEvals, "evals", "set a non-empty package-relative directory or omit evals")
	}
	return nil
}

// EvalsPath checks the implicit location only on demand, so a legacy
// package with an artifact named evals can still be installed.
func (value Manifest) EvalsPath() (string, error) {
	dir := value.Evals
	if dir == "" {
		dir = "evals"
	} else if value.SchemaVersion < SchemaVersionEvals {
		return "", fmt.Errorf("set schemaVersion to 5 or remove evals")
	}
	var reason string
	if !validateRelativePath(dir, "evals", func(_ ErrorCode, _ string, message string, _ ...string) { reason = message }) {
		return "", fmt.Errorf("invalid evals directory: %s", reason)
	}
	paths := value.DeclaredFiles()
	for _, skill := range value.Artifacts.Skills {
		paths = append(paths, skill.Path)
	}
	for _, name := range paths {
		if name == dir || strings.HasPrefix(name, dir+"/") || strings.HasPrefix(dir, name+"/") {
			return "", fmt.Errorf("evals overlaps %q\nchoose a directory separate from declared artifacts", name)
		}
	}
	return dir, nil
}

func validateEvals(value Manifest, problems *ValidationErrors) {
	if value.Evals == "" {
		return
	}
	if _, err := value.EvalsPath(); err != nil {
		problems.Issues = append(problems.Issues, validationErrorf(CodeInvalidEvals, "evals", "%s", err))
	}
}
