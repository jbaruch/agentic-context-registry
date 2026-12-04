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
// An empty destination in files marks an owned spelling that cannot be rewritten.
func RewriteFiles(content []byte, files map[string]string, roots []string) ([]byte, error) {
	return rewriteFiles(content, files, roots, nil, nil, nil)
}

type MarkdownRangeKind uint8

const (
	MarkdownDestination MarkdownRangeKind = iota
	MarkdownCode
	MarkdownOpaque
	pythonDocstringDirectory // native-only range from the Python file renderer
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
	attached   bool // the Markdown opener is embedded in an ordinary word
}

// RewriteMarkdownFiles resolves exact code spans against declared. An empty
// destination in declared means the spelling maps to more than one file.
// Otherwise the spelling and destination share the artifact path as a suffix.
// Link destinations and their pre-fragment paths use only the skill-file map.
// Whole owned operands may start with one optional ./.
func RewriteMarkdownFiles(content []byte, files map[string]string, roots []string, ranges []MarkdownRange, declared map[string]string) ([]byte, error) {
	return rewriteFiles(content, files, roots, ranges, declared, nil)
}

// FileOperand locates the original and emitted spellings of a resolved path.
// Both spans are half-open byte offsets in their respective images. Destination
// excludes Markdown escapes added when emitting the path.
type FileOperand struct {
	SourceStart, SourceEnd int
	OutputStart, OutputEnd int
	Destination            string
}

// RewriteShippedMarkdownFiles does not let attached operands retain a checkout
// path that native realization will skip. The caller can prove and mask exact
// operands before this fallback scan. The returned operands let the caller
// check the rest against the final rendered context, including canonical paths.
// A quote surrounding a code span in the body may close in a different place
// after the native prefix is added, so it does not suppress operand evidence.
func RewriteShippedMarkdownFiles(content []byte, files map[string]string, roots []string, ranges []MarkdownRange, declared map[string]string) ([]byte, []FileOperand, error) {
	var operands []FileOperand
	result, err := rewriteFiles(content, files, roots, ranges, declared, &operands)
	if err != nil {
		return nil, nil, err
	}
	return result, operands, nil
}

// MarkdownNativeBoundary is the diagnostic for a path that native realization skips.
const MarkdownNativeBoundary = "Markdown operand does not have a native rebasing boundary"

func appendFileOperand(result []byte, operands *[]FileOperand, start, end int, raw, destination string) []byte {
	if operands != nil {
		*operands = append(*operands, FileOperand{start, end, len(result), len(result) + len(raw), destination})
	}
	return append(result, raw...)
}

func rewriteFiles(content []byte, files map[string]string, roots []string, ranges []MarkdownRange, declared map[string]string, operands *[]FileOperand) ([]byte, error) {
	result := make([]byte, 0, len(content))
	var problems referenceErrors
	scanner := newReferenceScanner(content)
	for scanner.index < len(content) {
		limit := len(content)
		if len(ranges) > 0 {
			r := ranges[0]
			if scanner.index == r.Start {
				var err error
				result, err = appendMarkdownFileRange(result, content, r, files, roots, declared, operands)
				if err != nil {
					if refs, ok := err.(referenceErrors); ok {
						problems = append(problems, refs...)
					} else {
						problems = append(problems, err)
					}
				}
				// Advance on the original bytes so a range does not create a new token start.
				scanner.consume(r.End - r.Start)
				ranges = ranges[1:]
				continue
			}
			limit = r.Start
		}
		rest := content[scanner.index:limit]
		token, carried, width, _, err := ownedFileToken(scanner, rest, roots, false, false)
		if err != nil {
			ref := err
			problems = append(problems, ref)
			scanner.consume(ref.End - scanner.index)
			continue
		}
		if token != nil {
			next := files[string(token[:width])]
			end := scanner.index + carried + width
			if next == "" || end < len(content) && !pathTerminator(content[end]) {
				ref := unresolvedReference(rest, carried, incompleteReference)
				ref.Offset += scanner.index
				ref.End += scanner.index
				problems = append(problems, ref)
				scanner.consume(ref.End - scanner.index)
				continue
			}
			result = append(result, rest[:carried]...)
			result = appendFileOperand(result, operands, scanner.index+carried, end, next, next)
			scanner.consume(carried + width)
			continue
		}
		result = append(result, rest[0])
		scanner.consume(1)
	}
	if len(problems) != 0 {
		return nil, problems
	}
	return result, nil
}

