package producerconvert

import (
	"bytes"
	json "encoding/json/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/tesslplugin"
)

type conversionInput struct {
	Edits []struct {
		Path    string `json:"path"`
		SHA256  string `json:"sha256"`
		Replace []struct {
			Before string  `json:"before"`
			After  *string `json:"after"`
		} `json:"replace"`
	} `json:"edits"`
}

func readConversionInput(name, root string) (conversionInput, string, error) {
	var input conversionInput
	if name == "" {
		return input, "", nil
	}
	invalid := func(message string) (conversionInput, string, error) {
		return input, "", refuse("invalid_options", "--conversion-input", message)
	}
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return invalid("provide a readable regular JSON file outside the source checkout")
	}
	canonical, err := filepath.EvalSymlinks(name)
	if err != nil {
		return input, "", err
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return input, "", err
	}
	// Resolve platform anchors such as /tmp on both sides.
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		return input, "", err
	}
	if relative, err := filepath.Rel(root, canonical); err == nil && filepath.IsLocal(relative) {
		return invalid("keep the conversion input outside the source checkout")
	}
	data, err := os.ReadFile(canonical)
	if err != nil {
		return input, "", err
	}
	if err := json.Unmarshal(data, &input, json.RejectUnknownMembers(true)); err != nil || len(input.Edits) == 0 {
		// Do not echo input text, which can contain sensitive source bytes.
		return invalid("expected one JSON object with a nonempty edits array and only documented fields")
	}
	return input, digest(data), nil
}

// Resolve exact replacements against the original snapshot, never against text
// produced by another replacement. The ordinary plan and transaction still
// validate, fingerprint and write the resulting files.
func (input conversionInput) resolve(before tree, selected string, retired map[string]bool) (map[string][]byte, error) {
	output := make(map[string][]byte, len(input.Edits))
	for _, edit := range input.Edits {
		name := edit.Path
		fail := func(message string) (map[string][]byte, error) {
			return nil, refuse("invalid_options", name, message)
		}
		state, exists := before[name]
		if !exists || state.Directory || state.Link != "" || !within(selected, name) || consumerFile(name) ||
			retired[name] || excluded(name) || strings.HasPrefix(name, ".github/") || path.Base(name) == "agent-plugin.yaml" ||
			!utf8.Valid(state.Content) || bytes.IndexByte(state.Content, 0) >= 0 {
			return fail("replace only existing regular authored text, not workflow, consumer or producer metadata")
		}
		notice, err := before.distributionNotice(name, selected)
		if err != nil {
			return nil, err
		}
		if notice {
			return fail("license and notice bytes cannot be replaced")
		}
		if _, exists := output[name]; exists || len(edit.Replace) == 0 {
			return fail("declare one nonempty replacement list per file")
		}
		if "sha256:"+edit.SHA256 != state.Digest {
			return fail("source SHA-256 differs; review the current file and update the conversion input")
		}
		type replacement struct {
			start, end int
			text       string
		}
		ranges := make([]replacement, 0, len(edit.Replace))
		for _, change := range edit.Replace {
			if change.After == nil {
				return fail("each replacement requires explicit after text; use an empty string to remove the match")
			}
			start := bytes.Index(state.Content, []byte(change.Before))
			if change.Before == "" || change.Before == *change.After || strings.ContainsRune(*change.After, 0) ||
				start < 0 || bytes.Contains(state.Content[start+1:], []byte(change.Before)) {
				return fail("each nonempty before text must match exactly once in the original file and change its bytes")
			}
			ranges = append(ranges, replacement{start, start + len(change.Before), *change.After})
		}
		slices.SortFunc(ranges, func(a, b replacement) int { return a.start - b.start })
		var next bytes.Buffer
		prev := 0
		for _, change := range ranges {
			if change.start < prev {
				return fail("replacement ranges overlap in the original file")
			}
			next.Write(state.Content[prev:change.start])
			next.WriteString(change.text)
			prev = change.end
		}
		next.Write(state.Content[prev:])
		if strings.EqualFold(path.Ext(name), ".md") {
			old, _, hadHeader := tesslplugin.SplitRuleFrontmatter(state.Content)
			new, _, hasHeader := tesslplugin.SplitRuleFrontmatter(next.Bytes())
			if hadHeader != hasHeader || !bytes.Equal(old, new) {
				return fail("Markdown frontmatter cannot be changed by a body replacement")
			}
		}
		output[name] = next.Bytes()
	}
	return output, nil
}
