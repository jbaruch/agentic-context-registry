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

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/publish"
	"github.com/jbaruch/agentic-context-registry/internal/pythonref"
)

// Keep directory authority separate from the exact-file map. Only a successful
// manifest mapping and its distribution inventory can populate this lookup.
type directoryReferences struct {
	selected, installed string
	nativeIdentity      string // converted manifest name (Tessl identity is retired)
	retained            tree
	skills              []manifest.SkillArtifact
	published           []string // sorted package-relative paths
	checkout            *os.Root
	absentCheckoutPaths map[string]bool
}

// A planned regular file only proves retention if publication would see it too.
// Intersect with the worktree listing so index-only paths are not evidence.
func publishableSkillFiles(ctx context.Context, packageRoot string, planned []string) (visibleFiles []string, fromGit bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	list, err := publish.PackageListing(ctx, packageRoot)
	if err != nil {
		return nil, false, skillInventoryError(packageRoot, "identify the Git worktree with git rev-parse", err)
	}
	if list == nil {
		return planned, false, nil
	}
	names, err := list(".", true)
	if err != nil {
		return nil, false, skillInventoryError(packageRoot, "list package files with git ls-files", err)
	}
	visible := make(map[string]bool, len(names))
	for _, name := range names {
		visible[name] = true
	}
	return slices.DeleteFunc(slices.Clone(planned), func(name string) bool { return !visible[name] }), true, nil
}

func skillInventoryError(root, action string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", diagnostic.WithAdvice(fmt.Errorf("Git skill inventory timed out trying to %s in %q", action, root), "verify Git responds in that checkout, then retry"), err)
	}
	return err
}

// Name a single skill's complete tree or a materialized subdirectory. An
// overlapping skill makes both the shared tree and an aggregate ambiguous,
// even if byte-for-byte copies of some files would exist under both mounts.
func (r directoryReferences) resolve(stem string, isLiteralDirectory func(string) bool) (relative, skillRoot, problem string) {
	if stem == strings.TrimSuffix(r.installed, "/") {
		return "", "", "Tessl package-wide installation root has no single skill destination"
	}
	relative, owned := strings.CutPrefix(stem, r.installed)
	if !owned {
		return "", "", "Tessl mount operand does not name the selected package's exact installation path"
	}
	skillRoot, problem = r.retainedDirectoryOwner(relative, isLiteralDirectory)
	if problem != "" {
		return "", "", "Tessl " + problem
	}
	return relative, skillRoot, ""
}

