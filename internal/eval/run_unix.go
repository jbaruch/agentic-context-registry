//go:build darwin || linux

package eval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

type invocationRole string

const (
	solve invocationRole = "solve"
	judge invocationRole = "judge"
)

type invocation struct {
	treatment bool
	role      invocationRole
	model     string // Requested for every judge in this scenario.
	dir       string
	prompt    []byte
}

func (in invocation) withModel(args []string) []string {
	if in.model != "" {
		return append(args, "--model", in.model)
	}
	return args
}

type invocationResult struct {
	answer, model string
	activated     []string
	activationErr error
}
type runner func(context.Context, invocation) (invocationResult, error)

type runReport struct {
	Package            string           `json:"package"`
	Version            string           `json:"version"`
	Agent              string           `json:"agent"`
	AgentVersion       string           `json:"agentVersion"`
	Model              *string          `json:"model"`
	JudgeModel         *string          `json:"judgeModel"`
	Skill              *string          `json:"skill"`
	Repeats            int              `json:"repeats"`
	Run                bool             `json:"run"`
	Invocations        int              `json:"invocations"`
	PlannedInvocations int              `json:"plannedInvocations"`
	Results            resultFile       `json:"results"`
	Scenarios          []scenarioReport `json:"scenarios"`

	progress             func(string) error
	models               map[invocationRole]agentexec.Models
	droppedResults       string
	activationUnverified bool
}
type resultFile struct {
	Path   string `json:"path"`
	Status string `json:"status"`
	Reason string `json:"reason"`
}

