package producerconvert

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io/fs"
	"path"
	"regexp"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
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
	lines       []int
	restriction string
}

func (e *sourceProblem) Error() string { return e.reason }

func referenceProblem(err error, data []byte, baseLine int) error {
	var ref *packageref.ReferenceError
	if !errors.As(err, &ref) {
		return err
	}
	return &sourceProblem{reason: "owned reference " + ref.Reason, lines: []int{baseLine + sourceLine(data, ref.Offset) - 1}}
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
	for _, entry := range entries {
		entry = strings.TrimPrefix(entry, "./")
		// Only real, canonical checkout paths are unambiguous. Do not allow
		// retired mounts, missing descendants, globs or constructed paths.
		if state, ok := files[path.Join(selected, entry)]; ok && fs.ValidPath(entry) && state.Link == "" &&
			!strings.HasPrefix(entry, ".tessl/") && !strings.HasPrefix(entry, ".tessl-plugin/") {
			continue
		}
		if _, err := packageref.RewriteFiles([]byte(entry), nil, owned, nil); err != nil {
			return nil, referenceProblem(err, []byte(entry), sourceLine(data, bytes.Index(data, raw)))
		}
	}
	check := bytes.Clone(data)
	start := bytes.Index(data, raw)
	blankText(check[start : start+len(raw)])
	return check, nil
}

func (plan *Plan) rewriteProducerFile(relative string, checkoutData bool, data []byte, files map[string]string, roots []string, checkoutLinks map[string]bool, declaredRule bool, scope string) ([]byte, error) {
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
			return nil, referenceProblem(err, check, 1)
		}
		if !bytes.Equal(check, next) {
			first := 0
			for first < min(len(check), len(next)) && check[first] == next[first] {
				first++
			}
			return nil, &sourceProblem{reason: "owned Pyright reference outside the supported include array requires an explicit conversion input", lines: []int{sourceLine(check, first)}}
		}
		return data, nil
	case relative == "CHANGELOG.md" && checkoutData:
		var out bytes.Buffer
		for _, section := range changelogSections(data, plan.Report.SourceVersion) {
			base := sourceLine(data, section.start)
			if section.released {
				code := markdownCode(section.body, true)
				if reason := runtimeSemanticOperation(code); reason != "" {
					return nil, operationProblem(reason, code, code, base)
				}
				if _, err := packageref.RewriteFiles(code, nil, roots, nil); err != nil {
					return nil, referenceProblem(err, code, base)
				}
				out.Write(section.body)
				continue
			}
			if reason := instructionSemanticOperation(section.body); reason != "" {
				return nil, operationProblem(reason, section.body, markdownCode(section.body, false), base)
			}
			next, err := packageref.RewriteFiles(section.body, files, roots, nil)
			if err != nil {
				return nil, referenceProblem(err, section.body, base)
			}
			out.Write(next)
		}
		return out.Bytes(), nil
	case declaredRule:
		if metadata, body, ok := tesslplugin.SplitRuleFrontmatter(data); ok {
			var fields yaml.Node
			if err := yaml.Unmarshal(metadata, &fields); err != nil {
				return nil, err
			}
			// Only activation fields are known declarative path syntax. Still
			// refuse unsupported references in other frontmatter fields.
			scopeLine := 2
			if len(fields.Content) != 0 && fields.Content[0].Kind == yaml.MappingNode {
				entries := fields.Content[0].Content
				for i := 0; i < len(entries); i += 2 {
					switch entries[i].Value {
					case "applyTo":
						scopeLine = entries[i].Line + 1
						continue
					case "globs", "paths":
						continue
					}
					field, err := yaml.Marshal(entries[i+1])
					if err != nil {
						return nil, err
					}
					if _, err := packageref.RewriteFiles(field, nil, roots, nil); err != nil {
						return nil, &sourceProblem{reason: "unresolved owned reference in Markdown frontmatter", lines: []int{entries[i].Line + 1}, restriction: "Markdown frontmatter is not editable"}
					}
				}
			}
			header := data[:len(data)-len(body)]
			var prefix []byte
			if scope != "" {
				eol := "\n"
				if bytes.HasPrefix(header, []byte("---\r\n")) {
					eol = "\r\n"
				}
				prefix = []byte("Apply this rule only under the following condition." + eol + eol + scope + eol + eol)
				body = append(bytes.Clone(prefix), body...)
				if reason := instructionSemanticOperation(body); reason != "" {
					return nil, &sourceProblem{reason: reason, lines: []int{scopeLine}, restriction: "decoded rule activation comes from non-editable Markdown frontmatter"}
				}
			}
			next, err := packageref.RewriteFiles(body, files, roots, nil)
			if err != nil {
				var ref *packageref.ReferenceError
				if errors.As(err, &ref) && ref.Offset < len(prefix) {
					return nil, &sourceProblem{reason: "owned reference " + ref.Reason, lines: []int{scopeLine}, restriction: "decoded rule activation comes from non-editable Markdown frontmatter"}
				}
				return nil, referenceProblem(err, body, sourceLine(data, len(header))-sourceLine(prefix, len(prefix))+1)
			}
			return append(bytes.Clone(header), next...), nil
		}
	}
	next, err := packageref.RewriteFiles(data, files, roots, links)
	return next, referenceProblem(err, data, 1)
}

func operationProblem(reason string, data, code []byte, base int) *sourceProblem {
	lines := operationLines(data, code)
	for i := range lines {
		lines[i] += base - 1
	}
	return &sourceProblem{reason: reason, lines: lines}
}
