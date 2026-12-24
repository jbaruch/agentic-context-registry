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

// Execute asks whatever the invocation needs, then delegates. Eligible
// commands report unselected agents on success or realization drift.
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
	restore, err := application.offerUnselected(ctx, invocation)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	result, err := application.inner.Execute(ctx, invocation)
	if invocation.Command == cli.CommandInstall && downgradeChoiceRequired(err) && application.interactive(invocation) {
		result, err = application.chooseDowngrade(ctx, invocation)
	}
	if err != nil && restore != nil {
		if restoreErr := restore(); restoreErr != nil {
			err = errors.Join(err, restoreErr)
		} else {
			result.Notices = append(result.Notices, cli.Notice{Code: "agents_yaml_restored", Message: "The command failed, so the agents in " + dependency.ProjectFilename + " are back to what they were before the offer."})
		}
	}
	if reportsUnselected(invocation.Command) && (err == nil || reportsDrift(err)) {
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

// realizesProject lists commands that apply the stored selection by default.
func realizesProject(command cli.Command) bool {
	switch command {
	case cli.CommandInstall, cli.CommandUpdate, cli.CommandUninstall, cli.CommandRealize:
		return true
	}
	return false
}

// resume stops after writing state, check reports drift, and freshness runs
// from a session hook. All three report unselected agents without asking.
func reportsUnselected(command cli.Command) bool {
	return realizesProject(command) || command == cli.CommandResume || command == cli.CommandCheck || command == cli.CommandFreshness
}

// asks reports whether this run can realize additions and may prompt. On a
// configured project --agent narrows realize but install ignores it.
func (application *Application) asks(invocation cli.Invocation) bool {
	narrowed := invocation.Command == cli.CommandRealize && len(invocation.Agents) != 0
	return realizesProject(invocation.Command) && !invocation.DryRun && !invocation.LockOnly && !narrowed && application.interactive(invocation)
}

// offerUnselected asks to add installed agents the project does not select. On
// a yes it returns a function that puts agents.yaml back to its prior bytes,
// for a command that then fails.
func (application *Application) offerUnselected(ctx context.Context, invocation cli.Invocation) (func() error, error) {
	if !application.asks(invocation) {
		return nil, nil
	}
	offer, ok := application.unselectedFor(invocation.ProjectDirectory)
	if !ok || len(offer.missing) == 0 || len(offer.conflicts) != 0 {
		return nil, nil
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
		return nil, err
	}
	if answer.Cancelled || len(answer.Values) != 1 || answer.Values[0] != "yes" {
		return nil, nil
	}
	if _, err := setup.Apply(ctx, invocation.ProjectDirectory, setup.Selection{
		Agents: offer.proposed, Freshness: offer.stored.Freshness, Track: offer.stored.Track,
	}, false); err != nil {
		return nil, err
	}
	return func() error {
		// Reset only the agents: the failed command may already have declared
		// a dependency the lock records.
		current, err := setup.Stored(invocation.ProjectDirectory)
		if err != nil {
			return err
		}
		current.Agents = offer.stored.Agents
		_, err = setup.Apply(ctx, invocation.ProjectDirectory, current, false)
		return err
	}, nil
}
