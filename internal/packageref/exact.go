package packageref

import (
	"bytes"
	"fmt"
	"strings"
)

// RewriteFiles rewrites only complete, declared file paths at the same token
// boundaries used by native realization. Roots identify owned but unsupported
// paths: missing files, directory references and dynamic suffixes must refuse.
// Foreign paths and URLs retain every byte; unsupported owned positions refuse.
func RewriteFiles(content []byte, files map[string]string, roots []string) ([]byte, error) {
	return rewriteFiles(content, files, roots, nil, nil)
}

type MarkdownRangeKind uint8

const (
	MarkdownDestination MarkdownRangeKind = iota
	MarkdownCode
	MarkdownOpaque
)

// MarkdownRange is a half-open byte range bounded by Markdown structure. Code
// spans include their delimiters, and destinations exclude theirs. Opaque ranges
// bypass path lookup. Ranges are ordered and nonoverlapping. For code, Offsets
// maps Decoded bytes to the raw source.
type MarkdownRange struct {
	Start, End int
	Kind       MarkdownRangeKind
	Decoded    []byte
	Offsets    []int
	TableCell  bool
}

// RewriteMarkdownFiles resolves exact code spans against declared. An empty
// destination means the spelling maps to more than one file. Otherwise the
// spelling and destination share the artifact path as a suffix. Link
// destinations and their relative pre-fragment paths use only the skill-file map.
func RewriteMarkdownFiles(content []byte, files map[string]string, roots []string, ranges []MarkdownRange, declared map[string]string) ([]byte, error) {
	return rewriteFiles(content, files, roots, ranges, declared)
}

func rewriteFiles(content []byte, files map[string]string, roots []string, ranges []MarkdownRange, declared map[string]string) ([]byte, error) {
	result := make([]byte, 0, len(content))
	scanner := newReferenceScanner(content)
	for scanner.index < len(content) {
		limit := len(content)
		if len(ranges) > 0 {
			r := ranges[0]
			if scanner.index == r.Start {
				var err error
				result, err = appendMarkdownFileRange(result, content, r, files, roots, declared)
				if err != nil {
					return nil, err
				}
				// Advance on the original bytes so a range does not create a new token start.
				scanner.consume(r.End - r.Start)
				ranges = ranges[1:]
				continue
			}
			limit = r.Start
		}
		rest := content[scanner.index:limit]
		token, carried, width, err := ownedFileToken(scanner, rest, roots)
		if err != nil {
			return nil, err
		}
		if token != nil {
			next, exists := files[string(token[:width])]
			end := scanner.index + carried + width
			if !exists || end < len(content) && !pathTerminator(content[end]) {
				return nil, incompleteFileReference(boundedToken(token))
			}
			result = append(result, rest[:carried]...)
			result = append(result, next...)
			scanner.consume(carried + width)
			continue
		}
		result = append(result, rest[0])
		scanner.consume(1)
	}
	return result, nil
}

func appendMarkdownFileRange(result, content []byte, r MarkdownRange, files map[string]string, roots []string, declared map[string]string) ([]byte, error) {
	raw := content[r.Start:r.End]
	switch r.Kind {
	case MarkdownOpaque:
		return append(result, raw...), nil
	case MarkdownDestination:
		if next, exists := files[string(raw)]; exists {
			return append(result, next...), nil
		}
		// Unmapped destinations with backticks remain opaque URL text.
		if bytes.ContainsRune(raw, '`') {
			return append(result, raw...), nil
		}
		if fragment := bytes.IndexByte(raw, '#'); fragment > 0 {
			path := string(raw[:fragment])
			first, _, _ := strings.Cut(path, "/")
			if next, exists := files[path]; exists && !strings.ContainsRune(first, ':') {
				result = append(result, next...)
				return append(result, raw[fragment:]...), nil
			}
		}
		if ownedPrefix(raw, roots) {
			return nil, incompleteFileReference(boundedToken(raw))
		}
		return append(result, raw...), nil
	}
	interior := r.Decoded
	if next, exists := declared[string(interior)]; exists {
		if next == "" {
			return nil, fmt.Errorf("owned reference %q has multiple declared file destinations; choose the intended path and migrate the file manually", interior)
		}
		if next == string(interior) {
			return append(result, raw...), nil
		}
		return spliceMarkdownPath(result, content, r, next)
	}
	// Do not search multiline examples for embedded operands. An owned path
	// at the start still needs a diagnosis if the entire value did not resolve.
	multiline := bytes.ContainsRune(raw, '\n')
	if multiline && !ownedPrefix(interior, roots) {
		return append(result, raw...), nil
	}
	scanner := newReferenceScanner(interior)
	for scanner.index < len(interior) {
		token, carried, width, err := ownedFileToken(scanner, interior[scanner.index:], roots)
		if err != nil {
			return nil, err
		}
		if token != nil {
			old := string(token[:width])
			destination := declared[old]
			// Supported skill operands that already name their destination need
			// no edit. Still check the rest of the command for paths that move.
			complete := width == len(token) || isReferenceSpace(token[width]) || scanner.index+carried+width == scanner.terminatorAt
			if !multiline && destination != "" && destination == old && files[old] == old && complete {
				scanner.consume(carried + width)
				continue
			}
			if destination != "" {
				return nil, fmt.Errorf("owned reference %q does not occupy the entire Markdown code span; migrate the compound reference manually", boundedToken(token))
			}
			if scanner.index == 0 && carried == 0 && bytes.ContainsRune(interior, ' ') {
				return nil, incompleteFileReference(string(interior))
			}
			return nil, incompleteFileReference(boundedToken(token))
		}
		scanner.consume(1)
	}
	return append(result, raw...), nil
}

