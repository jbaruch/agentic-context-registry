package producerconvert

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
)

// Keep directory authority separate from the exact-file map. Only a successful
// manifest mapping and its distribution inventory can populate this lookup.
type directoryReferences struct {
	selected, installed string
	retained            tree
	skills              []manifest.SkillArtifact
	published           []string // sorted package-relative paths
	checkout            *os.Root
	absentCheckoutPaths map[string]bool
}

// A planned regular file only proves retention if publication would see it too.
// Intersect with the worktree listing so index-only paths are not evidence.
func publishableSkillFiles(ctx context.Context, packageRoot string, planned []string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	list, err := publish.PackageListing(ctx, packageRoot)
	if err != nil {
		return nil, skillInventoryError(packageRoot, "identify the Git worktree with git rev-parse", err)
	}
	if list == nil {
		return planned, nil
	}
	names, err := list(".", true)
	if err != nil {
		return nil, skillInventoryError(packageRoot, "list package files with git ls-files", err)
	}
	visible := make(map[string]bool, len(names))
	for _, name := range names {
		visible[name] = true
	}
	return slices.DeleteFunc(slices.Clone(planned), func(name string) bool { return !visible[name] }), nil
}

func skillInventoryError(root, action string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("Git skill inventory timed out trying to %s in %q; verify Git responds in that checkout, then retry: %w", action, root, err)
	}
	return err
}

// Name a single skill's complete tree or a materialized subdirectory. An
// overlapping skill makes both the shared tree and an aggregate ambiguous,
// even if byte-for-byte copies of some files would exist under both mounts.
func (r directoryReferences) resolve(stem string) (relative, skillRoot, problem string) {
	if stem == strings.TrimSuffix(r.installed, "/") {
		return "", "", "Tessl package-wide installation root has no single skill destination"
	}
	relative, owned := strings.CutPrefix(stem, r.installed)
	if !owned {
		return "", "", "Tessl mount operand does not name the selected package's exact installation path"
	}
	skillRoot, problem = r.retainedDirectoryOwner(relative)
	if problem != "" {
		return "", "", "Tessl " + problem
	}
	return relative, skillRoot, ""
}

func (r directoryReferences) retainedDirectoryOwner(relative string) (skillRoot, problem string) {
	if !literalDirectory(relative) || runtimeSemanticOperation([]byte(relative)) {
		return "", "directory operand is not a supported static path"
	}
	for _, skill := range r.skills {
		if strings.HasPrefix(skill.Path, relative+"/") {
			return "", "directory operand aggregates a declared skill without an equivalent mount"
		}
		if relative == skill.Path || strings.HasPrefix(relative, skill.Path+"/") {
			if skillRoot != "" {
				return "", "directory operand has more than one declared skill owner"
			}
			skillRoot = skill.Path
		}
	}
	prefix := relative + "/"
	i, _ := slices.BinarySearch(r.published, prefix)
	if skillRoot == "" || i == len(r.published) || !strings.HasPrefix(r.published[i], prefix) {
		return "", "directory operand does not identify a single skill directory with published content"
	}
	for dir := path.Join(r.selected, relative); dir != r.selected; dir = path.Dir(dir) {
		if state := r.retained[dir]; !state.Directory || state.Link != "" {
			return "", "directory operand has no regular checkout directory destination"
		}
	}
	return skillRoot, ""
}

var staticDirectoryPath = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
var pyrightGlobPath = regexp.MustCompile(`^[A-Za-z0-9._/*?-]+$`)

func literalDirectory(value string) bool {
	return value != "." && fs.ValidPath(value) && staticDirectoryPath.MatchString(value)
}

// Split before the first glob component, leaving the suffix opaque to the
// lookup. Pyright, not the conversion inventory, evaluates the pattern.
func directoryStem(value string) (stem string, valid bool) {
	literal := strings.TrimSuffix(value, "/")
	if at := strings.IndexAny(value, "*?"); at >= 0 {
		slash := strings.LastIndexByte(value[:at], '/')
		if slash < 0 || !pyrightGlobPath.MatchString(literal) || !fs.ValidPath(literal) || checkoutGlobParts(literal) == nil {
			return "", false
		}
		literal = value[:slash]
	}
	return literal, literalDirectory(literal)
}

type operandEdit struct {
	span      sourceSpan
	value     string
	skillRoot string // populated only for operands that require native rebasing
}

