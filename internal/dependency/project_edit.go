package dependency

import (
	"bytes"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"
)

// PreserveSelectionEdit applies selection and dependency changes to the original
// project YAML so unrelated fields retain their exact representation.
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
	// Canonical input can use the new encoding without losing authored bytes.
	if slices.Equal(old.Agents, next.Agents) && old.SharedSkills == next.SharedSkills && !reflect.DeepEqual(old.Dependencies, next.Dependencies) {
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
	// Only remove fields that were present in the old model's encoding.
	// Authored zero values such as sharedSkills: false survive omitempty.
	var previous yaml.Node
	if err := previous.Encode(old); err != nil {
		return nil, err
	}
	if err := e.mapping(doc.Content[0], &previous, wanted.Content[0]); err != nil {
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
	if mapping == nil {
		return nil
	}
	for i := 0; i < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func inlineYAML(n *yaml.Node) (string, error) {
	// Encode in flow context so commas and brackets in a path stay quoted.
	seq := yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle, Content: []*yaml.Node{n}}
	b, err := yaml.Marshal(&seq)
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(strings.TrimPrefix(string(b), "["), "]\n"), nil
}

func (e *projectEdit) insert(node *yaml.Node, text string) {
	offset := e.offset(node)
	e.edits = append(e.edits, replacement{offset, 0, text})
}

func (e *projectEdit) mapping(old, previous, next *yaml.Node) error {
	for i := 0; i < len(old.Content); i += 2 {
		key := old.Content[i]
		if field(previous, key.Value) != nil && field(next, key.Value) == nil {
			if err := e.remove(old, key, old.Content[i+1]); err != nil {
				return err
			}
		}
	}
	for i := 0; i < len(next.Content); i += 2 {
		key, value := next.Content[i].Value, next.Content[i+1]
		prior := field(old, key)
		if prior != nil {
			if err := e.value(old, prior, field(previous, key), value); err != nil {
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

// end locates the last token of an entry without consuming the next
// entry's indentation, separator or comment.
func (e *projectEdit) end(node, parent *yaml.Node) (int, error) {
	pos := e.offset(node)
	if node.Kind == yaml.MappingNode || node.Kind == yaml.SequenceNode {
		end := pos + 1
		if len(node.Content) > 0 {
			var err error
			end, err = e.end(node.Content[len(node.Content)-1], node)
			if err != nil {
				return 0, err
			}
		}
		if node.Style&yaml.FlowStyle != 0 {
			close := byte('}')
			if node.Kind == yaml.SequenceNode {
				close = ']'
			}
			end = e.skipSpace(end)
			if end < len(e.source) && e.source[end] == ',' {
				end = e.skipSpace(end + 1)
			}
			if end < len(e.source) && e.source[end] == close {
				return end + 1, nil
			}
			return 0, fmt.Errorf("cannot locate the end of the collection at agents.yaml line %d", node.Line)
		}
		return end, nil
	}
	if node.Kind == yaml.AliasNode {
		return pos + 1 + len(node.Value), nil
	}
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
	case node.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0:
		// Block scalar content ends before the next peer key or list item.
		header, _, _ := strings.Cut(source, "\n")
		end := len(header)
		for start := end + 1; start < len(source); {
			line, _, _ := strings.Cut(source[start:], "\n")
			if strings.TrimSpace(line) != "" {
				if len(line)-len(strings.TrimLeft(line, " ")) < parent.Column {
					break
				}
				end = start + len(line)
			}
			start += len(line) + 1
		}
		return pos + len(strings.TrimSuffix(source[:end], "\r")), nil
	case !strings.HasPrefix(source, node.Value):
		// A plain value can wrap: its line breaks and indentation are folded.
		const space = " \t\r\n"
		size = 0
		for _, word := range strings.FieldsFunc(node.Value, func(r rune) bool { return strings.ContainsRune(space, r) }) {
			size = len(source) - len(strings.TrimLeft(source[size:], space))
			if !strings.HasPrefix(source[size:], word) {
				return 0, fmt.Errorf("cannot safely edit the value at agents.yaml line %d. Use a plain or quoted value and retry", node.Line)
			}
			size += len(word)
		}
	}
	return pos + size, nil
}

// skipSpace skips YAML separation between tokens, including line comments.
func (e *projectEdit) skipSpace(pos int) int {
	for pos < len(e.source) {
		switch e.source[pos] {
		case ' ', '\t', '\r', '\n':
			pos++
		case '#':
			comment, _, _ := strings.Cut(e.source[pos:], "\n")
			pos += len(comment)
		default:
			return pos
		}
	}
	return pos
}

// A comment between an entry's dash and its first key can hold a hyphen.
var entryDash = regexp.MustCompile(`(?m)^[ \t]*-`)

func (e *projectEdit) remove(parent, first, last *yaml.Node) error {
	start := e.offset(first)
	end, err := e.end(last, parent)
	if err != nil {
		return err
	}
	if parent.Style&yaml.FlowStyle != 0 {
		// A trailing comma is valid and may belong to another removal.
		comma := e.skipSpace(end)
		if comma < len(e.source) && e.source[comma] == ',' {
			e.edits = append(e.edits, replacement{comma, 1, ""})
		}
	} else if parent.Kind == yaml.SequenceNode {
		dashes := entryDash.FindAllStringIndex(e.source[:start], -1)
		if len(dashes) == 0 {
			return fmt.Errorf("cannot locate the entry at agents.yaml line %d", first.Line)
		}
		start = dashes[len(dashes)-1][1] - 1
	}
	if parent.Style&yaml.FlowStyle == 0 {
		line := strings.LastIndexByte(e.source[:start], '\n') + 1
		tail, _, newline := strings.Cut(e.source[end:], "\n")
		if strings.TrimSpace(e.source[line:start]) == "" && strings.TrimSpace(tail) == "" {
			start, end = line, end+len(tail)
			if newline {
				end++
			}
		}
	}
	e.edits = append(e.edits, replacement{start, end - start, ""})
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

func sequenceItem(sequence *yaml.Node, id string) *yaml.Node {
	if sequence != nil {
		for _, item := range sequence.Content {
			if itemID(item) == id {
				return item
			}
		}
	}
	return nil
}

func (e *projectEdit) value(parent, old, previous, next *yaml.Node) error {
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
		return e.mapping(old, previous, next)
	case old.Kind == yaml.SequenceNode && next.Kind == old.Kind:
		var removed, added []*yaml.Node
		for _, prior := range old.Content {
			id := itemID(prior)
			item := sequenceItem(next, id)
			if item == nil {
				removed = append(removed, prior)
				continue
			}
			if err := e.value(old, prior, sequenceItem(previous, id), item); err != nil {
				return err
			}
		}
		for _, item := range next.Content {
			if sequenceItem(old, itemID(item)) == nil {
				added = append(added, item)
			}
		}
		for len(removed) > 0 && len(added) > 0 {
			if err := e.value(old, removed[0], removed[0], added[0]); err != nil {
				return err
			}
			removed, added = removed[1:], added[1:]
		}
		for _, n := range removed {
			if err := e.remove(old, n, n); err != nil {
				return err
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
		end, err := e.end(old, parent)
		if err != nil {
			return err
		}
		if old.Style&(yaml.LiteralStyle|yaml.FoldedStyle) != 0 && strings.Contains(e.source[pos:end], "#") {
			return fmt.Errorf("cannot preserve comments at agents.yaml line %d. Change this value manually and retry", old.Line)
		}
		scalar := *next
		if scalar.ShortTag() == "!!str" {
			scalar.Style |= old.Style & (yaml.DoubleQuotedStyle | yaml.SingleQuotedStyle)
		}
		text, err := inlineYAML(&scalar)
		if err != nil {
			return err
		}
		e.edits = append(e.edits, replacement{pos, end - pos, text})
		return nil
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
