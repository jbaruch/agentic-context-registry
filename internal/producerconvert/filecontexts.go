package producerconvert

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/extension"
	"github.com/yuin/goldmark/v2/parser"
	"go.yaml.in/yaml/v4"
	"golang.org/x/mod/semver"
)

type changelogSection struct {
	body     []byte
	start    int
	released bool
	records  []sourceSpan
	fences   []sourceSpan
}

func (s changelogSection) heading() sourceSpan {
	return sourceSpan{s.start, s.start + bytes.IndexByte(s.body, '\n') + 1}
}

func (s changelogSection) containsRecord(span sourceSpan) bool {
	heading := s.heading()
	return s.released && heading.start < heading.end && heading.end <= span.start && span.end <= s.start+len(s.body)
}

type sourceProblem struct {
	reason          string
	unlocatedReason string // for diagnostics whose parsed lines are not original source lines
	spans           []sourceSpan
	laterSpans      []sourceSpan // other reference failures needed to compare original findings
	restriction     string
	remedy          string
}

func (e *sourceProblem) Error() string { return e.reason }

func referenceProblem(err error, base int) *sourceProblem {
	var problem sourceProblem
	add := func(err error) {
		var ref *packageref.ReferenceError
		if errors.As(err, &ref) {
			span := sourceSpan{base + ref.Offset, base + ref.End}
			if problem.reason == "" {
				if ref.Reason == packageref.MarkdownNativeBoundary {
					problem = *directoryProblem(ref.Reason, span)
				} else {
					problem.reason = "owned reference " + ref.Reason
					problem.spans = append(problem.spans, span)
				}
			} else {
				// Keep the first-reference diagnostic. A reviewed edit can
				// clear it and leave a subsequent reference unchanged.
				problem.laterSpans = append(problem.laterSpans, span)
			}
		}
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		for _, child := range joined.Unwrap() {
			add(child)
		}
	} else {
		add(err)
	}
	return &problem
}

// Historical release text is checked literally, including bare command names
// in blockquotes and old inline code. The copyable-instruction scan alone does
// not classify those contexts.
var historicalInvocation = regexp.MustCompile(`(?m)[>\x60][ \t]*(tessl)(?:[\s\x60]|$)`)

