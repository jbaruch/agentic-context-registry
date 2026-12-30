//go:build darwin || linux

package eval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

type invocationRole string

const (
	solve invocationRole = "solve"
	judge invocationRole = "judge"
)

type invocation struct {
	role   invocationRole
	dir    string
	prompt []byte
	skills map[string]string
}
type invocationResult struct {
	answer, model string
	activated     []string
	activationErr error
}
type runner func(context.Context, invocation) (invocationResult, error)

type runReport struct {
	Package      string           `json:"package"`
	Version      string           `json:"version"`
	Agent        string           `json:"agent"`
	AgentVersion string           `json:"agentVersion"`
	Model        *string          `json:"model"`
	JudgeModel   *string          `json:"judgeModel"`
	Skill        *string          `json:"skill"`
	Repeats      int              `json:"repeats"`
	Run          bool             `json:"run"`
	Invocations  int              `json:"invocations"`
	Scenarios    []scenarioReport `json:"scenarios"`
	Notices      []cli.Notice     `json:"notices"`
}
type scenarioReport struct {
	ID       string            `json:"id"`
	Skill    *string           `json:"skill"`
	Criteria []criterionReport `json:"criteria"`
	Runs     []repeatReport    `json:"runs"`
	Score    scores            `json:"score"`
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

func newReport(pkg manifest.Manifest, input cli.Invocation, version string) *runReport {
	r := &runReport{Package: pkg.Name, Version: pkg.Version, Agent: input.EvalRunner, AgentVersion: version, Repeats: input.EvalRepeats, Run: true, Notices: []cli.Notice{}}
	if input.EvalSkill != "" {
		r.Skill = &input.EvalSkill
	}
	return r
}

func (r *runReport) evaluate(ctx context.Context, workspace, template string, skills map[string]string, scenarios []scenario, invoke runner) error {
	r.Invocations = 4 * r.Repeats * len(scenarios)
	models := map[invocationRole]map[string]bool{solve: {}, judge: {}}
	defer func() { r.Model = singleModel(models[solve]); r.JudgeModel = singleModel(models[judge]) }()
	call := func(ctx context.Context, in invocation) (invocationResult, error) {
		out, err := invoke(ctx, in)
		if err == nil {
			models[in.role][out.model] = true
		}
		return out, err
	}
	var incomplete bool
	for _, s := range scenarios {
		row := scenarioReport{ID: s.ID, Skill: s.Skill}
		for _, c := range s.Criteria {
			row.Criteria = append(row.Criteria, criterionReport{criterion: c})
		}
		var fatal error
		for n := 1; n <= r.Repeats; n++ {
			pair := repeatReport{Repeat: n}
			base, err := gradeArm(ctx, workspace, "", nil, s, call)
			if base != nil {
				pair.Baseline = &base.grade
			}
			stage := "baseline"
			if err == nil {
				stage = "with-package"
				pair.WithPackage, err = gradeArm(ctx, workspace, template, skills, s, call)
			}
			if err != nil {
				code := "operation_failed"
				switch {
				case errors.Is(err, errVerdict):
					code = "eval_response_invalid"
				case errors.Is(err, agentexec.ErrRestrictedSession), errors.Is(err, errAccount), errors.Is(err, errRunnerPolicy), errors.Is(err, agentexec.ErrStart):
					code = "eval_runner_unavailable"
				}
				msg := fmt.Sprintf("%s: %v", stage, err)
				pair.Error = &runError{Code: code, Message: msg}
				if ctx.Err() != nil || code != "operation_failed" || errors.Is(err, agentexec.ErrCleanup) || errors.Is(err, errWorkspace) {
					fatal = failure(code, "%s", msg)
				}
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
		return failure("operation_failed", "At least one scenario has no complete pair. Inspect repeat errors and rerun.")
	}
	return nil
}

func singleModel(models map[string]bool) *string {
	if len(models) == 1 {
		for m := range models {
			if m != "" {
				return &m
			}
		}
	}
	return nil
}

var errWorkspace = errors.New("cannot prepare or clean the eval workspace")

func gradeArm(ctx context.Context, parent, template string, skills map[string]string, s scenario, call runner) (out *packageGrade, err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(parent, "solve-*")
	if err != nil {
		return nil, errors.Join(errWorkspace, err)
	}
	defer func() {
		if e := os.RemoveAll(dir); e != nil {
			err = errors.Join(err, errWorkspace, e)
		}
	}()
	if template != "" {
		if err := os.CopyFS(dir, os.DirFS(template)); err != nil {
			return nil, errors.Join(errWorkspace, err)
		}
	}
	// Give each solve an independent checkout, without user templates or hooks.
	if err := gitCommand(ctx, dir, "init", "--quiet", "--template=").Run(); err != nil {
		return nil, errors.Join(errWorkspace, err)
	}
	response, err := call(ctx, invocation{role: solve, dir: dir, prompt: s.task, skills: skills})
	if err != nil {
		return nil, fmt.Errorf("solve failed: %w", err)
	}
	prompt, err := judgePrompt(dir, template, s, response.answer)
	if err != nil {
		return nil, err
	}
	blind, err := os.MkdirTemp(parent, "judge-*")
	if err != nil {
		return nil, errors.Join(errWorkspace, err)
	}
	defer func() {
		if e := os.RemoveAll(blind); e != nil {
			err = errors.Join(err, errWorkspace, e)
		}
	}()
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

func (s *scenarioReport) aggregate() {
	var n, base, with float64
	for _, p := range s.Runs {
		if p.Error != nil {
			continue
		}
		n++
		base += p.Baseline.Score
		with += p.WithPackage.Score
	}
	if n == 0 {
		return
	}
	base /= n
	with /= n
	lift := with - base
	s.Score = scores{&base, &with, &lift}
	for i, c := range s.Criteria {
		var b, w float64
		for _, p := range s.Runs {
			if p.Error != nil {
				continue
			}
			if slices.Contains(p.Baseline.Met, c.ID) {
				b++
			}
			if slices.Contains(p.WithPackage.Met, c.ID) {
				w++
			}
		}
		b /= n
		w /= n
		delta := w - b
		s.Criteria[i].BaselineRate = &b
		s.Criteria[i].WithPackageRate = &w
		s.Criteria[i].Lift = &delta
	}
}

func (r runReport) text() string {
	var out strings.Builder
	fmt.Fprintf(&out, "%s %s · %s %s · %d repeats\n", r.Package, r.Version, r.Agent, r.AgentVersion, r.Repeats)
	for _, s := range r.Scenarios {
		fmt.Fprintln(&out, diagnostic.Escape(s.ID))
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
