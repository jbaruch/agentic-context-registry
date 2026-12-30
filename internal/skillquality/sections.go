package skillquality

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/yuin/goldmark/v2/ast"
	"github.com/yuin/goldmark/v2/parser"
)

type section struct {
	Start    int `json:"start"`
	End      int `json:"end"`
	Nonblank int `json:"nonblank"`
}

type sectionAnswer struct {
	Start  int    `json:"start"`
	Needed string `json:"needed"`
	Line   int    `json:"line,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func citationInSection(line int, s section, lines []string) bool {
	return line >= s.Start && line <= s.End && strings.TrimSpace(lines[line-1]) != ""
}

func skillSections(lines []string) []section {
	// Keep delimited skill metadata in the preamble, outside Markdown.
	body := 0
	if len(lines) > 0 && lines[0] == "---" {
		if closing := slices.Index(lines[1:], "---"); closing >= 0 {
			body = closing + 2
		}
	}
	offsets := make([]int, len(lines)-body)
	offset := 0
	for i, line := range lines[body:] {
		offsets[i] = offset
		offset += len(line) + 1
	}
	starts := []int{0}
	document := parser.New().Parse([]byte(strings.Join(lines[body:], "\n")))
	// The visitor only collects heading positions and never returns an error.
	_ = ast.Walk(document, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if _, ok := n.(*ast.Heading); ok && entering {
			i := body + sort.Search(len(offsets), func(i int) bool { return offsets[i] > n.Pos() }) - 1
			if i > starts[len(starts)-1] {
				starts = append(starts, i)
			}
		}
		return ast.WalkContinue, nil
	})
	starts = append(starts, len(lines))
	var sections []section
	for i, start := range starts[:len(starts)-1] {
		s := section{Start: start + 1, End: starts[i+1]}
		for _, line := range lines[start:s.End] {
			if strings.TrimSpace(line) != "" {
				s.Nonblank++
			}
		}
		if s.Nonblank > 0 {
			sections = append(sections, s)
		}
	}
	return sections
}

func (c concisionChecks) rating(lines []string) (rating, error) {
	sections := skillSections(lines)
	if len(c.Sections) != len(sections) {
		return rating{}, errors.New("invalid field sections: expected one answer per supplied section")
	}
	remaining := make(map[int]section, len(sections))
	total, unneeded := 0, 0
	for _, s := range sections {
		remaining[s.Start] = s
		total += s.Nonblank
	}
	var first sectionAnswer
	for i, a := range c.Sections {
		s, ok := remaining[a.Start]
		if !ok {
			return rating{}, fmt.Errorf("invalid field sections.%d.start: duplicate or unknown section", i)
		}
		delete(remaining, a.Start)
		// A yes needs no citation, so omit a line that fails the section check instead of rejecting the review.
		cited := citationInSection(a.Line, s, lines)
		switch a.Needed {
		case "yes":
			if !cited {
				c.Sections[i].Line = 0
			}
		case "no":
			if !cited {
				return rating{}, fmt.Errorf("invalid field sections.%d.line: expected a nonblank line in this section", i)
			}
			if !brief(a.Reason, 480) {
				return rating{}, fmt.Errorf("invalid field sections.%d.reason: expected brief advice on one line", i)
			}
			unneeded += s.Nonblank
			if first.Start == 0 || s.Start < first.Start {
				first = a
			}
		default:
			return rating{}, fmt.Errorf("invalid field sections.%d.needed: not an allowed value", i)
		}
	}
	if unneeded > 0 {
		c.Lean = "yes" // The section share decides the score, so this answer can be absent.
	}
	r, err := c.checkEvidence.rate(lines, [4]namedAnswer{{"readable", c.Readable}, {"focused", c.Focused}, {"sections", "yes"}, {"lean", c.Lean}})
	if err != nil || string(r.Score) == "0" || string(r.Score) == "1" {
		return r, err
	}
	if c.Readable != "yes" || c.Focused != "yes" {
		return r, nil
	}
	if unneeded > 0 {
		score := 3
		if 10*unneeded >= total {
			score = 2
		}
		return measured(score, fmt.Sprintf("%d/%d nonblank lines are in unneeded sections.", unneeded, total), first.Line), nil
	}
	return r, nil
}
