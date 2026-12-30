package dependency

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"
)

// PreserveSelectionEdit edits the transaction's original YAML for selection
// changes and reuses it for subsequent writes of the same declarations.
func PreserveSelectionEdit(before, encoded []byte) ([]byte, error) {
	if len(before) == 0 || bytes.Equal(before, encoded) {
		return encoded, nil
	}
	var old, next Project
	if err := yaml.Unmarshal(before, &old); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(encoded, &next); err != nil {
		return nil, err
	}
	normalizeSelection(&old)
	if reflect.DeepEqual(old, next) {
		return before, nil
	}
	// Ordinary dependency rewrites can retire entire declarations or holds.
	// Preserve the source for selection changes and additive installs.
	if slices.Equal(old.Agents, next.Agents) && old.SharedSkills == next.SharedSkills && !reflect.DeepEqual(old.Dependencies, next.Dependencies) {
		if len(next.Dependencies) == len(old.Dependencies) && !onlyLocalPathsChanged(old.Dependencies, next.Dependencies) {
			return encoded, nil
		}
		if len(next.Dependencies) < len(old.Dependencies) && old.SchemaVersion >= next.SchemaVersion {
			return encoded, nil
		}
		// A canonical input has no authored layout or comments to retain.
		canonical, err := yaml.Marshal(old)
		if err != nil {
			return nil, err
		}
		if bytes.Equal(before, canonical) {
			return encoded, nil
		}
	}
	var doc, wanted yaml.Node
	if err := yaml.Unmarshal(before, &doc); err != nil {
		return nil, err
	}
	if err := yaml.Unmarshal(encoded, &wanted); err != nil {
		return nil, err
	}
	e := projectEdit{source: string(before), newline: "\n"}
	if bytes.Contains(before, []byte("\r\n")) {
		e.newline = "\r\n"
	}
	if len(doc.Content) == 0 {
		return append(bytes.Clone(before), append([]byte(e.newline), encoded...)...), nil
	}
	if doc.Content[0].Kind != yaml.MappingNode {
		return nil, fmt.Errorf("expected a mapping in agents.yaml")
	}
	// False is normally omitted during encoding. Keep the authored field
	// and its comments when turning sharing off.
	if old.SharedSkills && !next.SharedSkills {
		wanted.Content[0].Content = append(wanted.Content[0].Content,
			&yaml.Node{Kind: yaml.ScalarNode, Value: "sharedSkills"},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: "false"})
	}
	if err := e.mapping(doc.Content[0], wanted.Content[0]); err != nil {
		return nil, err
	}
	slices.SortStableFunc(e.edits, func(a, b replacement) int { return b.offset - a.offset })
	out := e.source
	limit := len(out)
	for _, edit := range e.edits {
		if edit.offset < 0 || edit.offset+edit.length > limit {
			return nil, fmt.Errorf("overlapping edits in agents.yaml while updating the project selection")
		}
		limit = edit.offset
		out = out[:edit.offset] + edit.text + out[edit.offset+edit.length:]
	}
	var actual Project
	err := yaml.Unmarshal([]byte(out), &actual)
	normalizeSelection(&actual)
	if err != nil || !reflect.DeepEqual(actual, next) {
		return nil, fmt.Errorf("could not preserve the layout of agents.yaml while updating the project selection. Nothing was written")
	}
	return []byte(out), nil
}

func onlyLocalPathsChanged(old, next []Declaration) bool {
	return slices.EqualFunc(old, next, func(a, b Declaration) bool {
		if a.Requested == RequestedLocal && b.Requested == RequestedLocal {
			a.Path = b.Path
		}
		return reflect.DeepEqual(a, b)
	})
}

func normalizeSelection(project *Project) {
	sortState(project, &Lockfile{})
	if len(project.Agents) == 0 {
		project.Agents = nil
	}
	if len(project.Dependencies) == 0 {
		project.Dependencies = nil
	}
}

type replacement struct {
	offset, length int
	text           string
}
type projectEdit struct {
	source, newline string
	edits           []replacement
}

func (e *projectEdit) offset(n *yaml.Node) int {
	pos := 0
	for line := 1; line < n.Line; line++ {
		pos += strings.IndexByte(e.source[pos:], '\n') + 1
	}
	for column := 1; column < n.Column; column++ {
		_, size := utf8.DecodeRuneInString(e.source[pos:])
		pos += size
	}
	return pos
}

