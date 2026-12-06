package producerconvert

import (
	"bytes"
	"path"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/packageref"
	"github.com/jbaruch/agentic-context-registry/internal/pythonref"
)

type pythonDocstrings struct {
	candidates []pythonref.Span
	literals   []pythonDocstringLiteral
}

type pythonDocstringLiteral struct {
	body                  sourceSpan
	leftBreak, rightBreak bool
}

func (d *pythonDocstrings) observe(stmt pythonStatement, data string) {
	tokens := stmt.tokens
	for i, token := range tokens {
		if token.body.end == 0 {
			continue
		}
		body := data[token.body.start:token.body.end]
		if strings.ContainsRune(body, '\\') {
			continue // no decoding, including line continuations inside a literal
		}
		if token.ordinary || strings.EqualFold(data[token.start:token.body.start-1], "f") && !token.triple &&
			!strings.ContainsAny(body, "{}") {
			leftBreak := i == 0 || pythonLiteralBoundary(data, tokens[i-1], false)
			rightBreak := i+1 == len(tokens) || pythonLiteralBoundary(data, tokens[i+1], true)
			d.literals = append(d.literals, pythonDocstringLiteral{token.body, leftBreak, rightBreak})
		}
	}
}

// Adjacent strings in a logical statement concatenate, even across comments
// or physical lines. A literal space or tab at the join still separates words.
func pythonLiteralBoundary(data string, neighbor pythonToken, leading bool) bool {
	if neighbor.body.end == 0 {
		return true // a non-string token ends the run
	}
	if neighbor.body.start == neighbor.body.end {
		return false // an empty fragment does not prove a separator
	}
	edge := neighbor.body.end - 1
	if leading {
		edge = neighbor.body.start
	}
	return data[edge] == ' ' || data[edge] == '\t'
}

const pythonDocstringOperand = "Python docstring operand"

func (r directoryReferences) pythonDocstringDirectories(data string, base int, docs pythonDocstrings, inlineFiles map[string]string, problem *sourceProblem) ([]operandEdit, []sourceSpan, *sourceProblem) {
	var edits []operandEdit
	spellings := make(map[string]bool)
	for _, body := range docs.candidates {
		var candidate operandEdit
		for wordSpan := range pythonref.DocstringWords(data, pythonref.Span{Start: body.Start - base, End: body.End - base}) {
			word := data[wordSpan.Start:wordSpan.End]
			if !literalDirectory(word) {
				continue
			}
			relative, reason := r.descriptiveSkillDirectory(word, inlineFiles, pythonDocstringOperand)
			span := sourceSpan{base + wordSpan.Start, base + wordSpan.End}
			if reason != "" {
				problem = addDirectoryProblem(problem, reason, span)
				continue
			}
			if relative == "" {
				continue
			}
			target := path.Join(r.selected, relative)
			if !literalDirectory(target) {
				problem = addDirectoryProblem(problem, pythonDocstringOperand+" cannot be represented as a supported static path", span)
				continue
			}
			if candidate.value != "" {
				problem = addDirectoryProblem(problem, "more than one Python docstring operand requires review", span)
				continue
			}
			candidate = operandEdit{span: span, value: target + "/", skillRoot: target, docstring: true}
		}
		if candidate.value != "" {
			edits = append(edits, candidate)
			spellings[data[candidate.span.start-base:candidate.span.end-base]] = true
		}
	}
	// Preserve only unchanged bare copies of the proven spelling, not paths
	// with suffixes or escapes. The independent native comparison still sees
	// all these bytes. In adjacent strings a quote is not a word boundary.
	var controls []sourceSpan
	for _, literal := range docs.literals {
		body := literal.body
		raw := data[body.start:body.end]
		leftBreak := func(at int) bool {
			return at == 0 && literal.leftBreak || at > 0 && strings.ContainsRune(pythonref.DocstringSpace, rune(raw[at-1]))
		}
		rightBreak := func(at int, separators string) bool {
			return at == len(raw) && literal.rightBreak || at < len(raw) && strings.ContainsRune(separators, rune(raw[at]))
		}
		for spelling := range spellings {
			for i := 0; i < len(raw); {
				n := strings.Index(raw[i:], spelling)
				if n < 0 {
					break
				}
				start := i + n
				i = start + len(spelling)
				whole := leftBreak(start) && rightBreak(i, pythonref.DocstringSpace)
				parenthesized := start > 0 && raw[start-1] == '(' && i < len(raw) && raw[i] == ')' &&
					leftBreak(start-1) && rightBreak(i+1, pythonref.DocstringSpace+".,;:")
				span := sourceSpan{base + body.start + start, base + body.start + i}
				if (whole || parenthesized) && !slices.ContainsFunc(edits, func(e operandEdit) bool { return e.span == span }) {
					controls = append(controls, span)
				}
			}
		}
	}
	return edits, controls, problem
}

// Compare the whole shipped file using the adapter's file renderer and the
// converted manifest's identity set. Construct the expected image only from
// the authorized docstring, comment, and fixture operands and the adapter's
// exact destinations.
func (r directoryReferences) verifyNativePythonDocstring(file adapter.PackageFile, edits []operandEdit, bounds []packageref.MarkdownRange) string {
	mapped := manifest.Manifest{Name: r.nativeIdentity, Artifacts: manifest.Artifacts{Skills: slices.Clone(r.skills)}}
	prefixArtifacts(&mapped, r.selected)
	// The clean manifest retires the Tessl identity. Codex supplies one
	// concrete native root; the other adapters use the same file dispatcher.
	references, err := adapter.PackageSkillReferences(adapter.Package{Source: "github:" + mapped.Name, Manifest: mapped}, ".codex/skills")
	if err != nil {
		return "cannot prove the native destination of the " + pythonDocstringOperand
	}
	expected := make([]operandEdit, 0, len(edits))
	for i, edit := range edits {
		destination := ""
		for _, rebase := range references.Rebases {
			if rebase.SourceRoot == edit.skillRoot {
				destination = rebase.NativeRoot
				break
			}
		}
		suffix, ok := strings.CutPrefix(edit.value, edit.skillRoot+"/")
		if destination == "" || !ok {
			return "cannot prove the native destination of the " + pythonDocstringOperand
		}
		expected = append(expected, operandEdit{
			span: sourceSpan{bounds[i].Start, bounds[i].End}, value: destination + "/" + suffix,
		})
	}
	want, _ := spliceOperands(file.Content, expected)
	if !bytes.Equal(adapter.RebasePackageFileReferences(file, references), want) {
		return pythonDocstringOperand + " does not rebase to its native directory without collateral edits"
	}
	return ""
}
