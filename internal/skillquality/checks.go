package skillquality

import (
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

type check struct {
	Answer string `json:"answer"`
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

type workflowStep struct {
	Step   string `json:"step"`
	When   check  `json:"when"`
	Action check  `json:"action"`
	Done   check  `json:"done"`
}

type checkEvidence struct {
	Line   int    `json:"line"`
	Reason string `json:"reason"`
}

type descriptionChecks struct {
	Related    string `json:"related"`
	Job        string `json:"job,omitempty"`
	Selectable string `json:"selectable,omitempty"`
	Distinct   string `json:"distinct,omitempty"`
	checkEvidence
}

type concisionChecks struct {
	Readable   string `json:"readable"`
	Focused    string `json:"focused,omitempty"`
	Economical string `json:"economical,omitempty"`
	Lean       string `json:"lean,omitempty"`
	checkEvidence
}

type reviewChecks struct {
	Description descriptionChecks `json:"description"`
	Concision   concisionChecks   `json:"concision"`
	Workflow    []workflowStep    `json:"workflow"`
}

type question struct {
	name  string
	check check
}

func (s workflowStep) questions() [3]question {
	return [3]question{{"when", s.When}, {"action", s.Action}, {"done", s.Done}}
}

func (c check) valid(lines []string) bool {
	return (c.Answer == "yes" || c.Answer == "no" || c.Answer == "unavailable" || c.Answer == "implied") &&
		validLine(c.Line, lines) && strings.TrimSpace(lines[c.Line-1]) != "" && brief(c.Reason, 480)
}

func measured(score int, reason string, line int) rating {
	r := rating{Score: jsontext.Value(strconv.Itoa(score)), Reason: reason, Line: jsontext.Value("null")}
	if line > 0 {
		r.Line = jsontext.Value(strconv.Itoa(line))
	}
	return r
}

func (c check) unavailableRating() rating {
	r := measured(0, c.Reason, c.Line)
	r.Score = jsontext.Value("null")
	return r
}

func (c descriptionChecks) rating(lines []string) (rating, error) {
	return c.checkEvidence.rate(lines, [4]string{c.Related, c.Job, c.Selectable, c.Distinct})
}

func (c concisionChecks) rating(lines []string) (rating, error) {
	return c.checkEvidence.rate(lines, [4]string{c.Readable, c.Focused, c.Economical, c.Lean})
}

func (e checkEvidence) rate(lines []string, answers [4]string) (rating, error) {
	if !validLine(e.Line, lines) || strings.TrimSpace(lines[e.Line-1]) == "" || !brief(e.Reason, 480) {
		return rating{}, errors.New("invalid checklist evidence or citation")
	}
	result := measured(4, e.Reason, e.Line)
	decided := false
	for i, answer := range answers {
		switch answer {
		case "yes":
		case "no", "unavailable":
			if !decided {
				result = measured(i, e.Reason, e.Line)
				if answer == "unavailable" {
					result.Score = jsontext.Value("null")
				}
				decided = true
			}
		case "":
			if !decided {
				return rating{}, fmt.Errorf("missing answer for question %d", i+1)
			}
		default:
			return rating{}, fmt.Errorf("invalid answer for question %d", i+1)
		}
	}
	return result, nil
}

func scoreWorkflow(steps []workflowStep, lines []string) (rating, error) {
	if steps == nil {
		return rating{}, errors.New("expected workflow steps")
	}
	if len(steps) == 0 {
		return measured(0, "No identifiable steps for the advertised work.", 0), nil
	}
	unresolved := 0
	var firstNo, firstImplied, unknown check
	for i, step := range steps {
		if !brief(step.Step, 480) {
			return rating{}, fmt.Errorf("invalid workflow step %d", i+1)
		}
		clear := true
		for _, q := range step.questions() {
			c := q.check
			if !c.valid(lines) {
				return rating{}, fmt.Errorf("invalid %s answer or citation for step %d", q.name, i+1)
			}
			if c.Answer == "no" {
				clear = false
				if firstNo.Line == 0 {
					firstNo = c
				}
			}
			if c.Answer == "unavailable" && unknown.Line == 0 {
				unknown = c
			}
			if c.Answer == "implied" && firstImplied.Line == 0 {
				firstImplied = c
			}
		}
		if !clear {
			unresolved++
		}
	}
	if unknown.Line != 0 {
		return unknown.unavailableRating(), nil
	}
	if unresolved > 0 {
		score := 2
		if unresolved == len(steps) {
			score = 1
		}
		return measured(score, firstNo.Reason, firstNo.Line), nil
	}
	if firstImplied.Line > 0 {
		return measured(3, firstImplied.Reason, firstImplied.Line), nil
	}
	return measured(4, "Each main step specifies when to act, what to do and when it finishes.", steps[0].Action.Line), nil
}