func spliceMarkdownPath(result, content []byte, r MarkdownRange, next string) ([]byte, error) {
	old := r.Decoded
	oldPrefix, newPrefix := len(old), len(next)
	// Retain the longest shared sequence of whole components in its authored form.
	for i, j := oldPrefix, newPrefix; i > 0 && j > 0 && old[i-1] == next[j-1]; {
		i--
		j--
		if (i == 0 || old[i-1] == '/') && (j == 0 || next[j-1] == '/') {
			oldPrefix, newPrefix = i, j
		}
	}
	anchor := func(i int) int {
		at := r.Offsets[i]
		if before := content[at-1]; before == '\r' && content[at] == '\n' ||
			r.TableCell && before == '\\' && old[i] == '|' {
			at-- // Keep the complete CRLF or pipe escape with the retained byte.
		}
		return at
	}
	start, end := anchor(0), anchor(oldPrefix)
	prefix := next[:newPrefix]
	raw := content[r.Start:r.End]
	delimiter := len(raw) - len(bytes.TrimLeft(raw, "`"))
	// The new prefix cannot join the opener, change padding normalization,
	// or introduce a run of backticks that the parser would close on.
	unsafe := strings.ContainsAny(prefix, "\r\n") || start == r.Start+delimiter &&
		(next[0] == '`' || next[0] == ' ' && next[len(next)-1] == ' ')
	for rest := prefix; !unsafe; {
		i := strings.IndexByte(rest, '`')
		if i < 0 {
			break
		}
		trimmed := strings.TrimLeft(rest[i:], "`")
		unsafe = len(rest)-i-len(trimmed) == delimiter
		rest = trimmed
	}
	if unsafe {
		return nil, fmt.Errorf("owned reference %q maps to %q, which cannot be represented with the existing Markdown code delimiters and padding; migrate the file manually", old, next)
	}
	if r.TableCell {
		prefix = strings.ReplaceAll(prefix, "|", `\|`)
	}
	result = append(result, content[r.Start:start]...)
	result = append(result, prefix...)
	return append(result, content[end:r.End]...), nil
}

func ownedFileToken(scanner *referenceScanner, rest []byte, roots []string) (token []byte, carried, width int, err error) {
	if !scanner.atReferenceStart() {
		// Refuse owned paths in unsupported positions such as redirections,
		// emphasis and quoted interiors, but not longer foreign paths or URLs.
		if scanner.index > 0 && !pathByte(scanner.content[scanner.index-1]) && ownedPrefix(rest, roots) && !inURL(scanner.content, scanner.index) {
			return nil, 0, 0, fmt.Errorf("owned reference %q is in an unsupported context; the file requires manual migration", boundedToken(rest))
		}
		return nil, 0, 0, nil
	}
	if rest[0] == '\\' {
		carried++
	}
	carried += assignmentWidth(rest[carried:])
	token = rest[carried:]
	if !ownedPrefix(token, roots) || inURL(scanner.content, scanner.index) {
		return nil, 0, 0, nil
	}
	for width < len(token) && pathByte(token[width]) {
		width++
	}
	return token, carried, width, nil
}

func incompleteFileReference(path string) error {
	return fmt.Errorf("owned reference %q is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration", path)
}

func pathByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.ContainsRune("/._-", rune(b))
}
func pathTerminator(b byte) bool {
	return isReferenceSpace(b) || strings.ContainsRune("\"'`)]>,;:#", rune(b))
}
func boundedToken(token []byte) string {
	end := 0
	for end < len(token) && end < 160 && !isReferenceSpace(token[end]) {
		end++
	}
	return string(token[:end])
}

// Roots may name directories or individual artifacts. Match a whole path
// component so similarly named foreign artifacts are not mistaken for ours.
func ownedPrefix(token []byte, roots []string) bool {
	for _, root := range roots {
		root = strings.TrimSuffix(root, "/")
		if bytes.HasPrefix(token, []byte(root)) && (len(token) == len(root) || token[len(root)] == '/' || !pathByte(token[len(root)])) {
			return true
		}
	}
	return false
}

func inURL(content []byte, index int) bool {
	start := index
	for start > 0 && !isReferenceSpace(content[start-1]) {
		start--
	}
	return bytes.Contains(content[start:index], []byte("://"))
}