type scenarioReport struct {
	CompletePairs int               `json:"completePairs"`
	PlannedPairs  int               `json:"plannedPairs"`
	ID            string            `json:"id"`
	Skill         *string           `json:"skill"`
	Criteria      []criterionReport `json:"criteria"`
	Runs          []repeatReport    `json:"runs"`
	Score         scores            `json:"score"`
}
type scores struct {
	Baseline    *float64 `json:"baseline"`
	WithPackage *float64 `json:"withPackage"`
	Lift        *float64 `json:"lift"`
}
type criterionReport struct {
	criterion
	BaselineRate    *float64 `json:"baselineRate"`
	WithPackageRate *float64 `json:"withPackageRate"`
	Lift            *float64 `json:"lift"`
}
type grade struct {
	Score float64  `json:"score"`
	Met   []string `json:"met"`
}
type packageGrade struct {
	grade
	Activated []string `json:"activated"`
	Cause     *string  `json:"cause"`
}
type repeatReport struct {
	Repeat      int           `json:"repeat"`
	Baseline    *grade        `json:"baseline"`
	WithPackage *packageGrade `json:"withPackage"`
	Error       *runError     `json:"error"`
}
type runError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (r *runReport) evaluate(ctx context.Context, workspace, template string, scenarios []scenario, invoke runner) error {
	planned, minutes := workload(len(scenarios), r.Repeats)
	r.PlannedInvocations = planned
	if r.progress != nil {
		intent := "Write results.json on success."
		if r.Skill != nil {
			intent = "Skill only. Leave results.json unchanged."
		}
		if err := r.progress(fmt.Sprintf("Plan: %d calls (%d solves, %d judges), up to %d minutes of agent time. %s", planned, planned/2, planned/2, minutes, intent)); err != nil {
			return fmt.Errorf("write eval plan: %w", err)
		}
	}
	r.models = map[invocationRole]agentexec.Models{solve: {}, judge: {}}
	defer func() { r.Model = singleModel(r.models[solve]); r.JudgeModel = singleModel(r.models[judge]) }()
	var incomplete bool
	for _, s := range scenarios {
		// Keep the same request across both arms and all repeats, even when
		// the first solve leaves the judge on its CLI default.
		var judgeModel string
		var chosen bool
		var stage string
		var repeat int
		call := func(ctx context.Context, in invocation) (invocationResult, error) {
			if in.role == judge {
				in.model = judgeModel
			}
			if err := ctx.Err(); err != nil {
				return invocationResult{}, err
			}
			if r.progress != nil {
				line := fmt.Sprintf("Call %d/%d · %s · repeat %d/%d · %s %s", r.Invocations+1, planned, diagnostic.Escape(s.ID), repeat, r.Repeats, stage, in.role)
				if err := r.progress(line); err != nil {
					return invocationResult{}, fmt.Errorf("write eval progress: %w", err)
				}
			}
			r.Invocations++
			out, err := invoke(ctx, in)
			if err != nil {
				if errors.Is(err, errWorkspace) || errors.Is(err, agentexec.ErrStart) {
					r.Invocations-- // No agent started.
				}
				return out, err
			}
			id := out.model
			if !agentexec.SafeIdentifier(id) {
				id = ""
			}
			r.models[in.role][id] = true
			if in.role == solve && !chosen {
				judgeModel, chosen = id, true
			}
			return out, nil
		}
		row := scenarioReport{ID: s.ID, Skill: s.Skill, PlannedPairs: r.Repeats}
		for _, c := range s.Criteria {
			row.Criteria = append(row.Criteria, criterionReport{criterion: c})
		}
		var fatal error
		for repeat = 1; repeat <= r.Repeats; repeat++ {
			pair := repeatReport{Repeat: repeat}
			stage = "baseline"
			base, err := gradeArm(ctx, workspace, "", s, call)
			if base != nil {
				pair.Baseline = &base.grade
			}
			if err == nil {
				stage = "with-package"
				pair.WithPackage, err = gradeArm(ctx, workspace, template, s, call)
				if p := pair.WithPackage; p == nil || len(p.Activated) == 0 || p.Cause != nil {
					r.activationUnverified = true
				}
			}
			if err != nil {
				code := "operation_failed"
				switch {
				case errors.Is(err, errVerdict):
					code = "eval_response_invalid"
				case errors.Is(err, agentexec.ErrAccount), errors.Is(err, errRunnerPolicy), errors.Is(err, agentexec.ErrStart):
					code = "eval_runner_unavailable"
				}
				msg := fmt.Sprintf("%s: %v", stage, err)
				pair.Error = &runError{Code: code, Message: msg}
				retry := errors.Is(err, agentexec.ErrPromptLimit) || errors.Is(err, context.DeadlineExceeded)
				if !retry || ctx.Err() != nil || code != "operation_failed" || errors.Is(err, agentexec.ErrCleanup) || errors.Is(err, errWorkspace) {
					fatal = failure(code, "%s", msg)
				}
			} else {
				row.CompletePairs++
			}
			row.Runs = append(row.Runs, pair)
			if fatal != nil {
				break
			}
		}
		row.aggregate()
		r.Scenarios = append(r.Scenarios, row)
		if fatal != nil {
			return fatal
		}
		if row.Score.Lift == nil {
			incomplete = true
		}
	}
	if incomplete {
		return failure("operation_failed", "At least one scenario has no complete pair. Inspect repeat errors.")
	}
	return nil
}

func singleModel(models agentexec.Models) *string {
	if id := models.Single(""); id != "" {
		return &id
	}
	return nil
}

var errRunnerPolicy = errors.New("native runner policy unavailable")
var errWorkspace = errors.New("cannot prepare or clean the eval workspace")

