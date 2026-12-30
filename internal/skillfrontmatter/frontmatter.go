// Package skillfrontmatter parses and validates Agent Skills frontmatter.
package skillfrontmatter

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"
)

// Parse reads the frontmatter and returns the closing delimiter index.
func Parse(lines []string) (map[string]*yaml.Node, int, error) {
	if len(lines) < 2 || lines[0] != "---" {
		return nil, 0, errors.New("missing YAML frontmatter delimited by ---")
	}
	end := 1
	for end < len(lines) && lines[end] != "---" {
		end++
	}
	if end == len(lines) {
		return nil, 0, errors.New("missing closing YAML frontmatter delimiter")
	}
	decoder := yaml.NewDecoder(strings.NewReader(strings.Join(lines[1:end], "\n")))
	var doc, extra yaml.Node
	if err := decoder.Decode(&doc); err != nil || len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, 0, errors.New("frontmatter must be a valid YAML mapping")
	}
	if err := decoder.Decode(&extra); err != io.EOF {
		return nil, 0, errors.New("expected exactly one YAML frontmatter document")
	}
	if err := uniqueStringKeys(doc.Content[0]); err != nil {
		return nil, 0, err
	}
	fields := make(map[string]*yaml.Node)
	nodes := doc.Content[0].Content
	for i := 0; i < len(nodes); i += 2 {
		fields[nodes[i].Value] = nodes[i+1]
	}
	return fields, end, nil
}

func uniqueStringKeys(node *yaml.Node) error {
	if node.Kind == yaml.MappingNode {
		seen := make(map[string]bool)
		for i := 0; i < len(node.Content); i += 2 {
			key := node.Content[i]
			if key.Kind != yaml.ScalarNode || key.ShortTag() != "!!str" {
				return fmt.Errorf("expected a string mapping key on line %d", key.Line+1)
			}
			if seen[key.Value] {
				return fmt.Errorf("duplicate YAML mapping key on line %d", key.Line+1)
			}
			seen[key.Value] = true
		}
	}
	for _, child := range node.Content {
		if err := uniqueStringKeys(child); err != nil {
			return err
		}
	}
	return nil
}

func resolve(node *yaml.Node) *yaml.Node {
	if node != nil && node.Kind == yaml.AliasNode {
		return node.Alias
	}
	return node
}

// String reads a YAML scalar with a string tag.
func String(node *yaml.Node) (string, bool) {
	node = resolve(node)
	if node == nil || node.Kind != yaml.ScalarNode || node.ShortTag() != "!!str" {
		return "", false
	}
	return node.Value, true
}

var skillName = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

// CheckFields reports Agent Skills frontmatter findings.
func CheckFields(fields map[string]*yaml.Node, folder string, add func(string, string, string, int)) {
	line := func(key string) int {
		if node := fields[key]; node != nil {
			return node.Line + 1
		}
		return 1
	}
	name, ok := String(fields["name"])
	if !ok || len(name) > 64 || !skillName.MatchString(name) {
		add("error", "name", "expected a lowercase hyphenated name of 1–64 characters", line("name"))
	} else if name != folder {
		add("error", "directory_name", "name must equal parent directory", line("name"))
	}
	for _, field := range []struct {
		key   string
		limit int
	}{{"description", 1024}, {"compatibility", 500}} {
		if node, present := fields[field.key]; present || field.key == "description" {
			value, ok := String(node)
			if field.key == "description" && (!present || node.ShortTag() == "!!null" || ok && strings.TrimSpace(value) == "") {
				add("error", field.key, "Add a sentence explaining what this skill does and when to use it.", line(field.key))
			} else if !ok || strings.TrimSpace(value) == "" || utf8.RuneCountInString(value) > field.limit {
				add("error", field.key, fmt.Sprintf("expected a nonempty string up to %d characters", field.limit), line(field.key))
			}
		}
	}
	if node, present := fields["metadata"]; present && !validMetadata(resolve(node)) {
		add("error", "metadata", "expected a mapping of strings to strings", line("metadata"))
	}
	for _, key := range []string{"license", "allowed-tools"} {
		if node, present := fields[key]; present {
			if _, ok := String(node); !ok {
				add("error", key, "expected a string", line(key))
			}
		}
	}
	var extensions []string
	for key := range fields {
		switch key {
		case "name", "description", "compatibility", "metadata", "license", "allowed-tools":
		default:
			extensions = append(extensions, key)
		}
	}
	sort.Strings(extensions)
	for _, key := range extensions {
		add("info", "extension_field", key, line(key))
	}
}

func validMetadata(node *yaml.Node) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	for i := 1; i < len(node.Content); i += 2 {
		if _, ok := String(node.Content[i]); !ok {
			return false
		}
	}
	return true
}
