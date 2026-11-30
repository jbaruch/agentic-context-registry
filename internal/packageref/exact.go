package packageref

import (
	"bytes"
	"fmt"
	"strings"
)

// ReferenceError locates an unresolved owned path. Reason is safe to display
// without reproducing the source token.
type ReferenceError struct {
	Offset int
	End    int
	Reason string
	token  string
}

func (e *ReferenceError) Error() string {
	return fmt.Sprintf("owned reference %q %s", e.token, e.Reason)
}

// Keep the first-error diagnostic for callers that don't need positions.
type referenceErrors []error

func (e referenceErrors) Error() string   { return e[0].Error() }
func (e referenceErrors) Unwrap() []error { return e }

// RewriteFiles rewrites only complete, declared file paths at the same token
// boundaries used by native realization. Roots identify owned but unsupported
// paths: missing files, directory references and dynamic suffixes must refuse.
// Foreign paths and URLs retain every byte; unsupported owned positions refuse.
// checkoutLinks are repository files, valid only as literal Markdown link
// destinations in checkout documentation that will not be installed.
func RewriteFiles(content []byte, files map[string]string, roots []string, checkoutLinks map[string]bool) ([]byte, error) {
	result := make([]byte, 0, len(content))
	var problems referenceErrors
	scanner := newReferenceScanner(content)
	for scanner.index < len(content) {
		// Inspect every unsupported position, including emphasis, redirections
		// and quoted interiors. A longer foreign path or URL is not owned.
		if !scanner.atReferenceStart() && scanner.index > 0 && !pathByte(content[scanner.index-1]) && ownedPrefix(content[scanner.index:], roots) && !inURL(content, scanner.index) {
			ref := unresolvedReference(content, scanner.index, "is in an unsupported context; the file requires manual migration")
			problems = append(problems, ref)
			scanner.consume(ref.End - scanner.index)
			continue
		}
		if scanner.atReferenceStart() {
			rest := content[scanner.index:]
			carried := 0
			if rest[0] == '\\' {
				carried++
			}
			carried += assignmentWidth(rest[carried:])
			token := rest[carried:]
			if ownedPrefix(token, roots) && !inURL(content, scanner.index) {
				end := 0
				for end < len(token) && pathByte(token[end]) {
					end++
				}
				old := string(token[:end])
				next, exists := files[old]
				if !exists && carried == 0 && scanner.index == scanner.destinationAt && end < len(token) && token[end] == ')' && checkoutLinks[old] {
					next, exists = old, true
				}
				if !exists || end < len(token) && !pathTerminator(token[end]) {
					ref := unresolvedReference(content, scanner.index+carried, "is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration")
					problems = append(problems, ref)
					scanner.consume(ref.End - scanner.index)
					continue
				}
				result = append(result, rest[:carried]...)
				result = append(result, next...)
				scanner.consume(carried + end)
				continue
			}
		}
		result = append(result, content[scanner.index])
		scanner.consume(1)
	}
	switch len(problems) {
	case 0:
		return result, nil
	case 1:
		return nil, problems[0]
	default:
		return nil, problems
	}
}

func pathByte(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.ContainsRune("/._-", rune(b))
}
func pathTerminator(b byte) bool {
	return isReferenceSpace(b) || strings.ContainsRune("\"'`)]>,;:#", rune(b))
}

func unresolvedReference(content []byte, start int, reason string) *ReferenceError {
	// An owned path can begin with punctuation that is normally a token
	// terminator. Include that byte so the scanner always makes progress.
	end := start + 1
	for end < len(content) && (pathByte(content[end]) || !pathTerminator(content[end])) {
		end++
	}
	return &ReferenceError{Offset: start, End: end, Reason: reason, token: boundedToken(content[start:])}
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
		if root != "" && bytes.HasPrefix(token, []byte(root)) && (len(token) == len(root) || token[len(root)] == '/' || !pathByte(token[len(root)])) {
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
