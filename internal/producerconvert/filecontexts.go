package producerconvert

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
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
}

type sourceProblem struct {
	reason      string
	spans       []sourceSpan
	restriction string
}

func (e *sourceProblem) Error() string { return e.reason }

func referenceProblem(err error, base int) error {
	var ref *packageref.ReferenceError
	if !errors.As(err, &ref) {
		return err
	}
	return &sourceProblem{reason: "owned reference " + ref.Reason, spans: []sourceSpan{{base + ref.Offset, base + ref.End}}}
}

var stampedRelease = regexp.MustCompile(`^## ([0-9]+\.[0-9]+\.[0-9]+) — [0-9]{4}-[0-9]{2}-[0-9]{2}$`)

// Keep stamped history byte-for-byte. A heading inside a fenced example is
// not a section boundary. A stamp above the source version is not evidence of
// released history and stays in the ordinary scan.
func changelogSections(data []byte, sourceVersion string) []changelogSection {
	var sections []changelogSection
	start, offset, released := 0, 0, false
	var fence []byte
	for line := range bytes.SplitAfterSeq(data, []byte("\n")) {
		headingText := bytes.TrimRight(line, "\r\n")
		content := bytes.TrimLeft(headingText, " \t")
		if indent := columns(headingText[:len(headingText)-len(content)]); indent <= 3 {
			switch {
			case fence != nil:
				if closesFence(content, fence) {
					fence = nil
				}
			case openFence(content) != nil:
				fence = openFence(content)
			case indent == 0 && (bytes.HasPrefix(content, []byte("## ")) || bytes.HasPrefix(content, []byte("# "))):
				if offset > start {
					sections = append(sections, changelogSection{data[start:offset], start, released})
				}
				start, released = offset, false
				if version := stampedRelease.FindSubmatch(content); version != nil {
					tag := "v" + string(version[1])
					released = semver.IsValid(tag) && semver.Compare(tag, "v"+sourceVersion) <= 0
				}
			}
		}
		offset += len(line)
	}
	return append(sections, changelogSection{data[start:], start, released})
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

func (plan *Plan) rewriteProducerFile(relative string, checkoutData bool, data []byte, files map[string]string, roots []string, checkoutLinks map[string]bool, base int) ([]byte, error) {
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
			return nil, &sourceProblem{reason: "owned Pyright reference outside the supported include array requires an explicit conversion input", spans: []sourceSpan{{first, first + 1}}}
		}
		return data, nil
	case relative == "CHANGELOG.md" && checkoutData:
		// An exact checkout-relative path that survives conversion still
		// resolves here. Never grant that allowance to an installed mount.
		stable := make(map[string]string)
		for name, state := range plan.before {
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
		var out bytes.Buffer
		for _, section := range changelogSections(data, plan.Report.SourceVersion) {
			if section.released {
				code := markdownCode(section.body, true)
				if reason := runtimeSemanticOperation(code); reason != "" {
					return nil, operationProblem(reason, code, code, section.start)
				}
				if _, err := packageref.RewriteFiles(code, stable, roots, nil); err != nil {
					return nil, referenceProblem(err, section.start)
				}
				out.Write(section.body)
				continue
			}
			if reason := instructionSemanticOperation(section.body); reason != "" {
				return nil, operationProblem(reason, section.body, markdownCode(section.body, false), section.start)
			}
			next, err := packageref.RewriteFiles(section.body, files, roots, nil)
			if err != nil {
				return nil, referenceProblem(err, section.start)
			}
			out.Write(next)
		}
		return out.Bytes(), nil
	}
	next, err := packageref.RewriteFiles(data, files, roots, links)
	return next, referenceProblem(err, base)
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
