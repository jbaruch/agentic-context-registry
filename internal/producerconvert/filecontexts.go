package producerconvert

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"go.yaml.in/yaml/v4"
	"golang.org/x/mod/semver"
)

type changelogSection struct {
	body     []byte
	start    int
	released bool
	fences   []sourceSpan
}

type sourceProblem struct {
	reason      string
	spans       []sourceSpan
	laterSpans  []sourceSpan // other reference failures needed to compare original findings
	restriction string
}

func (e *sourceProblem) Error() string { return e.reason }

func referenceProblem(err error, base int) *sourceProblem {
	var problem sourceProblem
	add := func(err error) {
		var ref *packageref.ReferenceError
		if errors.As(err, &ref) {
			span := sourceSpan{base + ref.Offset, base + ref.End}
			if problem.reason == "" {
				problem.reason = "owned reference " + ref.Reason
				problem.spans = append(problem.spans, span)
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

var stampedRelease = regexp.MustCompile(`^## ([0-9]+\.[0-9]+\.[0-9]+) — [0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// A heading inside a literal block is not a release boundary. Stamps above
// the source version stay in the ordinary scan.
func changelogSections(data []byte, sourceVersion string) []changelogSection {
	var sections []changelogSection
	start, offset, fenceStart, released := 0, 0, 0, false
	var fence, htmlEnd []byte
	var fences []sourceSpan
	for line := range bytes.SplitAfterSeq(data, []byte("\n")) {
		headingText := bytes.TrimRight(line, "\r\n")
		content := bytes.TrimLeft(headingText, " \t")
		if indent := columns(headingText[:len(headingText)-len(content)]); indent <= 3 {
			switch {
			case htmlEnd != nil:
				if bytes.Contains(bytes.ToLower(content), htmlEnd) {
					htmlEnd = nil
				}
			case fence != nil:
				if closesFence(content, fence) {
					fences = append(fences, sourceSpan{fenceStart, offset + len(line)})
					fence = nil
				}
			case openFence(content) != nil:
				fence, fenceStart = openFence(content), offset
			case verbatimHTML(content) != nil:
				end := verbatimHTML(content)
				if !bytes.Contains(bytes.ToLower(content[1:]), end) {
					htmlEnd = end
				}
			case indent == 0 && heading(content) && !bytes.HasPrefix(content, []byte("###")):
				if offset > start {
					sections = append(sections, changelogSection{data[start:offset], start, released, fences})
				}
				start, released, fences = offset, false, nil
				if version := stampedRelease.FindSubmatch(headingText); version != nil {
					tag := "v" + string(version[1])
					released = semver.IsValid(tag) && semver.Compare(tag, "v"+sourceVersion) <= 0
				}
			}
		}
		offset += len(line)
	}
	return append(sections, changelogSection{data[start:], start, released, fences})
}

// These Markdown HTML blocks can hide a fence even after a blank line.
var verbatimTag = regexp.MustCompile(`(?i)^<(script|pre|style|textarea)(?:[\t />]|$)`)

func verbatimHTML(content []byte) []byte {
	if bytes.HasPrefix(content, []byte("<!")) || bytes.HasPrefix(content, []byte("<?")) {
		return rawHTMLEnd(content)
	}
	if match := verbatimTag.FindSubmatch(content); match != nil {
		return []byte("</" + strings.ToLower(string(match[1])) + ">")
	}
	return nil
}

const archiveLabel = "Historical Tessl record — not current instructions"

// Only exact replacements resolved against the original digest can authorize
// archival treatment. A fence found in source prose is not authorization.
func (f reviewedFile) changelogArchives(name string, original []byte, eligible bool, version string) ([]sourceSpan, []string, error) {
	var payloads []sourceSpan
	var notes []string
	var originalSections, reviewedSections []changelogSection
	for _, edit := range f.origins {
		after := f.content[edit.after.start:edit.after.end]
		firstLine, _, _ := bytes.Cut(bytes.TrimLeft(after, "\r\n"), []byte("\n"))
		if !bytes.Equal(bytes.TrimSuffix(firstLine, []byte("\r")), []byte(archiveLabel)) {
			continue
		}
		fail := func(message string) ([]sourceSpan, []string, error) {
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
		released := func(section changelogSection, start, end int) bool {
			headingEnd := bytes.IndexByte(section.body, '\n')
			return section.released && headingEnd >= 0 && start > section.start+headingEnd && end <= section.start+len(section.body)
		}
		if originalSections == nil {
			originalSections = changelogSections(original, version)
			reviewedSections = changelogSections(f.content, version)
		}
		if !slices.ContainsFunc(originalSections, func(section changelogSection) bool {
			return released(section, start, end)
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
		closed := edit.after.end - len(eol)
		if !slices.ContainsFunc(reviewedSections, func(section changelogSection) bool {
			return released(section, edit.after.start, edit.after.end) &&
				slices.Contains(section.fences, sourceSpan{open, closed})
		}) {
			return fail("the reviewed archive must form one visible text fence inside a stamped release, with no closing fence in the excerpt")
		}
		payloads = append(payloads, sourceSpan{edit.after.start + len(prefix), edit.after.start + len(prefix) + len(before)})
		first, last := sourceLine(original, start), sourceLine(original, end-1)
		location := fmt.Sprintf("%s:%d", name, first)
		if first != last {
			location += fmt.Sprintf("–%d", last)
		}
		notes = append(notes, "Archived historical Tessl record at "+location+".")
	}
	return payloads, notes, nil
}

// Pyright's include array is path data relative to this configuration file,
// not a command or native mount. Preserve its raw bytes after checking each
// owned value. The rest of the file still passes through the reference check.
func checkPyrightPaths(data []byte, files tree, selected string, owned []string) ([]byte, error) {
	var document map[string]jsontext.Value
	if err := json.Unmarshal(data, &document); err != nil {
		return data, nil // No structured allowance for other config syntaxes.
	}
	raw := document["include"]
	if len(raw) == 0 || bytes.Count(data, raw) != 1 {
		return data, nil
	}
	var entries []string
	if err := json.Unmarshal(raw, &entries); err != nil {
		return data, nil
	}
	start := bytes.Index(data, raw)
	decoder := jsontext.NewDecoder(bytes.NewReader(raw))
	if _, err := decoder.ReadToken(); err != nil {
		return nil, err
	}
	for _, entry := range entries {
		value, err := decoder.ReadValue()
		if err != nil {
			return nil, err
		}
		entry = strings.TrimPrefix(entry, "./")
		// Only real, canonical checkout paths are unambiguous. Do not allow
		// retired mounts, missing descendants, globs or constructed paths.
		if state, ok := files[path.Join(selected, entry)]; ok && fs.ValidPath(entry) && state.Link == "" &&
			!strings.HasPrefix(entry, ".tessl/") && !strings.HasPrefix(entry, ".tessl-plugin/") {
			continue
		}
		if _, err := packageref.RewriteFiles([]byte(entry), nil, owned, nil); err != nil {
			var ref *packageref.ReferenceError
			if !errors.As(err, &ref) {
				return nil, err
			}
			end := start + int(decoder.InputOffset())
			return nil, &sourceProblem{reason: "owned reference " + ref.Reason, spans: []sourceSpan{{end - len(value), end}}}
		}
	}
	check := bytes.Clone(data)
	blankText(check[start : start+len(raw)])
	return check, nil
}

func (plan *Plan) rewriteProducerFile(relative string, checkoutData bool, data []byte, files map[string]string, roots []string, checkoutLinks map[string]bool, base int, archives []sourceSpan) ([]byte, error) {
	links := checkoutLinks
	if relative != "README.md" || !checkoutData {
		links = nil
	}
	switch {
	case relative == ".gitignore" && checkoutData:
		return data, nil
	case relative == "pyrightconfig.json" && checkoutData:
		check, err := checkPyrightPaths(data, plan.before, plan.options.PackageRoot, roots)
		if err != nil {
			return nil, err
		}
		next, err := packageref.RewriteFiles(check, files, roots, nil)
		if err != nil {
			return nil, referenceProblem(err, 0)
		}
		if !bytes.Equal(check, next) {
			first := 0
			for first < min(len(check), len(next)) && check[first] == next[first] {
				first++
			}
			first = min(first, len(check)-1)
			return nil, &sourceProblem{reason: "owned Pyright reference outside the supported include array requires an explicit conversion input", spans: []sourceSpan{{first, first + 1}}}
		}
		return data, nil
	case relative == "CHANGELOG.md" && checkoutData:
		// An exact checkout-relative path that survives conversion still
		// resolves here. Never grant that allowance to an installed mount.
		stable := make(map[string]string)
		for name, state := range plan.after {
			if !within(plan.options.PackageRoot, name) || state.Link != "" {
				continue
			}
			local := name
			if plan.options.PackageRoot != "." {
				local = strings.TrimPrefix(name, plan.options.PackageRoot+"/")
			}
			if strings.HasPrefix(local, ".tessl/") {
				continue
			}
			stable[name], stable[local] = name, local
			if state.Directory {
				stable[name+"/"], stable[local+"/"] = name+"/", local+"/"
			}
		}
		literalData := data
		if len(archives) != 0 {
			literalData = bytes.Clone(data)
			for _, payload := range archives {
				blankText(literalData[payload.start:payload.end])
			}
		}
		var out bytes.Buffer
		var history sourceProblem
		for _, section := range changelogSections(data, plan.Report.SourceVersion) {
			if section.released {
				literal := literalData[section.start : section.start+len(section.body)]
				if reason := runtimeSemanticOperation(literal); reason != "" {
					history.add(operationProblem(reason, literal, literal, section.start))
				}
				if _, err := packageref.RewriteFiles(literal, stable, roots, nil); err != nil {
					history.add(referenceProblem(err, section.start))
				}
				out.Write(section.body)
				continue
			}
			if reason := instructionSemanticOperation(section.body); reason != "" {
				history.add(operationProblem(reason, section.body, markdownCode(section.body), section.start))
			}
			next, err := packageref.RewriteFiles(section.body, files, roots, nil)
			if err != nil {
				history.add(referenceProblem(err, section.start))
			}
			out.Write(next)
		}
		if history.reason != "" {
			return nil, &history
		}
		return out.Bytes(), nil
	}
	next, err := packageref.RewriteFiles(data, files, roots, links)
	if err != nil {
		return nil, referenceProblem(err, base)
	}
	return next, nil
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

func operationProblem(reason string, data, code []byte, base int) *sourceProblem {
	return &sourceProblem{reason: reason, spans: operationSpans(data, code, base)}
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
			reason := instructionSemanticOperation(field)
			if _, err := packageref.RewriteFiles(field, nil, roots, nil); err != nil {
				reason = "unresolved owned reference in Markdown frontmatter"
			}
			if reason != "" {
				return nil, &sourceProblem{reason: reason, spans: fieldSpan(key.Line), restriction: "Markdown frontmatter is not editable"}
			}
		}
	}
	sourceGlobs, _, _ := strings.Cut(scopeValue, "—")
	if reason := semanticOperation([]byte(sourceGlobs)); reason != "" {
		return nil, &sourceProblem{reason: reason, spans: fieldSpan(scopeLine), restriction: decodedScope}
	}
	for _, glob := range globs {
		if strings.Contains(strings.ToLower(glob), "tessl") || strings.Contains(glob, "tile.json") {
			return nil, &sourceProblem{reason: "Tessl-specific rule activation requires a reviewed policy conversion", spans: fieldSpan(scopeLine), restriction: decodedScope}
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
	reason := instructionSemanticOperation(prefix)
	if reason == "" {
		next, err := packageref.RewriteFiles(prefix, files, roots, nil)
		var ref *packageref.ReferenceError
		if !errors.As(err, &ref) {
			return next, err
		}
		reason = "owned reference " + ref.Reason
	}
	return nil, &sourceProblem{reason: reason, spans: fieldSpan(scopeLine), restriction: decodedScope}
}
