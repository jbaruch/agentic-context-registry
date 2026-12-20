package producerconvert

import (
	"bytes"
	json "encoding/json/v2"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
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
	invalid := func(message string, advice ...string) (conversionInput, string, error) {
		return input, "", invalidInput("--conversion-input", "--conversion-input", message, advice...)
	}
	regular := "provide a readable regular JSON file outside the source checkout, not a symlink"
	info, err := os.Lstat(name)
	if err != nil || !info.Mode().IsRegular() {
		return invalid(regular)
	}
	canonical, err := filepath.EvalSymlinks(name)
	if err != nil {
		return invalid(regular)
	}
	canonical, err = filepath.Abs(canonical)
	if err != nil {
		return invalid(regular)
	}
	checkout, err := os.Stat(root)
	if err != nil {
		return invalid("could not verify the checkout boundary", "check that the source directory is accessible")
	}
	parent := filepath.Dir(canonical)
	dir, err := os.OpenRoot(parent)
	if err != nil {
		return invalid(regular)
	}
	defer dir.Close()
	openedParent, err := dir.Stat(".")
	if err != nil {
		return invalid(regular)
	}
	// Compare filesystem identities, not spellings: case and Unicode aliases
	// can refer to the same directory even after symlinks are resolved.
	for current := parent; ; current = filepath.Dir(current) {
		ancestor, err := os.Stat(current)
		if err != nil || current == parent && !os.SameFile(openedParent, ancestor) {
			return invalid("could not verify the input directory", "use a stable path outside the source checkout")
		}
		if os.SameFile(checkout, ancestor) {
			return invalid("keep the conversion input outside the source checkout")
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	f, err := openProducerFileNoFollow(dir, filepath.Base(canonical))
	if err != nil {
		return invalid(regular)
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return invalid("the input changed while opening", "use a stable regular file outside the source checkout")
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return invalid(regular)
	}
	if err := json.Unmarshal(data, &input, json.RejectUnknownMembers(true)); err != nil || len(input.Edits) == 0 {
		// Do not echo input text, which can contain sensitive source bytes.
		return invalid("expected one JSON object with a nonempty edits array and only documented fields")
	}
	return input, digest(data), nil
}

func invalidInput(source, position, message string, advice ...string) error {
	err := refuse("invalid_options", source, message, advice...)
	err.InputField = position
	return err
}

func editRestriction(name, selected string, state fileState, exists bool, retired map[string]bool) string {
	switch {
	case sensitiveFile(name):
		return "local environment files cannot be edited; use .env.example for shareable defaults"
	case excluded(name) || consumerFile(name):
		return "consumer state and reserved paths cannot be edited"
	case strings.HasPrefix(name, ".github/"):
		return "workflow and delivery files cannot be edited"
	case name == ".gitignore" || rootIgnoreMetadata(name, state):
		return "root Git exclusion controls cannot be edited through reviewed conversion input"
	case retired[name] || path.Base(name) == "agent-plugin.yaml":
		return "producer metadata cannot be edited"
	case !exists || state.Directory || state.Link != "" || !within(selected, name) || !utf8.Valid(state.Content) || bytes.IndexByte(state.Content, 0) >= 0:
		return "use an existing regular UTF-8 text file in the selected authored package"
	}
	return ""
}

// Resolve exact replacements against the original snapshot, never against text
// produced by another replacement. The ordinary plan and transaction still
// validate, fingerprint and write the resulting files.
func (input conversionInput) resolve(before tree, selected string, retired map[string]bool) (map[string]reviewedFile, error) {
	output := make(map[string]reviewedFile, len(input.Edits))
	for i, edit := range input.Edits {
		name := edit.Path
		position := fmt.Sprintf("edits[%d]", i)
		if !fs.ValidPath(name) || name == "." || strings.Contains(name, `\`) || strings.ContainsFunc(name, unicode.IsControl) {
			return nil, invalidInput("--conversion-input", position+".path", "use a normalized repository-relative POSIX path")
		}
		fail := func(field, message string, advice ...string) (map[string]reviewedFile, error) {
			failure := refuse("invalid_options", name, message, advice...)
			failure.InputField = position + field
			return nil, failure
		}
		state, exists := before[name]
		if reason := editRestriction(name, selected, state, exists, retired); reason != "" {
			return fail(".path", reason)
		}
		notice, err := before.distributionNotice(name, selected)
		if err != nil {
			return nil, err
		}
		if notice {
			return fail(".path", "license and notice bytes cannot be replaced")
		}
		if _, exists := output[name]; exists || len(edit.Replace) == 0 {
			return fail(".replace", "declare one nonempty replacement list per file")
		}
		if "sha256:"+edit.SHA256 != state.Digest {
			return fail(".sha256", "source SHA-256 differs", "review the current file and update the conversion input")
		}
		type replacement struct {
			start, end int
			index      int
			text       string
		}
		ranges := make([]replacement, 0, len(edit.Replace))
		for j, change := range edit.Replace {
			field := fmt.Sprintf(".replace[%d]", j)
			if change.After == nil || strings.ContainsRune(*change.After, 0) {
				return fail(field+".after", "supply explicit text without NUL bytes", "use an empty string to remove the match")
			}
			start := bytes.Index(state.Content, []byte(change.Before))
			switch {
			case change.Before == "":
				return fail(field+".before", "supply a nonempty exact excerpt from the original file")
			case start < 0:
				return fail(field+".before", "no match in the original file", "copy an exact excerpt including whitespace")
			case bytes.Contains(state.Content[start+1:], []byte(change.Before)):
				return fail(field+".before", "multiple matches in the original file", "widen before with unique surrounding text")
			case change.Before == *change.After:
				return fail(field+".before", "no-op replacement", "change after or remove this replacement")
			}
			ranges = append(ranges, replacement{start, start + len(change.Before), j, *change.After})
		}
		slices.SortFunc(ranges, func(a, b replacement) int { return a.start - b.start })
		var next bytes.Buffer
		var origins []replacementOrigin
		prev := 0
		for _, change := range ranges {
			if change.start < prev {
				return fail(fmt.Sprintf(".replace[%d].before", change.index), "replacement ranges overlap in the original file", "make them disjoint")
			}
			next.Write(state.Content[prev:change.start])
			start := next.Len()
			next.WriteString(change.text)
			origins = append(origins, replacementOrigin{
				sourceSpan{change.start, change.end},
				sourceSpan{start, next.Len()},
				fmt.Sprintf("%s.replace[%d].after", position, change.index),
			})
			prev = change.end
		}
		next.Write(state.Content[prev:])
		if strings.EqualFold(path.Ext(name), ".md") {
			old, _, hadHeader := tesslplugin.SplitRuleFrontmatter(state.Content)
			new, _, hasHeader := tesslplugin.SplitRuleFrontmatter(next.Bytes())
			if hadHeader != hasHeader || !bytes.Equal(old, new) {
				return fail(".replace", "Markdown frontmatter cannot be changed", "restrict replacements to the body")
			}
		}
		output[name] = reviewedFile{next.Bytes(), origins}
	}
	return output, nil
}

type reviewedFile struct {
	content []byte
	origins []replacementOrigin
}

type replacementOrigin struct {
	before, after sourceSpan
	field         string
}

func (s sourceSpan) touches(other sourceSpan) bool {
	return s.start < other.end && other.start < s.end ||
		s.start == s.end && other.start <= s.start && s.start <= other.end
}

func (s sourceSpan) lines(data []byte) sourceSpan {
	start := bytes.LastIndexByte(data[:s.start], '\n') + 1
	end := s.end
	if end > start && data[end-1] == '\n' {
		return sourceSpan{start, end}
	}
	if newline := bytes.IndexByte(data[end:], '\n'); newline >= 0 {
		end += newline + 1
	} else {
		end = len(data)
	}
	return sourceSpan{start, end}
}

// Compare actual detected operations, not just identical bytes. A deletion can
// turn an unchanged token into a command, while a broad replacement can carry
// a complete existing operation on an unchanged interior line.
func (f reviewedFile) locations(original []byte, spans, originalSpans []sourceSpan) ([]int, []string) {
	var lines []int
	var fields []string
	for _, span := range spans {
		if len(f.origins) == 0 {
			lines = append(lines, sourceLine(original, span.end-1))
			continue
		}
		offset, replaced := 0, false
		for _, edit := range f.origins {
			if edit.after.end <= span.start {
				offset = edit.before.end - edit.after.end
			} else if edit.after.start < span.end {
				replaced = true
			}
		}
		mapped := sourceSpan{span.start + offset, span.end + offset}
		if !replaced && slices.Contains(originalSpans, mapped) {
			lines = append(lines, sourceLine(original, mapped.end-1))
			continue
		}

		context := span.lines(f.content)
		var edits []replacementOrigin
		for _, edit := range f.origins {
			if edit.after.touches(context) {
				edits = append(edits, edit)
			}
		}
		if len(edits) == 0 {
			// Edits outside the physical line can change block or section
			// context. Without a local cause, show the reviewed fields and
			// the mapped line so the reader can inspect both.
			edits = f.origins
			if !replaced {
				lines = append(lines, sourceLine(original, mapped.end-1))
			}
		}
		var exact, possible []sourceSpan
		for _, edit := range edits {
			neighborhood := edit.before.lines(original)
			for _, prior := range originalSpans {
				if !prior.touches(neighborhood) ||
					!bytes.Equal(original[prior.start:prior.end], f.content[span.start:span.end]) {
					continue
				}
				if !slices.Contains(possible, prior) {
					possible = append(possible, prior)
				}
				oldContext := prior.lines(original)
				if prior.start-oldContext.start == span.start-context.start &&
					bytes.Equal(original[oldContext.start:oldContext.end], f.content[context.start:context.end]) &&
					!slices.Contains(exact, prior) {
					exact = append(exact, prior)
				}
			}
		}
		matches, fullLine := exact, len(exact) > 0
		if !fullLine {
			matches = possible
		}
		if len(matches) == 1 {
			count := 0
			for _, next := range spans {
				window := next.lines(f.content)
				if !bytes.Equal(f.content[next.start:next.end], f.content[span.start:span.end]) ||
					fullLine && (next.start-window.start != span.start-context.start ||
						!bytes.Equal(f.content[window.start:window.end], f.content[context.start:context.end])) {
					continue
				}
				if slices.ContainsFunc(edits, func(edit replacementOrigin) bool { return edit.after.touches(window) }) {
					count++
				}
			}
			if count == 1 {
				lines = append(lines, sourceLine(original, matches[0].end-1))
				continue
			}
		}
		for _, prior := range possible {
			lines = append(lines, sourceLine(original, prior.end-1))
		}
		for _, edit := range edits {
			fields = append(fields, edit.field)
		}
	}
	slices.Sort(lines)
	slices.Sort(fields)
	return slices.Compact(lines), slices.Compact(fields)
}