var stampedRelease = regexp.MustCompile(`^## ([0-9]+\.[0-9]+\.[0-9]+) — [0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// Parse real top-level Markdown blocks before granting any historical treatment.
// All top-level H1/H2 headings end a section, but only an exact fleet stamp at
// or below the source version starts a released section.
func changelogSections(data []byte, sourceVersion string) []changelogSection {
	var sections []changelogSection
	start, released := 0, false
	var records, fences []sourceSpan
	addRecord := func(p *ast.Paragraph) {
		if !released || len(p.Source()) != 1 {
			return
		}
		pos := p.Pos()
		start := bytes.LastIndexByte(data[:pos], '\n') + 1
		end := len(data)
		if i := bytes.IndexByte(data[pos:], '\n'); i >= 0 {
			end = pos + i + 1
		}
		if historicalRecord.Match(data[start:end]) {
			records = append(records, sourceSpan{start, end})
		}
	}
	doc := parser.New(parser.WithExtensions(extension.NewGFMParser())).Parse(data)
	for node := doc.FirstChild(); node != nil; node = node.NextSibling() {
		switch block := node.(type) {
		case *ast.Heading:
			if block.Level > 2 {
				continue
			}
			offset := bytes.LastIndexByte(data[:block.Pos()], '\n') + 1
			if offset > start {
				sections = append(sections, changelogSection{data[start:offset], start, released, records, fences})
			}
			start, released, records, fences = offset, false, nil, nil
			line, _, _ := bytes.Cut(data[start:], []byte("\n"))
			if version := stampedRelease.FindSubmatch(bytes.TrimSuffix(line, []byte("\r"))); block.HeadingKind == ast.HeadingKindATX && version != nil {
				tag := "v" + string(version[1])
				released = semver.IsValid(tag) && semver.Compare(tag, "v"+sourceVersion) <= 0
			}
		case *ast.Paragraph:
			addRecord(block)
		case *ast.List:
			if block.IsOrdered() || !released {
				continue
			}
			for item := block.FirstChild(); item != nil; item = item.NextSibling() {
				if p, ok := item.FirstChild().(*ast.Paragraph); ok && p.NextSibling() == nil {
					addRecord(p)
				}
			}
		case *ast.CodeBlock:
			lines := block.Value.Segments()
			if released && block.CodeBlockKind == ast.CodeBlockKindFenced && len(lines) != 0 {
				// Use the parsed payload end, not the apparent closing line.
				// A closer inside the excerpt ends this span early.
				fences = append(fences, sourceSpan{block.Pos(), lines[len(lines)-1].Stop})
			}
		}
	}
	return append(sections, changelogSection{data[start:], start, released, records, fences})
}

const archiveLabel = "Historical Tessl record — not current instructions"

func standaloneCR(data []byte) int {
	for i, b := range data {
		if b == '\r' && (i+1 == len(data) || data[i+1] != '\n') {
			return i
		}
	}
	return -1
}

// Only exact replacements resolved against the original digest can authorize
// archival treatment. A fence found in source prose is not authorization.
func (f reviewedFile) changelogArchives(name string, original []byte, eligible bool, version string) ([]reviewedChangelogArchive, []string, error) {
	var archives []reviewedChangelogArchive
	var notes []string
	var originalSections, reviewedSections []changelogSection
	for _, edit := range f.origins {
		after := f.content[edit.after.start:edit.after.end]
		firstLine, _, _ := bytes.Cut(bytes.TrimLeft(after, "\r\n"), []byte("\n"))
		if !bytes.Equal(bytes.TrimSuffix(firstLine, []byte("\r")), []byte(archiveLabel)) {
			continue
		}
		fail := func(message string) ([]reviewedChangelogArchive, []string, error) {
			return nil, nil, invalidInput(name, edit.field, message)
		}
		if !eligible {
			return fail("archival replacements require a checkout-only, non-executable CHANGELOG.md")
		}
		start, end := edit.before.start, edit.before.end
		before := original[start:end]
		if start != 0 && original[start-1] != '\n' || end != len(original) && original[end-1] != '\n' {
			return fail("archive complete original lines, including their line endings")
		}
		if originalSections == nil {
			// Our line and diagnostic offsets use LF or CRLF. Markdown also
			// treats a standalone CR as a line break. Do not authorize a fence
			// when those views could disagree about its extent or section.
			if offset := standaloneCR(original); offset >= 0 {
				return nil, nil, invalidInput(name, name, fmt.Sprintf("line %d contains a standalone carriage return in the original changelog", sourceLine(original, offset)), "use an ordinary reviewed replacement instead of an archive")
			}
			if offset := standaloneCR(f.content); offset >= 0 {
				var field string
				for _, origin := range f.origins {
					// A CR copied from the original can only become standalone
					// when the next edit replaces or removes its LF.
					if origin.after.start == offset+1 ||
						(origin.after.start <= offset && offset < origin.after.end &&
							(offset+1 != origin.after.end || original[origin.before.end-1] != '\r')) {
						field = origin.field
						break
					}
				}
				return nil, nil, invalidInput(name, field, "this replacement introduces a standalone carriage return", "use LF or CRLF and retry")
			}
			originalSections = changelogSections(original, version)
			reviewedSections = changelogSections(f.content, version)
		}
		if !slices.ContainsFunc(originalSections, func(section changelogSection) bool {
			return section.containsRecord(edit.before)
		}) {
			return fail("archive only within one stamped source release, excluding its heading")
		}
		const fence = "```"
		eol := "\n"
		if bytes.HasPrefix(after, []byte("\r\n")) {
			eol = "\r\n"
		}
		label := eol + archiveLabel + eol + eol
		prefix := label + fence + "text" + eol
		suffix := fence + eol + eol
		separator := ""
		if before[len(before)-1] != '\n' {
			separator = eol
		}
		if !bytes.Equal(after, slices.Concat([]byte(prefix), before, []byte(separator+suffix))) {
			return fail("use the exact archive label and text fence with an unchanged original excerpt")
		}
		if edit.after.start > 0 && f.content[edit.after.start-1] != '\n' {
			return fail("keep the reviewed archive at the start of a line")
		}
		open := edit.after.start + len(label)
		payloadEnd := edit.after.end - len(suffix)
		if !slices.ContainsFunc(reviewedSections, func(section changelogSection) bool {
			return section.containsRecord(edit.after) &&
				slices.Contains(section.fences, sourceSpan{open, payloadEnd})
		}) {
			return fail("the reviewed archive must form one visible text fence inside a stamped release, with no closing fence in the excerpt")
		}
		payload := edit.after.start + len(prefix)
		archives = append(archives, reviewedChangelogArchive{
			wrapper: edit.after, payload: sourceSpan{payload, payload + len(before)}, fence: sourceSpan{open, payloadEnd},
		})
		first, last := sourceLine(original, start), sourceLine(original, end-1)
		location := fmt.Sprintf("%s:%d", name, first)
		if first != last {
			location += fmt.Sprintf("–%d", last)
		}
		notes = append(notes, "Archived historical Tessl record at "+location+".")
	}
	return archives, notes, nil
}

