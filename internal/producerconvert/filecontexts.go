package producerconvert

import (
	"bytes"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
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
	released bool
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
					sections = append(sections, changelogSection{data[start:offset], released})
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
	return append(sections, changelogSection{data[start:], released})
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
			return nil, fmt.Errorf("invalid Pyright include path: %w", err)
		}
	}
	return bytes.Replace(data, raw, bytes.Repeat([]byte(" "), len(raw)), 1), nil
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
			return nil, err
		}
		if !bytes.Equal(check, next) {
			return nil, fmt.Errorf("owned Pyright reference outside the supported include array requires an explicit conversion input")
		}
		return data, nil
	case relative == "CHANGELOG.md" && checkoutData:
		var out bytes.Buffer
		for _, section := range changelogSections(data, plan.Report.SourceVersion) {
			if section.released {
				code := markdownCode(section.body, false)
				if reason := runtimeSemanticOperation(code); reason != "" {
					return nil, fmt.Errorf("%s", reason)
				}
				if _, err := packageref.RewriteFiles(code, nil, roots, nil); err != nil {
					return nil, err
				}
				out.Write(section.body)
				continue
			}
			if reason := instructionSemanticOperation(section.body); reason != "" {
				return nil, fmt.Errorf("%s", reason)
			}
			next, err := packageref.RewriteFiles(section.body, files, roots, nil)
			if err != nil {
				return nil, err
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
			if len(fields.Content) != 0 && fields.Content[0].Kind == yaml.MappingNode {
				entries := fields.Content[0].Content
				for i := 0; i < len(entries); i += 2 {
					switch entries[i].Value {
					case "applyTo", "globs", "paths":
						continue
					}
					field, err := yaml.Marshal(entries[i+1])
					if err != nil {
						return nil, err
					}
					if _, err := packageref.RewriteFiles(field, nil, roots, nil); err != nil {
						return nil, err
					}
				}
			}
			header := data[:len(data)-len(body)]
			if scope != "" {
				eol := "\n"
				if bytes.HasPrefix(header, []byte("---\r\n")) {
					eol = "\r\n"
				}
				body = append([]byte("Apply this rule only under the following condition."+eol+eol+scope+eol+eol), body...)
			}
			next, err := packageref.RewriteFiles(body, files, roots, nil)
			if err != nil {
				return nil, err
			}
			return append(bytes.Clone(header), next...), nil
		}
	}
	return packageref.RewriteFiles(data, files, roots, links)
}
