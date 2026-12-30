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
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// ExecuteContext uses the command lifetime and build version for a native run.
func ExecuteContext(ctx context.Context, input cli.Invocation, version string) (cli.Result, error) {
	if input.EvalRunner == "claude" {
		input.EvalRunner = "claude-code"
	}
	missingRunner := input.EvalRun && input.EvalRunner == ""
	unknownRunner := input.EvalRunner != "" && !slices.Contains(setup.SupportedAgents(), input.EvalRunner)
	if missingRunner || unknownRunner {
		unknown := input.EvalRunner
		input.EvalRun, input.EvalRunner = false, ""
		if installed := setup.InstalledExecutables(); len(installed) > 0 {
			input.EvalRunner = installed[0]
		}
		usage := cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}
		if missingRunner {
			return cli.Result{}, usage.WithMessage("Choose an explicit --runner with --run.\nPreview with %s", input.AuthorCommand())
		}
		return cli.Result{}, usage.WithMessage("Unknown eval runner %q. Choose one of %v.\nPreview with %s", unknown, setup.SupportedAgents(), input.AuthorCommand())
	}
	dir := input.ValidationPath
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(input.ProjectDirectory, dir)
	}
	if input.EvalRun {
		result, err := runCheckout(ctx, input, dir, version)
		return runOutcome(input, result, err)
	}
	pkg, scenarios, err := previewSuite(ctx, input, dir)
	if err != nil {
		return cli.Result{}, suiteError(input, err)
	}
	return plan(pkg, input, scenarios), nil
}

func runOutcome(input cli.Invocation, result cli.Result, err error) (cli.Result, error) {
	if err == nil {
		return result, nil
	}
	if result.Value == nil {
		return result, suiteError(input, err)
	}
	input.EvalRun = false
	preview := input.AuthorCommand()
	result.Message += "\nPreview offline with " + string(preview)
	code, summary := "operation_failed", err.Error()
	// The repeat already identifies the failed call in both formats.
	if problem, ok := errors.AsType[*cli.Error](err); ok {
		code, summary = problem.Code, "Run stopped"
	}
	stopped := cli.Error{ExitCode: cli.ExitOperational, Code: code, Actionable: true, Cause: err}.
		WithMessage("%s\nPreview offline with %s", summary, preview)
	stopped.TextMessage = diagnostic.Escape(summary)
	return result, stopped
}

func suiteError(input cli.Invocation, err error) error {
	var missing *missingSuite
	if errors.As(err, &missing) {
		input.EvalRun = false
		return failure("invalid_evals", "%v. No calls started or results written.\nPreview with %s", missing, input.AuthorCommand())
	}
	return err
}

func failure(code, format string, args ...any) error {
	return cli.Error{ExitCode: cli.ExitOperational, Code: code, Actionable: true}.WithMessage(format, args...)
}

// A checkout already supplied its bounded, validated manifest. Only unpacked
// previews need to read one here.
func loadSuite(input cli.Invocation, dir string, pkg manifest.Manifest) (manifest.Manifest, []scenario, error) {
	if pkg.Name == "" {
		var err error
		pkg, err = manifest.Load(dir)
		if err != nil {
			return pkg, nil, manifestFailure(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return pkg, nil, err
	}
	defer root.Close()
	scenarios, err := discover(root, pkg, input.EvalSkill)
	if err != nil {
		input.EvalRun = false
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

func manifestFailure(err error) error {
	failure := cli.Error{ExitCode: cli.ExitOperational, Code: "operation_failed", Cause: err}.WithMessage("load eval package: %v\ncheck the package path and agent-plugin.yaml", err)
	var invalid *manifest.ValidationErrors
	if errors.As(err, &invalid) && len(invalid.Issues) > 0 {
		failure.Code = string(invalid.Issues[0].Code)
		failure.Field = invalid.Issues[0].Field
	}
	return failure
}
