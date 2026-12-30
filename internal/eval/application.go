// Package eval previews checkout-local scenarios and runs native package comparisons.
package eval

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// Execute handles an eval without CLI build metadata.
func Execute(input cli.Invocation) (cli.Result, error) {
	return ExecuteContext(context.Background(), input, "dev")
}

// ExecuteContext uses the command lifetime and build version for a native run.
func ExecuteContext(ctx context.Context, input cli.Invocation, version string) (cli.Result, error) {
	if input.EvalRunner == "claude" {
		input.EvalRunner = "claude-code"
		return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("For eval, use --runner claude-code. Run %s", input.AuthorCommand())
	}
	if input.EvalRunner != "" && !slices.Contains(setup.SupportedAgents(), input.EvalRunner) {
		return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("unknown eval runner %q\nchoose one of %v", input.EvalRunner, setup.SupportedAgents())
	}
	dir := input.ValidationPath
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(input.ProjectDirectory, dir)
	}
	if input.EvalRun {
		if input.EvalRunner == "" {
			return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("Choose an explicit --runner with --run.")
		}
		if input.EvalRunner != "claude-code" {
			return cli.Result{}, failure("eval_runner_unavailable", "Eval execution for %s is not available yet.", input.EvalRunner)
		}
		return runCheckout(ctx, input, dir, version)
	}
	pkg, scenarios, err := loadSuite(input, dir)
	if err != nil {
		return cli.Result{}, err
	}
	return plan(pkg, input, scenarios), nil
}

func failure(code, format string, args ...any) error {
	return cli.Error{ExitCode: cli.ExitOperational, Code: code, Actionable: true}.WithMessage(format, args...)
}

func loadSuite(input cli.Invocation, dir string) (manifest.Manifest, []scenario, error) {
	pkg, err := manifest.Load(dir)
	if err != nil {
		failure := cli.Error{ExitCode: cli.ExitOperational, Code: "operation_failed", Cause: err}.WithMessage("load eval package: %v\ncheck the package path and agent-plugin.yaml", err)
		var invalid *manifest.ValidationErrors
		if errors.As(err, &invalid) && len(invalid.Issues) > 0 {
			failure.Code = string(invalid.Issues[0].Code)
			failure.Field = invalid.Issues[0].Field
		}
		return pkg, nil, failure
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return pkg, nil, err
	}
	defer root.Close()
	scenarios, err := discover(root, pkg)
	if err != nil {
		return pkg, nil, cli.Error{ExitCode: cli.ExitOperational, Code: "invalid_evals", Cause: err, Actionable: true}.WithMessage("check package evals: %v\nfix the suite and retry %s", err, input.AuthorCommand())
	}
	if input.EvalSkill != "" {
		var choices []string
		for _, s := range scenarios {
			if s.Skill != nil {
				choices = append(choices, *s.Skill)
			}
		}
		slices.Sort(choices)
		choices = slices.Compact(choices)
		scenarios = slices.DeleteFunc(scenarios, func(s scenario) bool { return s.Skill == nil || *s.Skill != input.EvalSkill })
		if len(scenarios) == 0 {
			input.EvalRun = false // The recovery suggestions explicitly offer an offline preview.
			missingSkill := input.EvalSkill
			input.EvalSkill = ""
			failure := cli.Error{ExitCode: cli.ExitOperational, Code: "invalid_evals", Actionable: true}
			if slices.ContainsFunc(pkg.Artifacts.Skills, func(s manifest.SkillArtifact) bool { return s.ID == missingSkill }) {
				return pkg, nil, failure.WithMessage("Skill %q has no scenarios. To preview the whole package, run %s", missingSkill, input.AuthorCommand())
			}
			if len(choices) == 1 {
				input.EvalSkill = choices[0]
				return pkg, nil, failure.WithMessage("Unknown skill %q. This package has scenarios for %s. Run %s", missingSkill, choices[0], input.AuthorCommand())
			}
			options := "Preview all scenarios"
			if len(choices) > 1 {
				options = "Skills with scenarios: " + strings.Join(choices, ", ") + ". Preview all scenarios"
			}
			return pkg, nil, failure.WithMessage("Unknown skill %q. %s with %s", missingSkill, options, input.AuthorCommand())
		}
	}
	return pkg, scenarios, nil
}
