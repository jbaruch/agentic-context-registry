package setupapp

import (
	"context"
	"errors"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// Application is the outermost cli.Application decorator: the setup questions
// live here and nowhere else, so no domain service gains an io.Reader or a
// prompt-aware flag.
type Application struct {
	inner    cli.Application
	prompter Prompter
	detect   detector
}

// NewApplication wraps the shipped application boundary with the interactive
// setup flow.
func NewApplication(inner cli.Application, prompter Prompter) *Application {
	return &Application{inner: inner, prompter: prompter, detect: detectProject}
}

// Execute asks whatever the invocation needs, then delegates.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	if invocation.Command == cli.CommandInit {
		return application.initialize(ctx, invocation)
	}
	selection, err := application.setupFirstInstall(ctx, invocation)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	var release func() error
	if len(selection.Agents) != 0 && !invocation.DryRun {
		if err := realize.CheckSetupMutation(invocation.ProjectDirectory, selection.Track); err != nil {
			return cli.Result{}, setupError(err)
		}
		// A refused selection must not create or retire transaction paths.
		// Hold the claim through dependency writes only after resolution succeeds.
		invocation.ClaimSelectedInstallWrite = func() error {
			claimRelease, err := realize.ClaimSetupMutation(invocation.ProjectDirectory, selection.Track)
			if err != nil {
				return setupError(err)
			}
			release = claimRelease
			return nil
		}
	}
	result, err := application.inner.Execute(ctx, invocation)
	if invocation.Command == cli.CommandInstall && downgradeChoiceRequired(err) && application.interactive(invocation) {
		result, err = application.chooseDowngrade(ctx, invocation)
	}
	if release != nil {
		if releaseErr := release(); releaseErr != nil {
			return result, errors.Join(err, setupError(releaseErr))
		}
	}
	if err == nil && result.ExitCode == cli.ExitSuccess && len(selection.Agents) != 0 {
		if _, applyErr := setup.Apply(invocation.ProjectDirectory, selection, invocation.DryRun); applyErr != nil {
			return cli.Result{}, setupError(applyErr)
		}
	}
	return result, err
}

// setupFirstInstall answers the init questions before the first acr install
// SOURCE of a project that has no agents.yaml. Absence, not an empty agents
// list, is the trigger: a project that deliberately selected nothing must not
// be asked again on every install. A bare acr install reconciles declarations
// a project without an agents.yaml does not have, so it asks nothing.
func (application *Application) setupFirstInstall(ctx context.Context, invocation cli.Invocation) (setup.Selection, error) {
	if invocation.Command != cli.CommandInstall || (invocation.Source == "" && invocation.LocalPath == "") {
		return setup.Selection{}, nil
	}
	configured, err := setup.Configured(invocation.ProjectDirectory)
	if err != nil || configured {
		return setup.Selection{}, err
	}
	if err := dependency.ValidateInstallSource(invocation); err != nil {
		return setup.Selection{}, err
	}
	selection, err := application.chooseSetup(ctx, invocation, configured)
	if err != nil {
		return setup.Selection{}, err
	}
	if strings.Contains(invocation.Source, "#") {
		// A missing selected plugin must not leave either setup file behind.
		return selection, nil
	}
	_, err = setup.Apply(invocation.ProjectDirectory, selection, invocation.DryRun)
	return setup.Selection{}, err
}

// chooseDowngrade asks the three-option rollback question and re-invokes the
// inner application exactly once. The first attempt cost nothing: the install
// service refuses before it resolves anything and before it writes either
// state file, so the question is free. A second downgrade_choice_required
// propagates unchanged rather than looping.
func (application *Application) chooseDowngrade(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	answer, err := application.prompter.Ask(ctx, downgradeQuestion(invocation.Source, invocation.RequestedVersion))
	if err != nil {
		return cli.Result{}, err
	}
	if answer.Cancelled || len(answer.Values) != 1 {
		return cli.Result{}, &cli.Error{
			ExitCode: cli.ExitUsage,
			Code:     "downgrade_cancelled",
			Message: "rollback cancelled; nothing was installed; rerun 'acr install " + invocation.Source + "@" + invocation.RequestedVersion +
				"' with --hold to roll back temporarily or --pin to replace latest with a permanent pin",
		}
	}
	invocation.Downgrade = cli.DowngradeChoice(answer.Values[0])
	return application.inner.Execute(ctx, invocation)
}

// downgradeQuestion offers the two recorded outcomes plus cancel. There is no
// default: a rollback is never chosen by pressing Enter.
func downgradeQuestion(source, requested string) Question {
	return Question{
		ID:     "downgrade",
		Prompt: "Installing " + source + "@" + requested + " rolls a latest dependency backwards. Record it as:",
		Kind:   QuestionSingleChoice,
		Cancel: "cancel",
		Options: []Option{
			{Value: string(cli.DowngradeHold), Label: "hold — keep requesting latest behind a resume barrier"},
			{Value: string(cli.DowngradePin), Label: "pin — replace latest with a permanent pin"},
			{Value: "cancel", Label: "cancel — install nothing"},
		},
	}
}

func downgradeChoiceRequired(err error) bool {
	var commandErr *cli.Error
	return errors.As(err, &commandErr) && commandErr.Code == cli.CodeDowngradeChoiceRequired
}

// interactive reports whether this invocation may prompt. --json turns
// prompting off outright so stdout carries exactly one envelope;
// --non-interactive and a non-terminal stdin both mean the typed refusal the
// inner application already returns.
func (application *Application) interactive(invocation cli.Invocation) bool {
	return application.prompter.Interactive() && !invocation.NonInteractive && invocation.Output != cli.OutputJSON
}
