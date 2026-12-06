package producerconvert

import (
	"bytes"
	"cmp"
	"regexp"
	"slices"

	"github.com/yuin/goldmark/v2/ast"
	gfm "github.com/yuin/goldmark/v2/extension/ast"
	"github.com/yuin/goldmark/v2/text"

	"github.com/jbaruch/agentic-context-registry/internal/packageref"
)

type sourceSpan struct{ start, end int }
type shellSpan struct {
	sourceSpan
	complete bool
}

type markdownInline struct {
	sourceSpan
	content text.Value
	quoted  bool
}

// Map the copyable fence body to the source, folding only physical CRLF.
// Parser padding and virtual newlines keep their source anchors.
func fenceContent(source []byte, lines text.Lines) shellSource {
	var body shellSource
	for _, line := range lines.Segments() {
		for range line.Padding {
			body.data = append(body.data, ' ')
			body.offsets = append(body.offsets, line.Start)
		}
		for i := line.Start; i < line.Stop; i++ {
			b := source[i]
			if b == '\r' && i+1 < line.Stop && source[i+1] == '\n' {
				continue
			}
			body.data = append(body.data, b)
			body.offsets = append(body.offsets, i)
		}
		if line.ForceNewline && line.Len() > 0 && (line.Start == line.Stop || source[line.Stop-1] != '\n') {
			body.data = append(body.data, '\n')
			body.offsets = append(body.offsets, line.Stop)
		}
	}
	return body
}

// scanMarkdown projects parser-owned blocks back to the original bytes. Only
// raw, explicit root instructions and direct Installation fences are eligible
// for instruction replacements.
func scanMarkdown(data []byte, inline func(markdownInline, shellSource, bool), code, rootInstruction func(sourceSpan), shellCode func(shellSpan, shellSource), installationFence func(sourceSpan)) {
	var metadata, instructions []sourceSpan
	inlineRoots := make(map[sourceSpan]bool)
	frontmatterEnd := markdownFrontmatterEnd(data)
	intros := make(map[int]bool)
	emitCode := func(s sourceSpan) { metadata = append(metadata, s) }
	doc, spans, fences := packageref.ParseMarkdown(data, func(p *ast.Paragraph) {
		if p.Parent().Kind() != ast.KindDocument || len(p.Source()) == 0 {
			return
		}
		start := p.Source()[0].Start
		line, next := markdownLine(data, start)
		if start != line.start || start < frontmatterEnd {
			return
		}
		prose := bytes.TrimRight(data[line.start:line.end], " \t")
		if rootFenceIntro.Match(prose) {
			intros[line.start] = true
		}
		standalone := next == len(data)
		if !standalone {
			following, _ := markdownLine(data, next)
			raw := data[following.start:following.end]
			standalone = len(bytes.Trim(raw, " \t")) == 0 || rawATXHeading(raw)
		}
		if standalone {
			if match := rootInlineInstruction.FindSubmatchIndex(prose); match != nil {
				for i := 2; i < len(match); i += 2 {
					if match[i] >= 0 {
						inlineRoots[sourceSpan{line.start + match[i] - 1, line.start + match[i+1] + 1}] = true
					}
				}
			}
		}
	})
	_ = ast.Walk(doc, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.CodeSpan:
			source := spans[n]
			span := markdownInline{sourceSpan{source.Start, source.End}, source.Content, quotedMarkdown(n)}
			root := inlineRoots[span.sourceSpan] && n.Parent().Kind() == ast.KindParagraph
			decoded, offsets := source.Logical(data)
			logical := shellSource{decoded, offsets}
			checkMetadata := root || !span.quoted && bytes.ContainsAny(bytes.TrimSpace(logical.data), " \t")
			inline(span, logical, checkMetadata && !hasMarkdownAncestor(n, ast.KindImage))
			parts := span.content.Indices()
			if checkMetadata {
				for _, part := range parts {
					emitCode(sourceSpan{part.Start, part.Stop})
				}
			}
			if root && len(parts) == 1 && parts[0].Start == span.start+1 && parts[0].Stop == span.end-1 {
				instructions = append(instructions, sourceSpan{parts[0].Start, parts[0].Stop})
			}
		case *ast.LinkReferenceDefinition:
			// Reference titles and discarded table cells historically receive
			// directory-component checks only. Neither is a runnable span.
			if !quotedMarkdown(n) {
				for _, part := range n.Title.Indices() {
					inlineCommands(data[part.Start:part.Stop], part.Start, emitCode)
				}
			}
		case *gfm.TableRow:
			if cell := n.LastChild(); cell != nil && !quotedMarkdown(n) {
				if parts := cell.(ast.BlockNode).Source(); len(parts) != 0 {
					start := parts[len(parts)-1].Stop
					line, _ := markdownLine(data, n.Pos())
					if start < line.end {
						inlineCommands(data[start:line.end], start, emitCode)
					}
				}
			}
		case *ast.CodeBlock:
			if quotedMarkdown(n) {
				break
			}
			if f, ok := fences[n]; ok {
				for at := f.Start; at < f.End; {
					line, next := markdownLine(data, at)
					emitCode(line)
					at = next
				}
				if f.Marker >= frontmatterEnd {
					opener, _ := markdownLine(data, f.Marker)
					info := string(bytes.Trim(bytes.TrimLeft(data[f.Marker:opener.end], string(data[f.Marker])), " \t"))
					shell := info == "sh" || info == "shell" || info == "bash"
					rootClosed := f.Complete && n.Parent().Kind() == ast.KindDocument
					if installationFence != nil && rootClosed && (shell || info == "") {
						// Any intervening root block breaks direct adjacency.
						if heading, ok := n.PreviousSibling().(*ast.Heading); ok &&
							heading.Level == 2 && heading.HeadingKind == ast.HeadingKindATX && len(heading.Source()) > 0 {
							line, _ := markdownLine(data, heading.Pos())
							if line.start >= frontmatterEnd &&
								bytes.Equal(bytes.TrimRight(data[line.start:line.end], " \t"), []byte("## Installation")) {
								installationFence(trimmedSpan(data[f.Start:f.End], f.Start))
							}
						}
					}
					if shell {
						shellCode(shellSpan{sourceSpan{f.Start, f.End}, f.Complete}, fenceContent(data, n.Value))
						if rootClosed && followsRootIntro(data, opener.start, intros) {
							instructions = append(instructions, trimmedSpan(data[f.Start:f.End], f.Start))
						}
					}
				}
			} else {
				for _, seg := range n.Value.Segments() {
					line, _ := markdownLine(data, seg.Stop-1)
					emitCode(line)
				}
			}
		}
		return ast.WalkContinue, nil
	})
	byStart := func(a, b sourceSpan) int { return cmp.Compare(a.start, b.start) }
	slices.SortFunc(metadata, byStart)
	for _, s := range metadata {
		code(s)
	}
	slices.SortFunc(instructions, byStart)
	for _, s := range instructions {
		rootInstruction(s)
	}
}

