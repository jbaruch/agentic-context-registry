package manifest

import (
	"fmt"
	"strings"

	"go.yaml.in/yaml/v4"
)

// validateEvalsShape runs before typed decoding, which would otherwise report
// a wrong YAML shape such as `evals: []` as an opaque decode failure.
func validateEvalsShape(root *yaml.Node, version int) error {
	node, present := mappingEntry(root, "evals")
	if !present {
		return nil
	}
	node = resolveAlias(node)
	if node == nil || node.Kind != yaml.ScalarNode || node.Tag != "!!str" || node.Value == "" {
		return compatibilityFieldError(CodeInvalidEvals, "evals", "set a non-empty package-relative directory or omit evals")
	}
	if version < SchemaVersionEvals {
		return compatibilityFieldError(CodeInvalidEvals, "evals", "set schemaVersion to 5 or omit evals")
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
		if componentsOverlap(name, dir) {
			return "", fmt.Errorf("evals overlaps %q\nchoose a directory separate from declared artifacts", name)
		}
	}
	return dir, nil
}

// componentsOverlap reports whether one path equals or contains the other,
// comparing components as a case-insensitive filesystem would.
func componentsOverlap(a, b string) bool {
	left, right := strings.Split(a, "/"), strings.Split(b, "/")
	for i := range min(len(left), len(right)) {
		if PortableComponentKey(left[i]) != PortableComponentKey(right[i]) {
			return false
		}
	}
	return true
}

func validateEvals(value Manifest, problems *ValidationErrors) {
	if value.Evals == "" {
		return
	}
	if _, err := value.EvalsPath(); err != nil {
		problems.Issues = append(problems.Issues, validationErrorf(CodeInvalidEvals, "evals", "%s", err))
	}
}