func (r directoryReferences) retainedDirectoryOwner(relative string, isLiteralDirectory func(string) bool) (skillRoot, problem string) {
	if !isLiteralDirectory(relative) || runtimeSemanticOperation([]byte(relative)) {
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

// Spaces are literal in quoted Pyright directories. Keep glob syntax unchanged.
var pyrightDirectoryPath = regexp.MustCompile(`^[A-Za-z0-9 ._/-]+$`)
var pyrightGlobPath = regexp.MustCompile(`^[A-Za-z0-9._/*?-]+$`)

func literalDirectory(value string) bool {
	return value != "." && fs.ValidPath(value) && staticDirectoryPath.MatchString(value)
}

func pyrightLiteralDirectory(value string) bool {
	return value != "." && fs.ValidPath(value) && pyrightDirectoryPath.MatchString(value)
}

// Split before the first glob component, leaving the suffix opaque to the
// lookup. Pyright, not the conversion inventory, evaluates the pattern.
func directoryStem(value string, allowSpacedGlobStem bool) (stem string, valid bool) {
	literal := strings.TrimSuffix(value, "/")
	if at := strings.IndexAny(value, "*?"); at >= 0 {
		slash := strings.LastIndexByte(value[:at], '/')
		if slash < 0 || !fs.ValidPath(literal) || checkoutGlobParts(literal) == nil {
			return "", false
		}
		if !pyrightGlobPath.MatchString(literal) {
			// Only an owned literal stem can contain spaces, and only before
			// a recursive glob. The suffix still uses the original alphabet.
			suffix := literal[slash+1:]
			first, _, _ := strings.Cut(suffix, "/")
			if !allowSpacedGlobStem || first != "**" || !pyrightGlobPath.MatchString(suffix) {
				return "", false
			}
		}
		literal = value[:slash]
	}
	return literal, pyrightLiteralDirectory(literal)
}

type operandEdit struct {
	span      sourceSpan
	value     string
	skillRoot string // populated only for operands that require native rebasing
	comment   bool
	docstring bool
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

func (r directoryReferences) rewritePythonDirectories(file adapter.PackageFile, edits []operandEdit, quoted []pythonQuotedSpan, controls []sourceSpan, cookie sourceSpan, files map[string]string, roots []string) ([]byte, *sourceProblem) {
	data := file.Content
	var opaque []packageref.MarkdownRange
	if cookie.end != 0 {
		// The native witness below uses the converted identity, so check
		// the retired Tessl installation root before making this line opaque.
		line := data[cookie.start:cookie.end]
		rewritten, err := packageref.RewriteFiles(line, files, []string{r.installed})
		if err != nil || !bytes.Equal(line, rewritten) {
			return nil, directoryProblem("owned Tessl source path in the active Python encoding declaration cannot be preserved", cookie)
		}
		opaque = append(opaque, packageref.MarkdownRange{Start: cookie.start, End: cookie.end, Kind: packageref.MarkdownOpaque})
	}
	for _, edit := range edits {
		opaque = append(opaque, packageref.MarkdownRange{Start: edit.span.start, End: edit.span.end, Kind: packageref.MarkdownOpaque})
	}
	for _, span := range controls {
		opaque = append(opaque, packageref.MarkdownRange{Start: span.start, End: span.end, Kind: packageref.MarkdownOpaque})
	}
	for _, quote := range quoted {
		for _, span := range quote.replacements {
			opaque = append(opaque, packageref.MarkdownRange{Start: span.start, End: span.end, Kind: packageref.MarkdownOpaque})
		}
	}
	sort.Slice(opaque, func(i, j int) bool { return opaque[i].Start < opaque[j].Start })
	exact, fallback, err := packageref.RewriteShippedMarkdownFiles(data, files, roots, opaque, nil)
	if err != nil {
		return nil, referenceProblem(err, 0)
	}
	if i := slices.IndexFunc(edits, func(e operandEdit) bool { return e.docstring }); i >= 0 {
		span := edits[i].span
		// Allow all proof-backed operands in the native comparison, but
		// keep refusing exact-file fallback edits outside those spans.
		if !bytes.Equal(data, exact) {
			return nil, directoryProblem(pythonDocstringOperand+" requires additional Python string rewrites", span)
		}
		file.Content, opaque = spliceOperands(data, edits)
		if reason := r.verifyNativePythonDocstring(file, edits, opaque); reason != "" {
			return nil, directoryProblem(reason, span)
		}
		return file.Content, nil
	}
	var problem *sourceProblem
	for _, operand := range fallback {
		// A quote inside another string can look like a fresh token to
		// the generic scanner. Require the complete proven Python literal.
		span := sourceSpan{operand.SourceStart, operand.SourceEnd}
		n := sort.Search(len(quoted), func(i int) bool { return quoted[i].end > span.start })
		if n == len(quoted) || quoted[n].start >= span.end || quoted[n].literal == span {
			continue
		}
		reason := "owned reference is not a whole Python literal in a proven scope"
		if quoted[n].triple {
			reason = "owned reference in a multiline Python string is not a fixture assignment"
		}
		problem = addDirectoryProblem(problem, reason, span)
	}
	if problem != nil {
		return nil, problem
	}
	// Translate the proven operand bounds through exact-file rewrites without
	// rescanning the changed source for diagnostics.
	shifted := slices.Clone(edits)
	for i, edit := range shifted {
		n := sort.Search(len(fallback), func(j int) bool { return fallback[j].SourceEnd > edit.span.start })
		if n > 0 {
			delta := fallback[n-1].OutputEnd - fallback[n-1].SourceEnd
			shifted[i].span = sourceSpan{edit.span.start + delta, edit.span.end + delta}
		}
	}
	revised, bounds := spliceOperands(exact, shifted)
	if cookie.end != 0 {
		// Identity-prefixed references can change output offsets. Locate the
		// active cookie again after rebasing with the converted identity.
		native := r.nativePathWitness(revised, packageref.RebasePackageReferences, r.nativeIdentity)
		active := activePythonEncoding(native)
		if active.end == 0 || !bytes.Equal(data[cookie.start:cookie.end], native[active.start:active.end]) {
			problem = addDirectoryProblem(problem, "native rebasing would change the active Python encoding declaration", cookie)
		}
	}
	if len(edits) == 0 {
		return revised, problem
	}
	native := r.nativePathWitness(revised, packageref.RebasePackageReferences)
	for _, i := range unrebasedOperands(native, edits, bounds, 0) {
		span := edits[i].span
		span.end = min(span.end, pythonref.LineEnd(string(data), span.start))
		kind := "fixture assignment"
		if edits[i].comment {
			kind = "Python comment operand"
		}
		problem = addDirectoryProblem(problem, kind+" does not have a native rebasing boundary", span)
	}
	return revised, problem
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
			stem, validStem := directoryStem(local, strings.HasPrefix(local, r.installed))
			literalMount := namesLegacyMount(value)
			if literalMount || namesLegacyMountGlob(value) {
				reason := "Tessl " + field + " glob may select a mount without naming its exact installation path"
				if literalMount {
					reason = "Tessl " + field + " operand is not a static directory with a supported glob suffix"
					if validStem && !runtimeSemanticOperation([]byte(local)) {
						_, _, reason = r.resolve(stem, pyrightLiteralDirectory)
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

// A whole operand can describe a skill by its exact checkout directory.
// Neither a bare skill name nor a suffix of a declared path is an alias.
func (r directoryReferences) descriptiveSkillDirectory(value string, inlineFiles map[string]string, kind string) (relative, problem string) {
	if !strings.ContainsRune(value, '/') {
		return "", ""
	}
	for _, skill := range r.skills {
		if value != skill.Path && value != path.Join(r.selected, skill.Path) {
			continue
		}
		if relative != "" && relative != skill.Path {
			return "", kind + " has more than one checkout destination"
		}
		relative = skill.Path
	}
	if relative == "" {
		return "", ""
	}
	target := path.Join(r.selected, relative)
	alternate := value
	if alternate == target {
		alternate = path.Join(r.selected, value)
	}
	// Check both coordinate systems before publication can hide a second
	// destination. It need not be a declared skill to make the intent unclear.
	if alternate != target {
		if _, retained := r.retained[alternate]; retained {
			return "", kind + " has more than one checkout destination"
		}
	}
	if _, file := inlineFiles[value]; file {
		return "", kind + " also names a declared file"
	}
	if _, reason := r.retainedDirectoryOwner(relative, literalDirectory); reason != "" {
		return "", reason
	}
	if _, published := slices.BinarySearch(r.published, relative+"/SKILL.md"); !published {
		return "", kind + " has no published skill entrypoint"
	}
	if alternate != target {
		// Snapshot keys are exact, but the filesystem may resolve other case
		// spellings. Probe the alternate path without adding publication inputs.
		absent, err := absentCheckoutOperand(r.checkout, alternate)
		if err != nil {
			return "", "cannot prove " + kind + " is unique in the checkout"
		}
		if !absent {
			return "", kind + " has more than one checkout destination"
		}
		r.absentCheckoutPaths[alternate] = true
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
		return false, refuse("unsafe_path", protected, "checkout operand has a reserved migration prefix", "use the explicit package path")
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
				relative, reason = r.descriptiveSkillDirectory(value, inlineFiles, "Markdown directory operand")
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
			relative, skillRoot, reason = r.resolve(strings.TrimSuffix(local, "/"), literalDirectory)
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
		native := r.nativePathWitness(slices.Concat(prefix, revised), packageref.RebaseMarkdownReferences)
		for _, i := range unrebasedOperands(native, proofs, bounds, len(prefix)) {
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

// Equal-length witnesses preserve operand offsets for direct paths. Callers
// that supply identities must account for removal of matched identity prefixes.
// NUL cannot occur in a published path, so an unchanged path never matches.
const pathWitnessByte = "\x00"

func (r directoryReferences) nativePathWitness(data []byte, rebase func([]byte, packageref.SkillReferences) []byte, identities ...string) []byte {
	refs := packageref.SkillReferences{Identities: identities}
	for _, skill := range r.skills {
		source := path.Join(r.selected, skill.Path)
		refs.Rebases = append(refs.Rebases, packageref.SkillRebase{SourceRoot: source, NativeRoot: strings.Repeat(pathWitnessByte, len(source))})
	}
	sort.SliceStable(refs.Rebases, func(i, j int) bool {
		return len(refs.Rebases[i].SourceRoot) > len(refs.Rebases[j].SourceRoot)
	})
	return rebase(data, refs)
}

func unrebasedOperands(native []byte, edits []operandEdit, bounds []packageref.MarkdownRange, base int) []int {
	var unrebased []int
	for i, edit := range edits {
		witness := strings.Repeat(pathWitnessByte, len(edit.skillRoot)) + strings.TrimPrefix(edit.value, edit.skillRoot)
		if !strings.HasPrefix(edit.value, edit.skillRoot+"/") || string(native[base+bounds[i].Start:base+bounds[i].End]) != witness {
			unrebased = append(unrebased, i)
		}
	}
	return unrebased
}