func appendMarkdownFileRange(result, content []byte, r MarkdownRange, files map[string]string, roots []string, declared map[string]string, evidence *[]FileOperand) ([]byte, error) {
	shipped := evidence != nil
	raw := content[r.Start:r.End]
	switch r.Kind {
	case MarkdownOpaque:
		return append(result, raw...), nil
	case MarkdownDestination:
		if next, exists := MarkdownFileDestination(raw, files, roots); exists {
			if next == "" {
				return nil, unresolvedReference(content[:r.End], r.Start, incompleteReference)
			}
			if r.attached {
				if shipped {
					return nil, unresolvedReference(content[:r.End], r.Start, MarkdownNativeBoundary)
				}
				return append(result, raw...), nil
			}
			return appendFileOperand(result, evidence, r.Start, r.End, next, next), nil
		}
		operand := markdownOperand(raw, roots)
		// Keep the opaque backtick fallback unless the leading ./ identified
		// an explicitly checkout-relative owned path.
		if len(operand) == len(raw) && bytes.ContainsRune(raw, '`') {
			return append(result, raw...), nil
		}
		if ownedPrefix(operand, roots) {
			return nil, unresolvedReference(content[:r.End], r.Start, incompleteReference)
		}
		return append(result, raw...), nil
	}
	interior := r.Decoded
	operand := markdownOperand(interior, roots)
	if next, exists := declared[string(operand)]; exists {
		if next == "" {
			return nil, &ReferenceError{Offset: r.Start, End: r.End, token: string(interior), Reason: "has multiple declared file destinations; choose the intended path and migrate the file manually"}
		}
		if r.attached && shipped && (files[string(operand)] != "" || next != string(interior)) {
			return nil, &ReferenceError{Offset: r.Start, End: r.End, token: string(interior), Reason: MarkdownNativeBoundary}
		}
		if r.attached || next == string(interior) {
			return append(result, raw...), nil
		}
		start, end, replacement, err := MarkdownCodePathEdit(content, r, next)
		if err != nil {
			return nil, err
		}
		result = append(result, content[r.Start:start]...)
		result = appendFileOperand(result, evidence, start, end, replacement, next)
		return append(result, content[end:r.End]...), nil
	}
	next, owned := files[string(operand)]
	if (owned && next == "") || (!r.attached && len(operand) != len(interior)) {
		return nil, &ReferenceError{Offset: r.Start, End: r.End, token: boundedToken(interior), Reason: incompleteReference}
	}
	// Keep ordinary multiline examples opaque unless they lead with an owned
	// path. An attached span has its own first-word boundary, independent of
	// whether the parser folded a line ending into the whitespace after it.
	multiline := bytes.ContainsRune(raw, '\n')
	attachedEnd := r.attachedCodeOperandEnd()
	if multiline && !r.attached && !ownedPrefix(operand, roots) {
		return append(result, raw...), nil
	}
	scanner := newReferenceScanner(interior)
	var operands markdownOperands
	last := r.Start
	var problems referenceErrors
	locate := func(ref *ReferenceError) {
		ref.Offset, ref.End = r.Offsets[ref.Offset], r.Offsets[ref.End-1]+1
		problems = append(problems, ref)
	}
	for scanner.index < len(interior) {
		attached := scanner.index < attachedEnd
		laterAttached := r.attached && !attached
		laterShipped := laterAttached && shipped
		quoted := attached && scanner.inArgument(scanner.index)
		if quoted && scanner.index == scanner.argumentFrom {
			start, end := scanner.index, scanner.argumentTo
			value := interior[start:end]
			operand := markdownOperand(value, roots)
			if ownedPrefix(operand, roots) && !inURL(interior, start) {
				start += len(value) - len(operand)
				if reason := attachedQuotedPathReason(operand, end+1 == attachedEnd, files, declared, shipped); reason != "" {
					locate(&ReferenceError{Offset: start, End: end, token: string(operand), Reason: reason})
				}
				scanner.consume(end + 1 - scanner.index)
				continue
			}
		}
		// Recognize checkout spelling on later operands only when they must
		// resolve in shipped Markdown. The same file checks apply either way.
		token, carried, width, relative, err := ownedFileToken(scanner, interior[scanner.index:], roots, attached || laterShipped, laterShipped)
		if err != nil {
			advance := err.End - scanner.index
			locate(err)
			scanner.consume(advance)
			continue
		}
		if token != nil {
			old := string(token[:width])
			destination := declared[old]
			start := scanner.index + carried
			end := start + width
			relativeAlias := laterAttached && relative != 0
			if relativeAlias {
				// Include ./ in both the edit and any refusal for this alias.
				start -= relative
			}
			complete := !quoted && (width == len(token) || isReferenceSpace(token[width]) || end == scanner.terminatorAt)
			if laterAttached {
				complete = operands.isCompletePath(interior, start, end, laterShipped)
			}
			// Attachment suppresses edits, not checks for invalid owned paths.
			if attached && complete && destination != "" {
				if shipped {
					locate(&ReferenceError{Offset: start, End: start + width, token: old, Reason: MarkdownNativeBoundary})
				}
				scanner.consume(carried + width)
				continue
			}
			skillOperand := complete && destination != "" && files[old] == destination
			// A later operand with a published skill destination can use its
			// checkout alias. Ordinary spans keep the installed-alias-only rule.
			if skillOperand && (!multiline || laterAttached) && destination == old && !relativeAlias {
				if shipped {
					start, end := r.Offsets[start], r.Offsets[end-1]+1
					result = append(result, content[last:start]...)
					result = appendFileOperand(result, evidence, start, end, string(content[start:end]), destination)
					last = end
				}
				scanner.consume(carried + width)
				continue
			}
			// A newly admitted alias must stay one literal word after editing.
			staticAttachedFile := laterAttached && !strings.HasSuffix(destination, "/") && strings.IndexFunc(destination, func(c rune) bool {
				return c > 127 || !pathByte(byte(c))
			}) < 0
			if skillOperand && width > 0 && (staticAttachedFile || !relativeAlias && !multiline && strings.HasPrefix(old, tesslInstalledRoot)) &&
				r.Offsets[end-1]-r.Offsets[start] == end-start-1 &&
				!strings.ContainsAny(destination, " \t\r\n`") {
				start, end := r.Offsets[start], r.Offsets[end-1]+1
				result = append(result, content[last:start]...)
				replacement := destination
				if r.TableCell {
					replacement = strings.ReplaceAll(destination, "|", `\|`)
				}
				result = appendFileOperand(result, evidence, start, end, replacement, destination)
				last = end
				scanner.consume(carried + width)
				continue
			}
			reason := incompleteReference
			if destination != "" {
				reason = compoundReference
			}
			ref := unresolvedReference(interior, start, reason)
			if destination == "" && scanner.index == 0 && carried == 0 && bytes.ContainsRune(interior, ' ') {
				ref.token = string(interior)
			}
			advance := ref.End - scanner.index
			locate(ref)
			scanner.consume(advance)
			continue
		}
		scanner.consume(1)
	}
	if len(problems) != 0 {
		return nil, problems
	}
	return append(result, content[last:r.End]...), nil
}

