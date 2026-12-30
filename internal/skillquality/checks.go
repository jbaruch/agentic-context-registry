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
	Readable string          `json:"readable"`
	Focused  string          `json:"focused,omitempty"`
	Sections []sectionAnswer `json:"sections"`
	Lean     string          `json:"lean,omitempty"`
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

func (e checkEvidence) validate(lines []string) error {
	if !validLine(e.Line, lines) || strings.TrimSpace(lines[e.Line-1]) == "" {
		return errors.New("invalid field line: expected a nonblank source line")
	}
	if !brief(e.Reason, 480) {
		return errors.New("invalid field reason: expected a brief explanation")
	}
	return nil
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
	return c.checkEvidence.rate(lines, [4]namedAnswer{{"related", c.Related}, {"job", c.Job}, {"selectable", c.Selectable}, {"distinct", c.Distinct}})
}

type namedAnswer struct{ name, answer string }

func (e checkEvidence) rate(lines []string, answers [4]namedAnswer) (rating, error) {
	if err := e.validate(lines); err != nil {
		return rating{}, err
	}
	for i, q := range answers {
		switch q.answer {
		case "no":
			return measured(i, e.Reason, e.Line), nil
		case "unavailable":
			return check{Line: e.Line, Reason: e.Reason}.unavailableRating(), nil
		case "":
			return rating{}, fmt.Errorf("missing field %s", q.name)
		}
	}
	return measured(4, e.Reason, e.Line), nil
}

func scoreWorkflow(steps []workflowStep, lines []string) (rating, error) {
	if len(steps) == 0 {
		return measured(0, "No identifiable steps for the advertised work.", 0), nil
	}
	unresolved := 0
	var firstNo, firstImplied, unknown check
	for i, step := range steps {
		if !brief(step.Step, 480) {
			return rating{}, fmt.Errorf("invalid field workflow.%d.step: expected brief text", i)
		}
		clear := true
		for _, q := range step.questions() {
			c := q.check
			if err := (checkEvidence{c.Line, c.Reason}).validate(lines); err != nil {
				return rating{}, fmt.Errorf("workflow.%d.%s: %w", i, q.name, err)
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