func quotedMarkdown(n ast.Node) bool {
	return hasMarkdownAncestor(n, ast.KindBlockquote)
}

func hasMarkdownAncestor(n ast.Node, kind ast.NodeKind) bool {
	for n = n.Parent(); n != nil; n = n.Parent() {
		if n.Kind() == kind {
			return true
		}
	}
	return false
}

func markdownLine(data []byte, at int) (sourceSpan, int) {
	start, end, next := packageref.MarkdownLine(data, at)
	return sourceSpan{start, end}, next
}

func markdownFrontmatterEnd(data []byte) int {
	first, at := markdownLine(data, 0)
	if at == first.end || !bytes.Equal(data[first.start:first.end], []byte("---")) {
		return 0
	}
	for at < len(data) {
		line, next := markdownLine(data, at)
		if bytes.Equal(data[line.start:line.end], []byte("---")) {
			return next
		}
		at = next
	}
	return len(data)
}

func followsRootIntro(data []byte, opener int, intros map[int]bool) bool {
	for at := opener; at > 0; {
		line, _ := markdownLine(data, at-1)
		if len(bytes.Trim(data[line.start:line.end], " \t")) != 0 {
			return intros[line.start]
		}
		at = line.start
	}
	return false
}

const checkoutRoot = "the root of the checkout containing this file"

var rootFenceIntro = regexp.MustCompile(`(?i)^(?:(?:from|at) ` + checkoutRoot + `(?:, run)?|run(?: this command| the following command)? from ` + checkoutRoot + `):$`)
var rootInlineInstruction = regexp.MustCompile("(?i)^(?:(?:from|at) " + checkoutRoot + ", run `([^`]+)`|run `([^`]+)` from " + checkoutRoot + ")(?: to validate the (?:package|plugin))?\\.?$")

func trimmedSpan(body []byte, offset int) sourceSpan {
	start, end := 0, len(body)
	for start < end {
		line, next := markdownLine(body, start)
		if left := bytes.TrimLeft(body[start:line.end], " \t"); len(left) != 0 {
			start = line.end - len(left)
			break
		}
		start = next
	}
	for end > start {
		line, _ := markdownLine(body, end-1)
		from := max(start, line.start)
		if right := bytes.TrimRight(body[from:line.end], " \t"); len(right) != 0 {
			end = from + len(right)
			break
		}
		end = line.start
	}
	return sourceSpan{offset + start, offset + end}
}

// The adjacency check is intentionally about the raw next line, not whether
// a nested or indented heading was recognized by the parser.
func rawATXHeading(line []byte) bool {
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	return n >= 1 && n <= 6 && (n == len(line) || line[n] == ' ' || line[n] == '\t')
}

// A code span is an operation when it holds more than one word. A lone path or
// name is a mention that stays with the prose around it.
func inlineCommands(line []byte, offset int, code func(sourceSpan)) {
	for i := 0; i < len(line); {
		if line[i] != '`' {
			i++
			continue
		}
		n := 0
		for i+n < len(line) && line[i+n] == '`' {
			n++
		}
		start, end := i+n, -1
		for j := start; j < len(line) && end < 0; {
			if line[j] != '`' {
				j++
				continue
			}
			m := 0
			for j+m < len(line) && line[j+m] == '`' {
				m++
			}
			if m == n {
				end = j
			}
			j += m
		}
		if end < 0 {
			i = start
			continue
		}
		if span := bytes.TrimSpace(line[start:end]); bytes.ContainsAny(span, " \t") {
			code(sourceSpan{offset + start, offset + end})
		}
		i = end + n
	}
}