// Quotes preserve whitespace in the value, not a second argument boundary.
// Accept an exact literal only, without interpreting escapes or joined words.
func attachedQuotedPathReason(operand []byte, whole bool, files, declared map[string]string, shipped bool) string {
	old := string(operand)
	if target, owned := files[old]; (owned && target == "") || declared[old] == "" {
		return incompleteReference
	}
	for _, b := range operand {
		if !pathByte(b) && !isReferenceSpace(b) {
			return compoundReference
		}
	}
	if !whole {
		return compoundReference
	}
	if shipped {
		return MarkdownNativeBoundary
	}
	return ""
}

// MarkdownFileDestination selects a declared file for a parser-confirmed
// destination. A whole spelling takes precedence over a path with a fragment.
// An empty target with a true match is owned but cannot be rewritten.
func MarkdownFileDestination(raw []byte, files map[string]string, roots []string) (string, bool) {
	operand := markdownOperand(raw, roots)
	if next, exists := files[string(operand)]; exists {
		return next, true
	}
	if fragment := bytes.IndexByte(operand, '#'); fragment > 0 {
		path := string(operand[:fragment])
		first, _, _ := strings.Cut(path, "/")
		if next, exists := files[path]; exists && !strings.ContainsRune(first, ':') {
			if next == "" {
				return "", true
			}
			return next + string(operand[fragment:]), true
		}
	}
	return "", false
}

// Normalize one checkout-relative prefix only for an owned Markdown operand.
// Keep original bytes for foreign paths and for source positions.
func markdownOperand(raw []byte, roots []string) []byte {
	if local, prefixed := bytes.CutPrefix(raw, []byte("./")); prefixed && ownedPrefix(local, roots) {
		return local
	}
	return raw
}

// MarkdownCodePathEdit returns the source bounds and raw replacement of a
// changed, exact code-span operand, excluding its delimiters and padding.
func MarkdownCodePathEdit(content []byte, r MarkdownRange, next string) (start, end int, replacement string, err error) {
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
	start, end = anchor(0), r.Offsets[len(old)-1]+1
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
		return 0, 0, "", &ReferenceError{Offset: r.Start, End: r.End, token: string(old), Reason: "cannot be represented with the existing Markdown code delimiters and padding; migrate the file manually"}
	}
	if r.TableCell {
		prefix = strings.ReplaceAll(prefix, "|", `\|`)
	}
	if oldPrefix < len(old) {
		prefix += string(content[anchor(oldPrefix):end])
	}
	return start, end, prefix, nil
}