// Check coordinates always refer to the original image. For shipped fixtures,
// the output ranges preserve the proof across ordinary exact-file rewriting.
func spliceOperands(data []byte, edits []operandEdit) ([]byte, []packageref.MarkdownRange) {
	if len(edits) == 0 {
		return data, nil
	}
	var out bytes.Buffer
	var ranges []packageref.MarkdownRange
	last := 0
	for _, edit := range edits {
		out.Write(data[last:edit.span.start])
		start := out.Len()
		out.WriteString(edit.value)
		ranges = append(ranges, packageref.MarkdownRange{Start: start, End: out.Len(), Kind: packageref.MarkdownOpaque})
		last = edit.span.end
	}
	out.Write(data[last:])
	return out.Bytes(), ranges
}

func rewriteFixtureDirectories(data []byte, edits []operandEdit, files map[string]string, roots []string) ([]byte, *sourceProblem) {
	var opaque []packageref.MarkdownRange
	for _, edit := range edits {
		opaque = append(opaque, packageref.MarkdownRange{Start: edit.span.start, End: edit.span.end, Kind: packageref.MarkdownOpaque})
	}
	exact, err := packageref.RewriteMarkdownFiles(data, files, roots, opaque, nil)
	if err != nil {
		return nil, referenceProblem(err, 0)
	}
	revised, opaque := spliceOperands(data, edits)
	if bytes.Equal(data, exact) {
		return revised, nil
	}
	// Exact-file edits may change the length of preceding lines. Repeat the
	// scan on the revised image rather than applying stale source offsets.
	next, err := packageref.RewriteMarkdownFiles(revised, files, roots, opaque, nil)
	if err != nil {
		return nil, directoryProblem("fixture rewrite changes the surrounding reference boundaries", edits[0].span)
	}
	return next, nil
}

func directoryProblem(reason string, span sourceSpan) *sourceProblem {
	return &sourceProblem{reason: reason + "; review the operand and provide its intended checkout or native path", spans: []sourceSpan{span}}
}

func pyrightPathSelector(field string) bool {
	switch field {
	case "include", "exclude", "ignore", "strict":
		return true
	}
	return false
}

