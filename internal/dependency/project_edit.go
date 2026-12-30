package dependency

import (
	"bytes"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"unicode/utf8"

	"go.yaml.in/yaml/v4"
)

// PreserveSelectionEdit applies the proposed project changes to the transaction's original YAML.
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
	// An already canonical project can use the encoder's ordinary layout.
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
	if err := e.mapping(doc.Content[0], wanted.Content[0], len(before)); err != nil {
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
	// Marshal in flow context so a comma in a plain path or pin is quoted.
	b, err := yaml.Marshal(&yaml.Node{Kind: yaml.SequenceNode, Style: yaml.FlowStyle, Content: []*yaml.Node{&c}})
	if err != nil {
		return "", err
	}
	return strings.TrimSuffix(strings.TrimPrefix(string(b), "["), "]\n"), nil
}

func (e *projectEdit) insert(node *yaml.Node, text string) {
	offset := e.offset(node)
	e.edits = append(e.edits, replacement{offset, 0, text})
}

func (e *projectEdit) mapping(old, next *yaml.Node, limit int) error {
	for i := 0; i < len(old.Content); i += 2 {
		key, prior := old.Content[i], old.Content[i+1]
		if key.ShortTag() == "!!merge" {
			continue
		}
		end := e.entryLimit(old, i+2, limit)
		value := field(next, key.Value)
		if value == nil {
			// A missing encoded field can also be an unchanged explicit default.
			var decoded any
			if err := prior.Decode(&decoded); err != nil {
				return err
			}
			if decoded == nil || reflect.ValueOf(decoded).IsZero() || prior.Kind == yaml.SequenceNode && len(prior.Content) == 0 {
				continue
			}
			if err := e.removeEntry(old, key, prior, end); err != nil {
				return err
			}
		} else if err := e.value(prior, value, end); err != nil {
			return err
		}
	}
	for i := 0; i < len(next.Content); i += 2 {
		key, value := next.Content[i].Value, next.Content[i+1]
		if field(old, key) != nil {
			continue
		}
		if field(old, "<<") != nil {
			var inherited map[string]any
			var proposed any
			if err := old.Decode(&inherited); err != nil {
				return err
			}
			if err := value.Decode(&proposed); err != nil {
				return err
			}
			if prior, found := inherited[key]; found && reflect.DeepEqual(prior, proposed) {
				continue
			}
		}
		add, err := inlineYAML(value)
		if err != nil {
			return err
		}
		if old.Style&yaml.FlowStyle != 0 {
			e.edits = append(e.edits, replacement{e.offset(old) + 1, 0, key + ": " + add + ", "})
		} else {
			first := old.Content[0]
			for j := 0; j < len(old.Content); j += 2 {
				if field(next, old.Content[j].Value) != nil {
					first = old.Content[j]
					break
				}
			}
			e.insert(first, key+": "+add+e.newline+strings.Repeat(" ", first.Column-1))
		}
	}
	return nil
}

// entryLimit bounds a block entry by the next sibling, or by its parent's end.
func (e *projectEdit) entryLimit(parent *yaml.Node, next int, limit int) int {
	if next >= len(parent.Content) {
		return limit
	}
	return e.entryStart(parent, parent.Content[next])
}

func (e *projectEdit) entryStart(parent, n *yaml.Node) int {
	pos := e.offset(n)
	if parent.Kind != yaml.SequenceNode || parent.Style&yaml.FlowStyle != 0 {
		return pos
	}
	// A list marker may be on its own line, before a comment or the value.
	for pos > 0 {
		line := strings.LastIndexByte(e.source[:pos], '\n') + 1
		marker := line + parent.Column - 1
		if marker < pos && e.source[marker] == '-' {
			return marker
		}
		pos = line - 1
	}
	return -1
}