// markdownOperands checks successive lookup candidates against complete words
// in the decoded span. Unlike lookup, it never drops a backslash or treats
// quoted or escaped whitespace as a separator. It does not decode values.
type markdownOperands struct{ start, end int }

func (o *markdownOperands) isCompletePath(content []byte, start, end int, allowTrailingEmptyQuotes bool) bool {
	for o.end <= start {
		o.start = o.end
		for o.start < len(content) && isMarkdownOperandSeparator(content[o.start]) {
			o.start++
		}
		o.end = markdownWordEnd(content, o.start)
	}
	first, last := o.start, o.end
	first += emptyQuotePrefixWidth(content[first:last])
	if width := assignmentWidth(content[first:last]); width != 0 {
		first += width
		first += emptyQuotePrefixWidth(content[first:last])
	}
	// Match the path itself, or one quoted value containing exactly the path.
	// Consume the value's closing quote before checking for empty suffix pairs.
	if first != start {
		if start != first+1 || end >= last || (content[first] != '\'' && content[first] != '"') || content[end] != content[first] {
			return false
		}
		end++
	}
	// Shipped operands keep empty quotes on either edge. Reject other suffix
	// bytes and leave the quote pairs outside the path edit.
	return end == last || allowTrailingEmptyQuotes && end < last && emptyQuotePrefixWidth(content[end:last]) == last-end
}

// Count consecutive literal empty quote pairs from the given edge. Their
// bytes remain outside the path edit.
func emptyQuotePrefixWidth(word []byte) int {
	var width int
	for width+1 < len(word) && (word[width] == '\'' || word[width] == '"') && word[width+1] == word[width] {
		width += 2
	}
	return width
}

func markdownWordEnd(content []byte, start int) int {
	var quote byte
	for i := start; i < len(content); i++ {
		b := content[i]
		switch {
		case b == '\\' && quote != '\'' && i+1 < len(content):
			i++ // Keep the escaped byte in the same word, without decoding it.
		case quote != 0:
			if b == quote {
				quote = 0
			}
		case b == '\'' || b == '"':
			quote = b
		case isMarkdownOperandSeparator(b):
			return i
		}
	}
	return len(content)
}

// Logical Markdown code has already folded LF and CRLF to spaces. VT, FF
// and bare CR still belong to the word, even if lookup sees a boundary there.
func isMarkdownOperandSeparator(b byte) bool { return b == ' ' || b == '\t' }

func ownedFileToken(scanner *referenceScanner, rest []byte, roots []string, allowRelative, rejectRelativeInterior bool) (token []byte, carried, width, relative int, err *ReferenceError) {
	if !scanner.atReferenceStart() {
		// Refuse owned paths in unsupported positions such as redirections,
		// emphasis and quoted interiors, but not longer foreign paths or URLs.
		operand := rest
		if rejectRelativeInterior {
			operand = markdownOperand(rest, roots)
		}
		if scanner.index > 0 && !pathByte(scanner.content[scanner.index-1]) && ownedPrefix(operand, roots) && !inURL(scanner.content, scanner.index) {
			return nil, 0, 0, 0, unresolvedReference(scanner.content[:scanner.index+len(rest)], scanner.index, "is in an unsupported context; the file requires manual migration")
		}
		return nil, 0, 0, 0, nil
	}
	if rest[0] == '\\' {
		carried++
	}
	carried += assignmentWidth(rest[carried:])
	token = rest[carried:]
	if allowRelative {
		local := markdownOperand(token, roots)
		relative = len(token) - len(local)
		carried += relative
		token = local
	}
	if !ownedPrefix(token, roots) || inURL(scanner.content, scanner.index) {
		return nil, 0, 0, 0, nil
	}
	for width < len(token) && pathByte(token[width]) {
		width++
	}
	return token, carried, width, relative, nil
}

const incompleteReference = "is not a complete declared file path; missing destinations, dynamic suffixes or unsupported punctuation require manual migration"
const compoundReference = "does not occupy the entire Markdown code span; migrate the compound reference manually"

func unresolvedReference(content []byte, start int, reason string) *ReferenceError {
	// An owned path can begin with punctuation that is normally a token
	// terminator. Include that byte so the scanner always makes progress.
	end := start + 1
	for end < len(content) && (pathByte(content[end]) || !pathTerminator(content[end])) {
		end++
	}
	return &ReferenceError{Offset: start, End: end, Reason: reason, token: boundedToken(content[start:])}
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