// Only these top-level arrays in an unambiguous JSON object share the path
// base and wildcard grammar. Find their elements through the decoder.
func (r directoryReferences) pyrightSelectors(data []byte, roots []string) (edits []operandEdit, checked []sourceSpan, problem *sourceProblem) {
	d := jsontext.NewDecoder(bytes.NewReader(data))
	if d.PeekKind() != '{' {
		return nil, nil, nil
	}
	if !jsontext.Value(data).IsValid() {
		// Detect mount operands even if JSON escapes hide them from the raw
		// check. No duplicate-key document can authorize an edit.
		if jsontext.Value(data).IsValid(jsontext.AllowDuplicateNames(true)) {
			problem = configStringProblems(problem, data, 0, true, func(raw []byte, value string) string {
				if namesLegacyMount(value) || namesLegacyMountGlob(value) {
					return "duplicate JSON members make the Tessl mount operand ambiguous"
				}
				return ""
			})
		}
		return nil, nil, problem // The original raw checks still apply.
	}
	// IsValid proved all the reads below, including uniqueness of object keys.
	_, _ = d.ReadToken()
	for d.PeekKind() != '}' {
		keyStart := jsonTokenStart(data, int(d.InputOffset()))
		key, _ := d.ReadToken()
		field := key.String()
		if !pyrightPathSelector(field) || d.PeekKind() != '[' {
			problem = escapedConfigReferences(problem, data[keyStart:int(d.InputOffset())], keyStart, roots)
			value, _ := d.ReadValue()
			base := int(d.InputOffset()) - len(value)
			problem = escapedConfigReferences(problem, value, base, roots)
			continue
		}
		_, _ = d.ReadToken()
		for d.PeekKind() != ']' {
			kind := d.PeekKind()
			if kind != '"' {
				value, _ := d.ReadValue()
				problem = escapedConfigReferences(problem, value, int(d.InputOffset())-len(value), roots)
				continue
			}
			raw, _ := d.ReadValue()
			span := sourceSpan{int(d.InputOffset()) - len(raw), int(d.InputOffset())}
			token := jsontext.NewDecoder(bytes.NewReader(raw))
			entry, _ := token.ReadToken()
			value := entry.String()
			local := strings.TrimPrefix(value, "./")
			stem, validStem := directoryStem(local)
			literalMount := namesLegacyMount(value)
			if literalMount || namesLegacyMountGlob(value) {
				reason := "Tessl " + field + " glob may select a mount without naming its exact installation path"
				if literalMount {
					reason = "Tessl " + field + " operand is not a static directory with a supported glob suffix"
					if validStem && !runtimeSemanticOperation([]byte(local)) {
						_, _, reason = r.resolve(stem)
					}
				}
				if reason != "" {
					if strings.HasPrefix(local, r.installed) {
						reason = "owned reference: " + reason
					}
					problem = addDirectoryProblem(problem, reason, span)
				} else {
					// The target uses this configuration's own directory as its
					// base. Delete just the decoded mount prefix, retaining the
					// original path and glob bytes, even JSON escapes.
					start := jsonASCIIEnd(raw, len(value)-len(local))
					end := jsonASCIIEnd(raw, len(value)-len(local)+len(r.installed))
					edits = append(edits, operandEdit{span: sourceSpan{span.start + start, span.start + end}})
				}
				checked = append(checked, span)
				continue
			}
			// Preserve the checkout-relative selector contract. For
			// a glob or trailing slash, check the literal directory, not matches.
			first, _, _ := strings.Cut(local, "/")
			if first != ".tessl" && first != ".tessl-plugin" {
				if state, ok := r.retained[path.Join(r.selected, local)]; ok && state.Link == "" &&
					fs.ValidPath(local) && !strings.ContainsAny(local, `*?[\`) {
					checked = append(checked, span)
					continue
				}
				if validStem && stem != local {
					if state := r.retained[path.Join(r.selected, stem)]; state.Directory && state.Link == "" {
						checked = append(checked, span)
						continue
					}
				}
			}
			problem = escapedConfigReferences(problem, raw, span.start, roots)
		}
		_, _ = d.ReadToken()
	}
	return edits, checked, problem
}

func addDirectoryProblem(problem *sourceProblem, reason string, span sourceSpan) *sourceProblem {
	if problem == nil {
		return directoryProblem(reason, span)
	}
	problem.laterSpans = append(problem.laterSpans, span)
	return problem
}

// A whole code span can describe a skill by its exact checkout directory.
// Neither a bare skill name nor a suffix of a declared path is an alias.
func (r directoryReferences) descriptiveSkillDirectory(value string, inlineFiles map[string]string) (relative, problem string) {
	if !strings.ContainsRune(value, '/') {
		return "", ""
	}
	for _, skill := range r.skills {
		if value != skill.Path && value != path.Join(r.selected, skill.Path) {
			continue
		}
		if relative != "" && relative != skill.Path {
			return "", "Markdown directory operand has more than one checkout destination"
		}
		relative = skill.Path
	}
	if relative == "" {
		return "", ""
	}
	target := path.Join(r.selected, relative)
	// Check both coordinate systems before publication can hide a second
	// destination. It need not be a declared skill to make the intent unclear.
	for _, spelling := range []string{value, path.Join(r.selected, value)} {
		if _, retained := r.retained[spelling]; retained && spelling != target {
			return "", "Markdown directory operand has more than one checkout destination"
		}
	}
	if _, file := inlineFiles[value]; file {
		return "", "Markdown directory operand also names a declared file"
	}
	if _, reason := r.retainedDirectoryOwner(relative); reason != "" {
		return "", reason
	}
	if _, published := slices.BinarySearch(r.published, relative+"/SKILL.md"); !published {
		return "", "Markdown directory operand has no published skill entrypoint"
	}
	if value != target && !within(r.selected, value) {
		// The selected snapshot does not inventory ordinary checkout paths
		// outside the package. Prove absence without adding publication inputs.
		absent, err := absentCheckoutOperand(r.checkout, value)
		if err != nil {
			return "", "cannot prove Markdown directory operand is unique at the checkout root; use the explicit package path"
		}
		if !absent {
			return "", "Markdown directory operand has more than one checkout destination"
		}
		r.absentCheckoutPaths[value] = true
	}
	return relative, ""
}

// Inspect only path metadata in the opened checkout. A symlink at the
// operand competes, but a symlink parent leaves its absence unproven.
func absentCheckoutOperand(root *os.Root, name string) (bool, error) {
	if !literalDirectory(name) {
		return false, refuse("unsafe_path", name, "checkout operand is not an inspectable path")
	}
	protected := snapshotExclusion(name)
	// Apply creates these checkout entries, so their absence cannot prove uniqueness.
	switch strings.ToLower(protected) {
	case transactionPath, ReceiptPath:
		return false, refuse("unsafe_path", protected, "checkout operand has a reserved migration prefix; use the explicit package path")
	}
	// The protected exception permits only a lookup of a checkout-root entry.
	if strings.ContainsRune(protected, '/') {
		return false, refuse("unsafe_path", name, "checkout operand is not an inspectable path")
	}
	parts := strings.Split(name, "/")
	for i := range parts {
		component := strings.Join(parts[:i+1], "/")
		info, err := root.Lstat(component)
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		if err != nil {
			return false, err
		}
		// An absent protected root entry rules out all descendants. If it
		// exists, stop at the entry regardless of its type.
		if component == protected {
			return false, refuse("unsafe_path", component, "checkout operand has a protected prefix")
		}
		if i == len(parts)-1 {
			return false, nil
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return false, refuse("unsafe_path", component, "checkout operand has a symlink parent")
		}
		if !info.IsDir() {
			return true, nil
		}
	}
	return false, nil
}

// Select whole, parser-confirmed operands before exact-file rewriting.
// Checkout links are already opaque. Descriptive roots must not collide with
// declared files. Exact skill files take precedence for legacy mounts and must
// prove native rebasing even when the checkout spelling is already canonical.
func (r directoryReferences) markdownPathEdits(data []byte, ranges []packageref.MarkdownRange, files map[string]string, roots []string, inlineFiles map[string]string, allowDirectories bool) (edits []operandEdit, problem *sourceProblem) {
	for i := range ranges {
		slot := &ranges[i]
		span := sourceSpan{slot.Start, slot.End}
		var value string
		var relative, skillRoot, reason string
		switch slot.Kind {
		case packageref.MarkdownCode:
			value = string(slot.Decoded)
			if allowDirectories {
				relative, reason = r.descriptiveSkillDirectory(value, inlineFiles)
				if reason != "" {
					problem = addDirectoryProblem(problem, reason, span)
					continue
				}
				skillRoot = relative
			}
			if target, exact := inlineFiles[strings.TrimPrefix(value, "./")]; relative == "" && exact {
				if skillRoot := r.nativeSkillRoot(target); skillRoot != "" {
					start, end, replacement, err := packageref.MarkdownCodePathEdit(data, *slot, target)
					if err != nil {
						if problem == nil {
							problem = referenceProblem(err, 0)
						} else {
							problem.laterSpans = append(problem.laterSpans, span)
						}
						continue
					}
					edits = append(edits, operandEdit{span: sourceSpan{start, end}, value: replacement, skillRoot: skillRoot})
					slot.Kind = packageref.MarkdownOpaque
				}
				continue
			}
			if relative == "" && (!allowDirectories || !r.markdownDirectoryCandidate(value)) {
				continue
			}
			span = sourceSpan{slot.Offsets[0], slot.Offsets[len(value)-1] + 1}
			if string(data[span.start:span.end]) != value {
				problem = addDirectoryProblem(problem, "Markdown directory operand is not a contiguous literal path", span)
				continue
			}
		case packageref.MarkdownDestination:
			raw := data[span.start:span.end]
			value = string(raw)
			if target, exact := packageref.MarkdownFileDestination(raw, files, roots); exact {
				if skillRoot := r.nativeSkillRoot(target); skillRoot != "" {
					edits = append(edits, operandEdit{span: span, value: target, skillRoot: skillRoot})
					slot.Kind = packageref.MarkdownOpaque
				}
				continue
			}
			if !allowDirectories || !r.markdownDirectoryCandidate(value) {
				continue
			}
		default:
			continue
		}
		local := strings.TrimPrefix(value, "./")
		if relative == "" {
			relative, skillRoot, reason = r.resolve(strings.TrimSuffix(local, "/"))
		}
		if reason != "" {
			problem = addDirectoryProblem(problem, reason, span)
			continue
		}
		// Angle brackets are supported for exact files, not directory
		// operands, whose output is restricted to the static path form.
		if slot.Kind == packageref.MarkdownDestination && span.start > 0 && data[span.start-1] == '<' {
			problem = addDirectoryProblem(problem, "angle-bracket Markdown directory destination is not a supported static path", span)
			continue
		}
		target := path.Join(r.selected, relative)
		if !literalDirectory(target) {
			problem = addDirectoryProblem(problem, "Markdown destination cannot be represented as a supported static path", span)
			continue
		}
		if relative == skillRoot || strings.HasSuffix(local, "/") {
			target += "/"
		}
		edits = append(edits, operandEdit{span: span, value: target, skillRoot: path.Join(r.selected, skillRoot)})
		slot.Kind = packageref.MarkdownOpaque
	}
	return edits, problem
}

// Native adapters try the longest declared skill prefix first.
func (r directoryReferences) nativeSkillRoot(target string) (root string) {
	for _, skill := range r.skills {
		source := path.Join(r.selected, skill.Path)
		if len(source) > len(root) && strings.HasPrefix(target, source+"/") {
			root = source
		}
	}
	return root
}

// Do not reinterpret unknown or foreign file mentions as directories.
// A same-suffix foreign mount reaches resolve only so it can refuse ownership.
func (r directoryReferences) markdownDirectoryCandidate(value string) bool {
	stem := strings.TrimSuffix(strings.TrimPrefix(value, "./"), "/")
	if stem == strings.TrimSuffix(r.installed, "/") {
		return true
	}
	tail, ok := strings.CutPrefix(stem, legacyMount+"/")
	if !ok {
		return false
	}
	parts := strings.SplitN(tail, "/", 3)
	return len(parts) == 3 && literalDirectory(stem) && r.retained[path.Join(r.selected, parts[2])].Directory
}

func (r directoryReferences) rewriteMarkdownPaths(data, prefix []byte, files map[string]string, roots []string, inlineFiles map[string]string, checkoutLinks map[string]bool, allowDirectories bool) ([]byte, error) {
	ranges := markdownRewriteRanges(data, checkoutLinks)
	original, problem := r.markdownPathEdits(data, ranges, files, roots, inlineFiles, allowDirectories)
	if problem != nil {
		return nil, problem
	}
	exact, fallback, err := packageref.RewriteShippedMarkdownFiles(data, files, roots, ranges, inlineFiles)
	if err != nil {
		return nil, err
	}
	edits := original
	if len(original) != 0 && !bytes.Equal(data, exact) {
		// Other file edits can shift offsets. Reparse the Markdown before
		// splicing, and refuse if a previously confirmed operand changed.
		edits, problem = r.markdownPathEdits(exact, markdownRewriteRanges(exact, checkoutLinks), files, roots, inlineFiles, allowDirectories)
		if problem != nil || !slices.EqualFunc(original, edits, func(a, b operandEdit) bool {
			return a.value == b.value && a.skillRoot == b.skillRoot &&
				bytes.Equal(data[a.span.start:a.span.end], exact[b.span.start:b.span.end])
		}) {
			return nil, directoryProblem("exact-file rewrite changes the selected Markdown operands", original[0].span)
		}
	}
	revised, bounds := spliceOperands(exact, edits)
	// Structured edits are measured in the fallback output. Translate fallback
	// evidence through those edits, but keep both kinds of source spans in data.
	proofs := slices.Clone(original)
	var failed []sourceSpan
	for _, operand := range fallback {
		skillRoot := r.nativeSkillRoot(operand.Destination)
		if skillRoot == "" {
			continue // This is not a native-mounted skill operand.
		}
		source := sourceSpan{operand.SourceStart, operand.SourceEnd}
		start, end := operand.OutputStart, operand.OutputEnd
		i := sort.Search(len(edits), func(i int) bool { return edits[i].span.end > start })
		if i < len(edits) && edits[i].span.start < end {
			failed = append(failed, source)
			continue
		}
		if i > 0 {
			delta := bounds[i-1].End - edits[i-1].span.end
			start += delta
			end += delta
		}
		proofs = append(proofs, operandEdit{span: source, value: string(revised[start:end]), skillRoot: skillRoot})
		bounds = append(bounds, packageref.MarkdownRange{Start: start, End: end})
	}
	if len(proofs) != 0 {
		for _, i := range r.unrebasedOperands(slices.Concat(prefix, revised), proofs, bounds, len(prefix), packageref.RebaseMarkdownReferences) {
			failed = append(failed, proofs[i].span)
		}
	}
	slices.SortFunc(failed, func(a, b sourceSpan) int { return a.start - b.start })
	for _, span := range failed {
		problem = addDirectoryProblem(problem, packageref.MarkdownNativeBoundary, span)
	}
	if problem != nil {
		return nil, problem
	}
	return revised, nil
}

// The raw scanner still checks ordinary text. Check escaped JSON strings too,
// so escaping the spelling cannot hide a reference outside the supported slot.
func escapedConfigReferences(problem *sourceProblem, value []byte, base int, roots []string) *sourceProblem {
	if !bytes.ContainsRune(value, '\\') {
		return problem
	}
	return configStringProblems(problem, value, base, false, func(raw []byte, value string) string {
		if !bytes.ContainsRune(raw, '\\') {
			return ""
		}
		decoded := []byte(value)
		if _, err := packageref.RewriteFiles(decoded, nil, roots); err != nil || runtimeSemanticOperation(decoded) {
			return "escaped Tessl or owned reference is outside a supported Pyright path selector operand"
		}
		return ""
	})
}

// The caller has already validated the input with the same decoder options.
func configStringProblems(problem *sourceProblem, value []byte, base int, duplicates bool, check func([]byte, string) string) *sourceProblem {
	d := jsontext.NewDecoder(bytes.NewReader(value), jsontext.AllowDuplicateNames(duplicates))
	for d.PeekKind() != 0 {
		start := jsonTokenStart(value, int(d.InputOffset()))
		token, _ := d.ReadToken()
		if token.Kind() != '"' {
			continue
		}
		end := int(d.InputOffset())
		if reason := check(value[start:end], token.String()); reason != "" {
			problem = addDirectoryProblem(problem, reason, sourceSpan{base + start, base + end})
		}
	}
	return problem
}

func jsonTokenStart(data []byte, i int) int {
	return len(data) - len(bytes.TrimLeft(data[i:], " \t\r\n,:"))
}

// Called only for a validated string and a prefix known to decode as ASCII.
func jsonASCIIEnd(raw []byte, count int) int {
	i := 1 // opening quote
	for range count {
		if raw[i] == '\\' {
			i++
			if raw[i] == 'u' {
				i += 4
			}
		}
		i++
	}
	return i
}

var pythonAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*[ \t]*=[ \t]*`)

const pythonQuotedString = `"(?:[^"\\\r\n]|\\.)*"|'(?:[^'\\\r\n]|\\.)*'`

var pythonString = regexp.MustCompile(`^(` + pythonQuotedString + `)[ \t]*(?:#.*)?$`)
var pythonExpressionTokens = regexp.MustCompile(pythonQuotedString + `|#[^\r\n]*`)

// Decode only simple escapes and bounded numeric escapes in an ordinary
// single-line Python string. This is for refusal, never for rewriting. Do not
// evaluate expressions, interpret prefixes, or resolve Unicode names.
func decodePythonString(body string) (string, bool) {
	var decoded strings.Builder
	for {
		before, tail, escaped := strings.Cut(body, "\\")
		decoded.WriteString(before)
		if !escaped {
			return decoded.String(), true
		}
		if tail == "" {
			return "", false
		}
		const simple = "\\'\"abfnrtv"
		const values = "\\'\"\a\b\f\n\r\t\v"
		if i := strings.IndexByte(simple, tail[0]); i >= 0 {
			decoded.WriteByte(values[i])
			body = tail[1:]
			continue
		}
		digits, base := 0, 16
		switch tail[0] {
		case 'x':
			digits = 2
		case 'u':
			digits = 4
		case 'U':
			digits = 8
		default:
			base = 8
			for digits < len(tail) && digits < 3 && tail[digits] >= '0' && tail[digits] <= '7' {
				digits++
			}
		}
		if base == 16 {
			tail = tail[1:]
		}
		if digits == 0 || len(tail) < digits {
			return "", false
		}
		code, err := strconv.ParseUint(tail[:digits], base, 32)
		if err != nil || !utf8.ValidRune(rune(code)) {
			return "", false
		}
		decoded.WriteRune(rune(code))
		body = tail[digits:]
	}
}

// Only the leading block of top-level, single-line literal assignments is
// proven. An unknown statement ends the proof rather than guessing whether a
// later line is inside a string, continuation or computed expression.
func (r directoryReferences) fixtureDirectories(data []byte, exact map[string]string) (edits []operandEdit, problem *sourceProblem) {
	if standaloneCR(data) >= 0 {
		return nil, nil
	}
	lineStart := 0
	for raw := range bytes.SplitSeq(data, []byte("\n")) {
		offset := lineStart
		lineStart += len(raw) + 1
		line := bytes.TrimSuffix(raw, []byte("\r"))
		trimmed := bytes.TrimLeft(line, " \t")
		if len(trimmed) == 0 || trimmed[0] == '#' {
			continue
		}
		head := pythonAssignment.FindIndex(line)
		if head == nil {
			break
		}
		rhs := line[head[1]:]
		match := pythonString.FindSubmatchIndex(rhs)
		if match == nil {
			// Do not transform prefixed, concatenated, or computed strings,
			// including a foreign mount the exact-file scanner does not own.
			for _, token := range pythonExpressionTokens.FindAllIndex(rhs, -1) {
				if rhs[token[0]] == '#' {
					break
				}
				value := string(rhs[token[0]+1 : token[1]-1])
				if namesLegacyMount(value) && exact[value] == "" {
					start := offset + head[1] + token[0]
					end := offset + head[1] + token[1]
					problem = addDirectoryProblem(problem, "Tessl fixture mount is not a complete supported quoted assignment", sourceSpan{start, end})
					break
				}
			}
			break
		}
		start, end := match[2]+1, match[3]-1
		value := string(rhs[start:end])
		span := sourceSpan{offset + head[1] + start, offset + head[1] + end}
		if strings.ContainsRune(value, '\\') {
			decoded, ok := decodePythonString(value)
			if namesLegacyMount(value) || (ok && namesLegacyMount(decoded)) {
				problem = addDirectoryProblem(problem, "escaped Tessl fixture mount requires review before rewriting", span)
			}
			// The complete token proves the next line's boundary even when
			// its value cannot be decoded. This operand never gets an edit.
			continue
		}
		if !namesLegacyMount(value) || exact[value] != "" {
			continue
		}
		local := strings.TrimPrefix(value, "./")
		stem := strings.TrimSuffix(local, "/")
		relative, skillRoot, reason := r.resolve(stem)
		if reason != "" {
			problem = addDirectoryProblem(problem, reason, span)
			continue
		}
		target := path.Join(r.selected, relative)
		if relative == skillRoot || strings.HasSuffix(local, "/") {
			target += "/"
		}
		if !literalDirectory(strings.TrimSuffix(target, "/")) {
			problem = addDirectoryProblem(problem, "fixture destination cannot be represented as a supported static path", span)
			continue
		}
		edits = append(edits, operandEdit{span: span, value: target, skillRoot: path.Join(r.selected, skillRoot)})
	}
	revised, bounds := spliceOperands(data, edits)
	for _, i := range r.unrebasedOperands(revised, edits, bounds, 0, packageref.RebasePackageReferences) {
		problem = addDirectoryProblem(problem, "fixture assignment does not have a native rebasing boundary", edits[i].span)
	}
	return edits, problem
}

// Equal-length witnesses preserve the operand offsets even when other native
// references are rewritten. NUL cannot occur in a published path, so unchanged
// path bytes can never masquerade as a successful rebase.
func (r directoryReferences) unrebasedOperands(data []byte, edits []operandEdit, bounds []packageref.MarkdownRange, base int, rebase func([]byte, packageref.SkillReferences) []byte) []int {
	if len(edits) == 0 {
		return nil
	}
	const witnessByte = "\x00"
	var refs packageref.SkillReferences
	for _, skill := range r.skills {
		source := path.Join(r.selected, skill.Path)
		refs.Rebases = append(refs.Rebases, packageref.SkillRebase{SourceRoot: source, NativeRoot: strings.Repeat(witnessByte, len(source))})
	}
	sort.SliceStable(refs.Rebases, func(i, j int) bool {
		return len(refs.Rebases[i].SourceRoot) > len(refs.Rebases[j].SourceRoot)
	})
	native := rebase(data, refs)
	var unrebased []int
	for i, edit := range edits {
		witness := strings.Repeat(witnessByte, len(edit.skillRoot)) + strings.TrimPrefix(edit.value, edit.skillRoot)
		if !strings.HasPrefix(edit.value, edit.skillRoot+"/") || string(native[base+bounds[i].Start:base+bounds[i].End]) != witness {
			unrebased = append(unrebased, i)
		}
	}
	return unrebased
}
