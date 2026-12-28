// Package eval validates checkout-local scenarios and previews their invocation count.
package eval

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// Execute handles the offline preview command.
func Execute(input cli.Invocation) (cli.Result, error) {
	if input.EvalRunner == "claude" {
		return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("For eval, use --runner claude-code. Run %s.", previewCommand(input, input.EvalSkill, "claude-code"))
	}
	if input.EvalRunner != "" && !slices.Contains(setup.SupportedAgents(), input.EvalRunner) {
		return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("unknown eval runner %q\nchoose one of %v", input.EvalRunner, setup.SupportedAgents())
	}
	dir := input.ValidationPath
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(input.ProjectDirectory, dir)
	}
	pkg, err := manifest.Load(dir)
	if err != nil {
		failure := cli.Error{ExitCode: cli.ExitOperational, Code: "operation_failed", Cause: err}.WithMessage("load eval package: %v\ncheck the package path and agent-plugin.yaml", err)
		var invalid *manifest.ValidationErrors
		if errors.As(err, &invalid) && len(invalid.Issues) > 0 {
			failure.Code = string(invalid.Issues[0].Code)
			failure.Field = invalid.Issues[0].Field
		}
		return cli.Result{}, failure
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return cli.Result{}, err
	}
	defer root.Close()
	scenarios, err := discover(root, pkg)
	if err != nil {
		return cli.Result{}, cli.Error{ExitCode: cli.ExitOperational, Code: "invalid_evals", Cause: err, Actionable: true}.WithMessage("check package evals: %v\nfix the suite and retry acr eval", err)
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
			failure := cli.Error{ExitCode: cli.ExitOperational, Code: "invalid_evals", Actionable: true}
			if slices.ContainsFunc(pkg.Artifacts.Skills, func(s manifest.SkillArtifact) bool { return s.ID == input.EvalSkill }) {
				return cli.Result{}, failure.WithMessage("Skill %q has no scenarios. To preview the whole package, run %s.", input.EvalSkill, previewCommand(input, "", input.EvalRunner))
			}
			if len(choices) == 1 {
				return cli.Result{}, failure.WithMessage("Unknown skill %q. This package has scenarios for %s. Run %s.", input.EvalSkill, choices[0], previewCommand(input, choices[0], input.EvalRunner))
			}
			options := "Preview all scenarios"
			if len(choices) > 1 {
				options = "Skills with scenarios: " + strings.Join(choices, ", ") + ". Preview all scenarios"
			}
			return cli.Result{}, failure.WithMessage("Unknown skill %q. %s with %s.", input.EvalSkill, options, previewCommand(input, "", input.EvalRunner))
		}
	}
	return plan(pkg, input, scenarios), nil
}

func previewCommand(input cli.Invocation, skill, runner string) string {
	cmd := "acr eval " + cli.PathArgument(input.ValidationPath)
	if skill != "" {
		cmd += " --skill " + cli.PathArgument(skill)
	}
	if runner != "" {
		cmd += " --runner " + runner
	}
	if input.ProjectDirectory != "" && input.ProjectDirectory != "." {
		cmd += " --project " + cli.PathArgument(input.ProjectDirectory)
	}
	if input.EvalRepeats != 3 {
		cmd += fmt.Sprintf(" --repeats %d", input.EvalRepeats)
	}
	return cmd
}