// Checkout Markdown uses the same structural path rewrite as installed
// instructions. A local README link to a declared rule still opens the source
// file, but the allowance is not a mounted path or a shell operand.
func rewriteMarkdown(data []byte, files map[string]string, roots []string, inlineFiles map[string]string, checkoutLinks map[string]bool) ([]byte, error) {
	return packageref.RewriteMarkdownFiles(data, files, roots, markdownRewriteRanges(data, checkoutLinks), inlineFiles)
}

func markdownRewriteRanges(data []byte, checkoutLinks map[string]bool) []packageref.MarkdownRange {
	ranges := packageref.MarkdownFileRanges(data)
	if len(checkoutLinks) != 0 {
		for i := range ranges {
			r := &ranges[i]
			if r.Kind != packageref.MarkdownDestination {
				continue
			}
			local := strings.TrimPrefix(string(data[r.Start:r.End]), "./")
			beforeFragment, _, _ := strings.Cut(local, "#")
			if checkoutLinks[local] || checkoutLinks[beforeFragment] {
				r.Kind = packageref.MarkdownOpaque
			}
		}
	}
	return ranges
}

func (plan *Plan) changelogCheckoutPaths() map[string]string {
	// Checkout paths already present in the output can remain in the
	// historical section. Do not rewrite installed mounts in release records.
	selected := plan.options.PackageRoot
	stable := make(map[string]string)
	for name, state := range plan.after {
		if !within(selected, name) || state.Link != "" {
			continue
		}
		local := name
		if selected != "." {
			local = strings.TrimPrefix(name, selected+"/")
		}
		if strings.HasPrefix(local, ".tessl/") {
			continue
		}
		stable[name], stable[local] = name, local
		if state.Directory {
			stable[name+"/"], stable[local+"/"] = name+"/", local+"/"
		}
	}
	return stable
}

type changelogConversion struct {
	version, installed         string
	files, inlineFiles, stable map[string]string
	roots                      []string
}

func (c changelogConversion) inspectRelease(check []byte, offset int) sourceProblem {
	var history sourceProblem
	// Historical raw bytes must not conceal active operations.
	if _, problem := inspectInstructions("CHANGELOG.txt", fileState{Content: check}, false, false, false, sourceSpan{}); problem != nil {
		problem.shift(offset)
		problem.reason = problem.unlocatedReason
		history.add(problem)
	}
	for _, match := range historicalInvocation.FindAllSubmatchIndex(check, -1) {
		span := sourceSpan{offset + match[2], offset + match[3]}
		if !slices.ContainsFunc(history.spans, span.touches) {
			history.add(&sourceProblem{reason: unknownInvocation, spans: []sourceSpan{span}})
		}
	}
	for _, match := range knownCommand.FindAllSubmatchIndex(check, -1) {
		command := bytes.TrimRight(check[match[2]:match[1]], "\r\n \t")
		if bytes.ContainsRune(command, '\n') {
			end := offset + match[2] + len(command)
			history.spans = append(history.spans, sourceSpan{end - 1, end})
		}
	}
	if _, err := packageref.RewriteFiles(check, c.stable, c.roots); err != nil {
		history.add(referenceProblem(err, offset))
	}
	return history
}

func (c changelogConversion) rewrite(data []byte, archives []reviewedChangelogArchive, automatic []automaticArchive) ([]byte, bool, []sourceSpan, error) {
	literalData := data
	if len(archives)+len(automatic) != 0 {
		literalData = bytes.Clone(data)
		for _, archive := range archives {
			payload := archive.payload
			mask(literalData[payload.start:payload.end])
		}
		for _, record := range automatic {
			mask(literalData[record.span.start:record.span.end])
		}
	}
	var out bytes.Buffer
	var history sourceProblem
	var rendered, renderedReviewed []renderedChangelogArchive
	reviewed := archives
	for _, section := range changelogSections(data, c.version) {
		if section.released {
			problem := c.inspectRelease(literalData[section.start:section.start+len(section.body)], section.start)
			if problem.reason != "" {
				history.add(&problem)
			}
			end := 0
			for end < len(reviewed) && reviewed[end].wrapper.end <= section.start+len(section.body) {
				end++
			}
			rendered, automatic = writeChangelogRelease(&out, section, automatic, rendered, reviewed[:end], &renderedReviewed)
			reviewed = reviewed[end:]
			continue
		}
		if _, problem := inspectInstructions("CHANGELOG.md", fileState{Content: section.body}, false, false, false, sourceSpan{}); problem != nil {
			problem.shift(section.start)
			problem.reason = problem.unlocatedReason
			history.add(problem)
		}
		next, err := rewriteMarkdown(section.body, c.files, c.roots, c.inlineFiles, nil)
		if err != nil {
			history.add(referenceProblem(err, section.start))
			next = section.body
		}
		out.Write(next)
	}
	if len(automatic) != 0 || !visibleChangelogArchives(out.Bytes(), c.version, rendered) {
		// A wrapper without the expected parsed extent cannot grant a mask.
		return c.rewrite(data, archives, nil)
	}
	if history.reason != "" {
		return nil, false, nil, &history
	}
	var wrappers []sourceSpan
	if len(renderedReviewed) == len(archives) && visibleChangelogArchives(out.Bytes(), c.version, renderedReviewed) {
		for _, archive := range renderedReviewed {
			wrappers = append(wrappers, archive.wrapper)
		}
	}
	return out.Bytes(), len(rendered) != 0, wrappers, nil
}

