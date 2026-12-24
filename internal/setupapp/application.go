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
	host     setup.Host
}

// NewApplication wraps the shipped application boundary with the interactive
// setup flow. host is the machine searched for installed agents: the binary
// passes setup.LocalHost() and a test passes the machine it wants.
func NewApplication(inner cli.Application, prompter Prompter, host setup.Host) *Application {
	return &Application{inner: inner, prompter: prompter, detect: detectProject, host: host}
}

// Execute asks whatever the invocation needs, then delegates. A realize or
// command that realizes and succeeded, or a check that reported drift, also names installed
// agents the project does not select.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	invocation, err := application.expandAllAgents(ctx, invocation)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	if invocation.Command == cli.CommandInit {
		return application.initialize(ctx, invocation)
	}
	selection, err := application.setupFirstInstall(ctx, invocation)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	if len(selection.Agents) != 0 {
		if !invocation.DryRun {
			if err := realize.CheckSetupMutation(invocation.ProjectDirectory, selection.Track); err != nil {
				return cli.Result{}, setupError(err)
			}
		}
		invocation.SelectedInstallSetup = &cli.InstallSetup{
			Agents: selection.Agents, Freshness: selection.Freshness, Track: selection.Track,
		}
	}
	if err := application.offerUnselected(ctx, invocation); err != nil {
		return cli.Result{}, setupError(err)
	}
	result, err := application.inner.Execute(ctx, invocation)
	if invocation.Command == cli.CommandInstall && downgradeChoiceRequired(err) && application.interactive(invocation) {
		result, err = application.chooseDowngrade(ctx, invocation)
	}
	if reportsUnselected(invocation.Command) && (err == nil || reportsDrift(err)) && !application.leavesToRealize(invocation) {
		result.Notices = append(result.Notices, application.unselectedNotices(invocation.ProjectDirectory, invocation.Output)...)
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
	if strings.Contains(invocation.Source, "#") || strings.HasPrefix(invocation.Source, "npm:") {
		// Install persists this selection with the dependency only after resolution.
		return selection, nil
	}
	if _, err := setup.Apply(ctx, invocation.ProjectDirectory, selection, invocation.DryRun); err != nil {
		return setup.Selection{}, err
	}
	if invocation.DryRun {
		// Nothing was written, so the preview carries the selection instead.
		return selection, nil
	}
	return setup.Selection{}, nil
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
		return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "downgrade_cancelled"}.WithMessage("rollback cancelled\nnothing was installed\nrerun 'acr install %s@%s' with --hold to roll back temporarily or --pin to replace latest with a permanent pin", invocation.Source, invocation.RequestedVersion)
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

// reportsDrift recognizes the exit-3 answer of a check or dry run that ran to
// completion and found changes, as opposed to a command that failed.
func reportsDrift(err error) bool {
	var commandErr *cli.Error
	return errors.As(err, &commandErr) && commandErr.Code == "realization_changes"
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

// realizesProject lists the commands that realize agents.yaml's selection,
// so an agent added on yes is covered by the run itself.
func realizesProject(command cli.Command) bool {
	switch command {
	case cli.CommandInstall, cli.CommandUpdate, cli.CommandResume, cli.CommandUninstall, cli.CommandRealize:
		return true
	}
	return false
}

// reportsUnselected adds check, which reports drift against the selection,
// to the commands that realize it. Read-only commands such as list, outdated,
// verify and freshness stay silent: they change nothing the notice could fix.
func reportsUnselected(command cli.Command) bool {
	return realizesProject(command) || command == cli.CommandCheck
}

// leavesToRealize reports whether this update stays silent because the
// session-start hook runs `acr update` and then `acr realize` and keeps both
// outputs: a run that cannot ask (no terminal, --json, --non-interactive)
// leaves the notice to the realize that follows.
func (application *Application) leavesToRealize(invocation cli.Invocation) bool {
	return invocation.Command == cli.CommandUpdate && !application.interactive(invocation)
}

// offerUnselected asks, before the command runs, whether to add installed
// agents realization accepts, so the command already covers them on yes. It
// never asks in a non-interactive or JSON run or a dry run, where the notice
// after the command carries the command.
// Declining, or any conflict, leaves agents.yaml as it was.
func (application *Application) offerUnselected(ctx context.Context, invocation cli.Invocation) error {
	if !realizesProject(invocation.Command) || invocation.DryRun || !application.interactive(invocation) {
		return nil
	}
	offer, ok := application.unselectedFor(invocation.ProjectDirectory)
	if !ok || !offer.offerable() {
		return nil
	}
	answer, err := application.prompter.Ask(ctx, Question{
		ID:     "unselected-agents",
		Prompt: "Installed but not selected in " + dependency.ProjectFilename + ": " + strings.Join(offer.missing, ", ") + ". Add to agents.yaml now?",
		Kind:   QuestionSingleChoice,
		Cancel: "no",
		Options: []Option{
			{Value: "yes", Label: "yes — select " + strings.Join(offer.proposed, ", ")},
			{Value: "no", Label: "no — leave agents.yaml as it is", Selected: true},
		},
	})
	if err != nil {
		return err
	}
	if answer.Cancelled || len(answer.Values) != 1 || answer.Values[0] != "yes" {
		return nil
	}
	_, err = setup.Apply(ctx, invocation.ProjectDirectory, setup.Selection{
		Agents: offer.proposed, Freshness: offer.stored.Freshness, Track: offer.stored.Track,
	}, false)
	return err
}