func field(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func inlineYAML(n *yaml.Node) (string, error) {
	c := *n
	c.Style |= yaml.FlowStyle
	b, err := yaml.Marshal(&c)
	return strings.TrimSuffix(string(b), "\n"), err
}

func (e *projectEdit) insert(node *yaml.Node, text string) {
	offset := e.offset(node)
	e.edits = append(e.edits, replacement{offset, 0, text})
}

func (e *projectEdit) mapping(old, next *yaml.Node) error {
	for i := 0; i < len(next.Content); i += 2 {
		key, value := next.Content[i].Value, next.Content[i+1]
		prior := field(old, key)
		if prior != nil {
			if key == "path" && prior.Kind == yaml.ScalarNode && value.Kind == yaml.ScalarNode && prior.Value != value.Value {
				if err := e.replacePath(prior, value.Value); err != nil {
					return err
				}
				continue
			}
			if err := e.value(prior, value); err != nil {
				return err
			}
			continue
		}
		add, err := inlineYAML(value)
		if err != nil {
			return err
		}
		if old.Style&yaml.FlowStyle != 0 {
			e.edits = append(e.edits, replacement{e.offset(old) + 1, 0, key + ": " + add + ", "})
		} else {
			first := old.Content[0]
			e.insert(first, key+": "+add+e.newline+strings.Repeat(" ", first.Column-1))
		}
	}
	return nil
}

// A path may need quoting even when the previous path was plain. Replace
// its complete scalar token so YAML punctuation stays part of the filename.
func (e *projectEdit) replacePath(node *yaml.Node, path string) error {
	pos := e.offset(node)
	source := e.source[pos:]
	size := len(node.Value)
	switch {
	case strings.HasPrefix(source, "'"), strings.HasPrefix(source, "\""):
		quote := source[0]
		for size = 1; size < len(source); size++ {
			if quote == '"' && source[size] == '\\' {
				size++
				continue
			}
			if source[size] != quote {
				continue
			}
			size++
			if quote == '\'' && size < len(source) && source[size] == quote {
				continue
			}
			break
		}
	case !strings.HasPrefix(source, node.Value):
		return fmt.Errorf("cannot safely update the local path at agents.yaml line %d", node.Line)
	}
	e.edits = append(e.edits, replacement{pos, size, strconv.Quote(path)})
	return nil
}

// Agent names and package declarations are unordered by contract. Match their
// identities before updating individual values so sorting cannot move comments.
func itemID(n *yaml.Node) string {
	if n.Kind == yaml.MappingNode {
		if source := field(n, "source"); source != nil {
			return source.Value
		}
	}
	return n.Value
}
func (e *projectEdit) value(old, next *yaml.Node) error {
	var a, b any
	if err := old.Decode(&a); err != nil {
		return err
	}
	if err := next.Decode(&b); err != nil {
		return err
	}
	if reflect.DeepEqual(a, b) {
		return nil
	}
	switch {
	case old.Kind == yaml.MappingNode && next.Kind == old.Kind:
		return e.mapping(old, next)
	case old.Kind == yaml.SequenceNode && next.Kind == old.Kind:
		var removed, added []*yaml.Node
		for _, prior := range old.Content {
			i := slices.IndexFunc(next.Content, func(n *yaml.Node) bool { return itemID(n) == itemID(prior) })
			if i < 0 {
				removed = append(removed, prior)
				continue
			}
			if err := e.value(prior, next.Content[i]); err != nil {
				return err
			}
		}
		for _, item := range next.Content {
			if !slices.ContainsFunc(old.Content, func(n *yaml.Node) bool { return itemID(n) == itemID(item) }) {
				added = append(added, item)
			}
		}
		for len(removed) > 0 && len(added) > 0 {
			if err := e.value(removed[0], added[0]); err != nil {
				return err
			}
			removed, added = removed[1:], added[1:]
		}
		if len(removed) > 0 {
			for _, n := range removed {
				pos := e.offset(n)
				if n.Kind == yaml.MappingNode && old.Style&yaml.FlowStyle == 0 && n.Style&yaml.FlowStyle == 0 {
					// A block declaration spans the list marker through its last value.
					start := strings.LastIndex(e.source[:pos], "-")
					if start < 0 {
						return fmt.Errorf("cannot locate dependency at agents.yaml line %d", n.Line)
					}
					end := e.offset(n.Content[len(n.Content)-1])
					if newline := strings.IndexByte(e.source[end:], '\n'); newline >= 0 {
						end += newline + 1
					} else {
						end = len(e.source)
					}
					start = strings.LastIndex(e.source[:start], "\n") + 1
					e.edits = append(e.edits, replacement{start, end - start, ""})
					continue
				}
				end := pos + len(n.Value)
				if n.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
					end += 2 // Agent IDs contain no characters that require escaping.
				}
				if n.Kind != yaml.ScalarNode || end > len(e.source) {
					return fmt.Errorf("cannot safely remove the agent at agents.yaml line %d", n.Line)
				}
				start := pos
				if old.Style&yaml.FlowStyle != 0 {
					for end < len(e.source) && e.source[end] == ' ' {
						end++
					}
					if end < len(e.source) && e.source[end] == ',' {
						end++
					} // A trailing comma is valid YAML and may belong to another removal.
					e.edits = append(e.edits, replacement{start, end - start, ""})
				} else {
					start = strings.LastIndex(e.source[:pos], "-")
					if start < 0 {
						return fmt.Errorf("cannot locate agent %q in agents.yaml", n.Value)
					}
					e.edits = append(e.edits, replacement{start, end - start, ""})
				}
			}
		}
		for _, n := range added {
			text, err := inlineYAML(n)
			if err != nil {
				return err
			}
			if old.Style&yaml.FlowStyle != 0 {
				if len(old.Content) > 0 || len(added) > 1 {
					text += ", "
				}
				e.edits = append(e.edits, replacement{e.offset(old) + 1, 0, text})
			} else {
				e.insert(old, "- "+text+e.newline+strings.Repeat(" ", old.Column-1))
			}
		}
		return nil
	case old.Kind == yaml.ScalarNode && next.Kind == yaml.ScalarNode:
		pos := e.offset(old)
		from := old.Value
		if old.Style&(yaml.DoubleQuotedStyle|yaml.SingleQuotedStyle) != 0 {
			pos++
		}
		if from != "" && strings.HasPrefix(e.source[pos:], from) {
			e.edits = append(e.edits, replacement{pos, len(from), next.Value})
			return nil
		}
	case old.Kind == yaml.AliasNode:
		text, err := inlineYAML(next)
		if err != nil {
			return err
		}
		e.edits = append(e.edits, replacement{e.offset(old), 1 + len(old.Value), text})
		return nil
	}
	return fmt.Errorf("cannot safely update the YAML value at agents.yaml line %d. Use a plain value there and retry", old.Line)
}