func (p *sourceProblem) shift(base int) {
	if base != 0 && p.unlocatedReason != "" {
		p.reason = p.unlocatedReason
	}
	for i, span := range p.spans {
		p.spans[i] = sourceSpan{base + span.start, base + span.end}
	}
	for i, span := range p.laterSpans {
		p.laterSpans[i] = sourceSpan{base + span.start, base + span.end}
	}
}

func sourceLine(data []byte, offset int) int {
	return 1 + bytes.Count(data[:offset], []byte{'\n'})
}

func (p *sourceProblem) add(other *sourceProblem) {
	if p.reason == "" {
		p.reason = other.reason
	} else if !strings.Contains(p.reason, other.reason) {
		p.reason += "; " + other.reason
	}
	p.spans = append(p.spans, other.spans...)
	p.laterSpans = append(p.laterSpans, other.laterSpans...)
}

// Check generated activation independently of authored rule text. Failures
// in a decoded scalar belong to the YAML field, not the generated lines.
func rewriteRuleActivation(header, metadata []byte, scope string, globs []string, files map[string]string, roots []string) ([]byte, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(metadata, &document); err != nil {
		return nil, err
	}
	fieldSpan := func(line int) []sourceSpan {
		at := bytes.IndexByte(header, '\n') + 1
		for l := 1; l < line; l++ {
			at += bytes.IndexByte(header[at:], '\n') + 1
		}
		return []sourceSpan{{at, at + 1}}
	}
	const decodedScope = "decoded rule activation comes from non-editable Markdown frontmatter"
	scopeLine, scopePriority := 1, 4
	var scopeValue string
	if len(document.Content) != 0 && document.Content[0].Kind == yaml.MappingNode {
		entries := document.Content[0].Content
		for i := 0; i < len(entries); i += 2 {
			key, value := entries[i], entries[i+1]
			priority := slices.Index([]string{"applyTo", "globs", "paths"}, key.Value)
			if priority >= 0 {
				if priority < scopePriority && strings.TrimSpace(value.Value) != "" {
					scopeLine, scopePriority = key.Line, priority
					scopeValue = value.Value
				}
				continue
			}
			field, err := yaml.Marshal(value)
			if err != nil {
				return nil, err
			}
			reason := instructionReason(field)
			if _, err := packageref.RewriteFiles(field, nil, roots); err != nil {
				reason = "unresolved owned reference in Markdown frontmatter"
			}
			if reason != "" {
				return nil, &sourceProblem{reason: reason, spans: fieldSpan(key.Line), restriction: "Markdown frontmatter is not editable"}
			}
		}
	}
	sourceGlobs, _, _ := strings.Cut(scopeValue, "—")
	if reason := instructionReason([]byte(sourceGlobs)); reason != "" {
		return nil, &sourceProblem{reason: reason, spans: fieldSpan(scopeLine), restriction: decodedScope}
	}
	for _, glob := range globs {
		if reason := activationScopeProblem(glob); reason != "" {
			return nil, &sourceProblem{
				reason:      reason,
				spans:       fieldSpan(scopeLine),
				restriction: decodedScope,
				remedy: "--conversion-input cannot edit rule activation frontmatter. " +
					"If the rule author intends to match paths in the consumer checkout, revise this field in the source frontmatter to use supported checkout globs and rerun with --dry-run. " +
					"Otherwise, leave the source unchanged. This activation cannot be migrated automatically.",
			}
		}
	}
	if scope == "" {
		return nil, nil
	}
	eol := "\n"
	if bytes.HasPrefix(header, []byte("---\r\n")) {
		eol = "\r\n"
	}
	prefix := []byte("Apply this rule only under the following condition." + eol + eol + scope + eol + eol)
	reason := instructionReason(prefix)
	if reason == "" {
		next, err := packageref.RewriteFiles(prefix, files, roots)
		var ref *packageref.ReferenceError
		if !errors.As(err, &ref) {
			return next, err
		}
		reason = "owned reference " + ref.Reason
	}
	return nil, &sourceProblem{reason: reason, spans: fieldSpan(scopeLine), restriction: decodedScope}
}

func instructionReason(data []byte) string {
	_, problem := inspectInstructions("rule.md", fileState{Content: data}, false, false, false, sourceSpan{})
	if problem != nil {
		return problem.unlocatedReason
	}
	return ""
}