// inlineEnd finds the end of a flow value using the parser's last child so
// delimiters inside nested or quoted values do not terminate the edit.
func (e *projectEdit) inlineEnd(n *yaml.Node) (int, error) {
	pos := e.offset(n)
	if n.Style&yaml.FlowStyle != 0 && (n.Kind == yaml.MappingNode || n.Kind == yaml.SequenceNode) {
		end := pos + 1
		if len(n.Content) != 0 {
			var err error
			end, err = e.inlineEnd(n.Content[len(n.Content)-1])
			if err != nil {
				return 0, err
			}
		}
		for end < len(e.source) {
			switch e.source[end] {
			case ']', '}':
				return end + 1, nil
			case ',', ' ', '\t', '\r', '\n':
				end++
			case '#':
				end = e.lineEnd(end)
			default:
				return 0, fmt.Errorf("cannot locate end of collection at agents.yaml line %d", n.Line)
			}
		}
	}
	if n.Kind == yaml.AliasNode && strings.HasPrefix(e.source[pos:], "*"+n.Value) {
		return pos + 1 + len(n.Value), nil
	}
	if n.Kind == yaml.ScalarNode {
		if pos < len(e.source) && (e.source[pos] == '\'' || e.source[pos] == '"') {
			quote := e.source[pos]
			for i := pos + 1; i < len(e.source); i++ {
				if quote == '"' && e.source[i] == '\\' {
					i++
				} else if e.source[i] == quote {
					if quote == '\'' && i+1 < len(e.source) && e.source[i+1] == quote {
						i++
					} else {
						return i + 1, nil
					}
				}
			}
		} else if strings.HasPrefix(e.source[pos:], n.Value) {
			return pos + len(n.Value), nil
		}
	}
	return 0, fmt.Errorf("cannot safely edit YAML value at agents.yaml line %d", n.Line)
}

func (e *projectEdit) lineEnd(pos int) int {
	if newline := strings.IndexByte(e.source[pos:], '\n'); newline >= 0 {
		return pos + newline + 1
	}
	return len(e.source)
}

func (e *projectEdit) removeEntry(parent, first, last *yaml.Node, limit int) error {
	start := e.entryStart(parent, first)
	if start < 0 || limit < start {
		return fmt.Errorf("cannot locate entry at agents.yaml line %d", first.Line)
	}
	if parent.Style&yaml.FlowStyle != 0 {
		end, err := e.inlineEnd(last)
		if err != nil {
			return err
		}
		// Leave surrounding whitespace and comments. A trailing comma is legal.
		for comma := end; comma < limit; comma++ {
			switch e.source[comma] {
			case ' ', '\t', '\r', '\n':
				continue
			case '#':
				comma = e.lineEnd(comma) - 1
				continue
			case ',':
				e.edits = append(e.edits, replacement{comma, 1, ""})
			}
			break
		}
		e.edits = append(e.edits, replacement{start, end - start, ""})
		return nil
	}
	begin := strings.LastIndexByte(e.source[:start], '\n') + 1
	end := e.lineEnd(start)
	for pos := end; pos < limit; {
		next := e.lineEnd(pos)
		line := e.source[pos:min(next, limit)]
		if strings.HasPrefix(line, "...") || strings.HasPrefix(line, "---") {
			words := strings.Fields(line)
			if words[0] == "..." || words[0] == "---" {
				break
			}
		}
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			end = next
		}
		pos = next
	}
	// The first key in a block list item can share its line with the dash.
	if strings.TrimSpace(e.source[begin:start]) == "-" {
		begin = start
		e.edits = append(e.edits, replacement{begin, end - begin, e.newline})
	} else {
		e.edits = append(e.edits, replacement{begin, end - begin, ""})
	}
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
func (e *projectEdit) value(old, next *yaml.Node, limit int) error {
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
		return e.mapping(old, next, limit)
	case old.Kind == yaml.SequenceNode && next.Kind == old.Kind:
		var removed, added []*yaml.Node
		for index, prior := range old.Content {
			i := slices.IndexFunc(next.Content, func(n *yaml.Node) bool { return itemID(n) == itemID(prior) })
			if i < 0 {
				removed = append(removed, prior)
				continue
			}
			if err := e.value(prior, next.Content[i], e.entryLimit(old, index+1, limit)); err != nil {
				return err
			}
		}
		for _, item := range next.Content {
			if !slices.ContainsFunc(old.Content, func(n *yaml.Node) bool { return itemID(n) == itemID(item) }) {
				added = append(added, item)
			}
		}
		for len(removed) > 0 && len(added) > 0 && removed[0].Kind == yaml.ScalarNode {
			if err := e.value(removed[0], added[0], limit); err != nil {
				return err
			}
			removed, added = removed[1:], added[1:]
		}
		for _, n := range removed {
			end := e.entryLimit(old, slices.Index(old.Content, n)+1, limit)
			if err := e.removeEntry(old, n, n, end); err != nil {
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
				pos := e.offset(old)
				line := strings.LastIndexByte(e.source[:pos], '\n') + 1
				e.edits = append(e.edits, replacement{line, 0, e.source[line:pos] + "- " + text + e.newline})
			}
		}
		return nil
	case old.Kind == yaml.ScalarNode && next.Kind == yaml.ScalarNode:
		pos := e.offset(old)
		end, err := e.inlineEnd(old)
		if err != nil {
			return err
		}
		value := *next
		value.Style |= old.Style & (yaml.DoubleQuotedStyle | yaml.SingleQuotedStyle)
		text, err := inlineYAML(&value)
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