func gradeArm(ctx context.Context, parent, template string, s scenario, call runner) (out *packageGrade, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	arm, err := os.MkdirTemp(parent, "arm-*")
	if err != nil {
		return nil, errors.Join(errWorkspace, err)
	}
	defer func() {
		if cleanup := os.RemoveAll(arm); cleanup != nil {
			err = errors.Join(err, errWorkspace, cleanup)
		}
	}()
	dir := filepath.Join(arm, "solve")
	if template == "" {
		err = os.Mkdir(dir, 0700)
	} else {
		err = os.CopyFS(dir, os.DirFS(template))
	}
	if err != nil {
		return nil, errors.Join(errWorkspace, err)
	}
	response, err := call(ctx, invocation{role: solve, dir: dir, prompt: s.task, treatment: template != ""})
	if err != nil {
		return nil, fmt.Errorf("solve failed: %w", err)
	}
	prompt, err := judgePrompt(dir, template, s, response.answer)
	if err != nil {
		return nil, err
	}
	blind := filepath.Join(arm, "judge")
	if err := os.Mkdir(blind, 0700); err != nil {
		return nil, errors.Join(errWorkspace, err)
	}
	judgment, err := call(ctx, invocation{role: judge, dir: blind, prompt: prompt})
	if err != nil {
		return nil, fmt.Errorf("judge failed: %w", err)
	}
	graded, err := verdict(judgment.answer, s.Criteria)
	if err != nil {
		return nil, err
	}
	out = &packageGrade{grade: graded, Activated: response.activated}
	if response.activationErr != nil {
		return out, response.activationErr
	}
	if template != "" && s.Skill != nil && !slices.Contains(out.Activated, *s.Skill) {
		cause := "not_activated"
		if len(out.Activated) > 0 {
			cause = "wrong_skill"
		}
		out.Cause = &cause
	}
	return out, nil
}

func (s scenarioReport) pairedScores(credit func(grade) float64) scores {
	var n, base, with float64
	for _, r := range s.Runs {
		if r.Error == nil {
			n++
			base += credit(*r.Baseline)
			with += credit(r.WithPackage.grade)
		}
	}
	if n == 0 {
		return scores{}
	}
	base /= n
	with /= n
	return scores{&base, &with, new(with - base)}
}

func (s *scenarioReport) aggregate() {
	s.Score = s.pairedScores(func(g grade) float64 { return g.Score })
	for i, c := range s.Criteria {
		rates := s.pairedScores(func(g grade) float64 {
			if slices.Contains(g.Met, c.ID) {
				return 1
			}
			return 0
		})
		s.Criteria[i].BaselineRate, s.Criteria[i].WithPackageRate, s.Criteria[i].Lift = rates.Baseline, rates.WithPackage, rates.Lift
	}
}

func modelList(models agentexec.Models) string {
	var ids []string
	for id := range models {
		if id == "" {
			id = "unreported"
		}
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return "unreported"
	}
	slices.Sort(ids)
	return strings.Join(ids, ", ")
}

func (r runReport) text(models string) string {
	var out strings.Builder
	fmt.Fprintf(&out, "%s %s · %s %s · %d of %d calls started\n", r.Package, r.Version, r.Agent, r.AgentVersion, r.Invocations, r.PlannedInvocations)
	fmt.Fprintln(&out, models)
	for _, s := range r.Scenarios {
		fmt.Fprintf(&out, "%s · %d of %d complete pairs\n", diagnostic.Escape(s.ID), s.CompletePairs, s.PlannedPairs)
		if s.Score.Lift != nil {
			fmt.Fprintf(&out, "  Baseline %.1f%%, with package %.1f%%, lift %+.1f points\n", 100**s.Score.Baseline, 100**s.Score.WithPackage, 100**s.Score.Lift)
			for _, c := range s.Criteria {
				fmt.Fprintf(&out, "  %s: %+.1f points\n", diagnostic.Escape(c.ID), 100**c.Lift)
			}
		}
		for _, p := range s.Runs {
			if p.Error != nil {
				fmt.Fprintf(&out, "  Repeat %d: %s\n", p.Repeat, diagnostic.Escape(p.Error.Message))
				continue
			}
			label := strings.Join(p.WithPackage.Activated, ", ")
			if label == "" {
				label = "none"
			}
			fmt.Fprintf(&out, "  Repeat %d activated: %s", p.Repeat, diagnostic.Escape(label))
			if p.WithPackage.Cause != nil {
				fmt.Fprintf(&out, " (%s)", *p.WithPackage.Cause)
			}
			out.WriteByte('\n')
		}
	}
	return strings.TrimSpace(out.String())
}
