package manifest

import (
	"fmt"
	"path"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/gitpattern"
	"go.yaml.in/yaml/v4"
)

// Excluded reports whether an exclude pattern removes the package-relative
// file name, matching each pattern as a package-root .gitignore line would.
func (value Manifest) Excluded(name string) bool {
	for _, pattern := range value.Exclude {
		if excludeMatches(pattern, name) {
			return true
		}
	}
	return false
}

// excludeMatches also tests every parent directory, because a pattern that
// matches a directory removes everything below it.
func excludeMatches(pattern, name string) bool {
	for end := 0; end < len(name); end++ {
		if name[end] == '/' && gitpattern.MatchLine(pattern, name[:end], true) {
			return true
		}
	}
	return gitpattern.MatchLine(pattern, name, false)
}

// validateExcludeShape catches an authored exclude the typed decoder erases,
// such as a null or empty list or one written under an older schema.
func validateExcludeShape(root *yaml.Node, version int) error {
	node, present := mappingEntry(root, "exclude")
	if !present {
		return nil
	}
	if version < SchemaVersionExclude {
		return compatibilityFieldError(CodeInvalidExclude, "exclude", fmt.Sprintf("use schemaVersion %d for exclude or omit exclude", SchemaVersionExclude))
	}
	var items []any
	if node == nil || node.Kind != yaml.SequenceNode || node.Decode(&items) != nil || len(items) == 0 {
		return compatibilityFieldError(CodeInvalidExclude, "exclude", "use a non-empty list of patterns or omit exclude")
	}
	for index, item := range items {
		if !projectsToJSONString(item) {
			return compatibilityFieldError(CodeInvalidExclude, fmt.Sprintf("exclude[%d]", index), "use a string pattern, quoting it if needed")
		}
	}
	return nil
}

// DeclaredFiles lists the package files the manifest names directly: itself,
// each rule, script and hook, and each skill's SKILL.md.
func (value Manifest) DeclaredFiles() []string {
	return value.declaredFiles(Filename)
}

func (value Manifest) declaredFiles(filename string) []string {
	declared := []string{filename}
	for _, rule := range value.Artifacts.Rules {
		declared = append(declared, rule.Path)
	}
	for _, skill := range value.Artifacts.Skills {
		declared = append(declared, path.Join(skill.Path, "SKILL.md"))
	}
	for _, script := range value.Artifacts.Scripts {
		declared = append(declared, script.Path)
	}
	for _, hook := range value.Artifacts.Hooks {
		declared = append(declared, hook.Path)
	}
	return declared
}

// validateExclude refuses patterns that would remove a file the manifest
// declares, since the package would then ship without it.
func validateExclude(value Manifest, problems *ValidationErrors) {
	if value.Exclude == nil {
		return
	}
	if value.SchemaVersion < SchemaVersionExclude {
		problems.Issues = append(problems.Issues, validationErrorf(CodeInvalidExclude, "exclude", "exclude needs schemaVersion %d\nset schemaVersion %d or remove exclude", SchemaVersionExclude, SchemaVersionExclude))
		return
	}
	if len(value.Exclude) == 0 {
		problems.Issues = append(problems.Issues, validationErrorf(CodeInvalidExclude, "exclude", "exclude is empty\nlist at least one pattern or remove exclude"))
		return
	}
	declared := value.DeclaredFiles()
	for index, pattern := range value.Exclude {
		field := fmt.Sprintf("exclude[%d]", index)
		trimmed := strings.Trim(pattern, "/")
		if trimmed == "" || strings.HasPrefix(pattern, "!") || strings.ContainsRune(pattern, '\x00') {
			problems.Issues = append(problems.Issues, validationErrorf(CodeInvalidExclude, field, "pattern %s is not a supported exclude pattern\nuse a non-empty .gitignore pattern without a leading !", cli.DiagnosticToken(pattern)))
			continue
		}
		if strings.Trim(pattern, " ") != pattern {
			problems.Issues = append(problems.Issues, validationErrorf(CodeInvalidExclude, field, "pattern %s has leading or trailing spaces\nremove the spaces around the pattern", cli.DiagnosticToken(pattern)))
			continue
		}
		for _, name := range declared {
			if excludeMatches(pattern, name) {
				problems.Issues = append(problems.Issues, validationErrorf(CodeInvalidExclude, field, "pattern %s excludes declared file %s\nnarrow the pattern so it matches only files inside declared skills", cli.DiagnosticToken(pattern), cli.DiagnosticToken(name)))
				break
			}
		}
	}
}
