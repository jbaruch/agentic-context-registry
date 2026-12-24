// Package eval validates checkout-local scenarios and previews their invocation count.
package eval

import (
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// Execute handles the offline command. Execution stays disabled across builds.
func Execute(input cli.Invocation) (cli.Result, error) {
	if input.EvalRunner != "" && !slices.Contains(setup.SupportedAgents(), input.EvalRunner) {
		return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("unknown eval runner %q\nchoose one of %v", input.EvalRunner, setup.SupportedAgents())
	}
	if input.EvalRun {
		return cli.Result{}, cli.Error{ExitCode: cli.ExitOperational, Code: "not_implemented", Actionable: true}.WithMessage("eval execution is unavailable\nomit --run to preview the suite")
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
	scenarios, err := discover(root, pkg, input.EvalSkill)
	if err != nil {
		return cli.Result{}, cli.Error{ExitCode: cli.ExitOperational, Code: "invalid_evals", Cause: err, Actionable: true}.WithMessage("check package evals: %v\nfix the suite and retry acr eval", err)
	}
	return plan(pkg, input, scenarios), nil
}
