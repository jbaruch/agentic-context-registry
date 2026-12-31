package setupapp

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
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
	check    setup.CapabilityCheck
}

// NewApplication wraps the shipped application boundary with the interactive
// setup flow. host is the machine searched for installed agents: the binary
// passes setup.LocalHost() and a test passes the machine it wants.
func NewApplication(inner cli.Application, prompter Prompter, host setup.Host, remotes ...dependency.GitHub) *Application {
	app := &Application{inner: inner, prompter: prompter, detect: detectProject, host: host}
	if len(remotes) > 0 {
		resolver := dependency.NewResolver(remotes[0])
		app.check = func(ctx context.Context, root *os.Root, state *dependency.State, prose []byte, hosts []string) error {
			return realizeapp.CheckInitCapabilities(ctx, root, state, resolver, prose, hosts)
		}
	}
	return app
}

// Execute asks whatever the invocation needs, then delegates. Eligible
// commands report unselected agents on success or realization drift.
func (application *Application) Execute(ctx context.Context, invocation cli.Invocation) (result cli.Result, err error) {
	ctx = adapter.WithSkillSettings(ctx)
	if invocation.Command == cli.CommandInstall && !invocation.Reconcile {
		if err := dependency.ValidateInstallSource(ctx, invocation); err != nil {
			return cli.Result{}, err
		}
	}
	if application.interactive(invocation) && (invocation.Command == cli.CommandRealize || invocation.Command == cli.CommandInit || invocation.Command == cli.CommandInstall || invocation.Command == cli.CommandUpdate) {
		ctx = realizeapp.WithSelectionChoice(ctx, application.chooseSelection)
	}
	if invocation.Command == cli.CommandInstall || invocation.Command == cli.CommandInit {
		// Detection, the rule preview and installation read one directory.
		invocation.ProjectDirectory = cli.RecoveryProject(ctx, invocation.ProjectDirectory)
	}
	invocation, err = application.expandAllAgents(ctx, invocation)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	if invocation.Command == cli.CommandInit {
		return application.initialize(ctx, invocation)
	}
	first, err := application.setupInstall(ctx, &invocation)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	if first != nil {
		ctx = dependency.WithSetupPackage(ctx, &first.pkg)
		defer func() {
			if cleanupErr := first.pkg.Close(); cleanupErr != nil {
				err = dependency.WithPackageCleanup(err, cleanupErr)
			}
		}()
	}
	result, err = application.inner.Execute(ctx, invocation)
	if invocation.Command == cli.CommandInstall && downgradeChoiceRequired(err) && application.interactive(invocation) {
		result, err = application.chooseDowngrade(ctx, invocation)
	}
	// A first install without --agent just chose the selection.
	if application.reportsUnselected(invocation) && ((err == nil && result.ExitCode == cli.ExitSuccess) || reportsDrift(err)) && (first == nil || len(invocation.Agents) > 0) {
		contents := result.PackageContents
		var lockOnly *dependency.SetupPackage
		if first != nil && first.verified != nil {
			contents = first.verified // A lock-only first install also verified its package.
			if invocation.LockOnly {
				lockOnly = &first.pkg
			}
		}
		result.Notices = append(result.Notices, application.unselectedNotices(ctx, invocation.ProjectDirectory, invocation.Output, contents, lockOnly, application.interactive(invocation), invocation.Command == cli.CommandCheck, readsPackages(invocation.Command))...)
	}
	return result, err
}

func (application *Application) chooseSelection(ctx context.Context, options []realizeapp.SelectionOption, note string) (*realizeapp.SelectionOption, error) {
	question := Question{ID: "delivery-agent", Prompt: note + "\nWhich agents should ACR keep?", Kind: QuestionSingleChoice}
	if len(options) == 1 && len(options[0].Removed) != 0 {
		// One way forward: confirm it rather than list the agents that remain.
		names := make([]string, len(options[0].Removed))
		for i, agent := range options[0].Removed {
			names[i] = agentNames[agent]
		}
		without := "Continue without " + strings.Join(names, " and ")
		question.Prompt, question.Cancel = note+"\n"+without+"?", "cancel"
		question.Options = []Option{{Value: strings.Join(options[0].Agents, "+"), Label: without, Selected: true}, {Value: "cancel", Label: "Cancel"}}
	} else {
		for i, option := range options {
			agents := strings.Join(option.Agents, "+")
			question.Options = append(question.Options, Option{Value: agents, Label: agents, Selected: i == 0})
		}
	}
	answer, err := application.prompter.Ask(ctx, question)
	if err != nil {
		return nil, err
	}
	if !answer.Cancelled && len(answer.Values) == 1 {
		for i, row := range question.Options {
			if row.Value == answer.Values[0] && i < len(options) {
				return &options[i], nil
			}
		}
	}
	return nil, cli.Error{ExitCode: cli.ExitUsage, Code: "setup_cancelled", Actionable: true}.WithMessage("setup cancelled. Nothing was written.")
}

// firstInstall is the setup a first install binds to package verification:
// the verified contents, once setup asked, and the package borrowed for the
// rule preview until the command returns.
type firstInstall struct {
	verified *cli.PackageContents
	pkg      dependency.SetupPackage
}

func (application *Application) setupInstall(ctx context.Context, invocation *cli.Invocation) (*firstInstall, error) {
	if invocation.Command != cli.CommandInstall {
		return nil, nil
	}
	invocation.CheckInstallSetup = func(original []byte, proposed cli.InstallSetup) error {
		return application.checkInstallSetup(ctx, *invocation, original, proposed)
	}
	configured, err := setup.Configured(invocation.ProjectDirectory)
	if err != nil {
		return nil, err
	}
	if !configured && invocation.Reconcile && !invocation.LockOnly && !invocation.DryRun && !invocation.FreshnessExplicit && len(invocation.Agents) == 0 {
		return nil, application.chooseBareInstallAgents(ctx, invocation)
	}
	if configured || invocation.Reconcile {
		if len(invocation.Agents) == 0 && !invocation.FreshnessExplicit {
			return nil, nil
		}
		return nil, application.installSelection(ctx, invocation)
	}
	// Bind first setup to verification so the installer commits both together.
	if !invocation.DryRun {
		if err := realize.CheckSetupMutation(invocation.ProjectDirectory, invocation.Track); err != nil {
			return nil, err
		}
	}
	first := &firstInstall{}
	invocation.ChooseInstallSetup = func(contents cli.PackageContents) (*cli.InstallSetup, error) {
		first.verified = &contents
		selection, err := application.chooseSetup(ctx, *invocation, false, first.verified, &first.pkg)
		if err != nil {
			return nil, setupError(err)
		}
		return &cli.InstallSetup{Agents: selection.Agents, Freshness: selection.Freshness, Track: selection.Track}, nil
	}
	return first, nil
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
		return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "downgrade_cancelled"}.WithMessage("rollback cancelled\nnothing was installed\nrerun '%s' with --hold to roll back temporarily or --pin to replace latest with a permanent pin", cli.ProjectCommand(invocation.ProjectDirectory, "acr", "install", invocation.Source+"@"+invocation.RequestedVersion))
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

// readsPackages reports whether command already loads the locked packages,
// so its advice may load them too; verify, outdated and resume do not.
func readsPackages(command cli.Command) bool {
	return realizesProject(command) || command == cli.CommandCheck
}

// realizesProject lists commands that apply the stored selection by default.
func realizesProject(command cli.Command) bool {
	switch command {
	case cli.CommandInstall, cli.CommandUpdate, cli.CommandUninstall, cli.CommandRealize:
		return true
	}
	return false
}

// Unattended update and realize are also called by installed session hooks.
// Keep coverage available to explicit checks and structured status readers.
func (application *Application) reportsUnselected(invocation cli.Invocation) bool {
	command := invocation.Command
	if application.interactive(invocation) && command != cli.CommandCheck {
		return false
	}
	switch command {
	case cli.CommandUpdate, cli.CommandRealize:
		return application.prompter.Interactive() || invocation.Output == cli.OutputJSON || invocation.NonInteractive ||
			invocation.DryRun || invocation.LockOnly || invocation.Track || invocation.Source != "" || len(invocation.Agents) > 0
	case cli.CommandResume, cli.CommandCheck, cli.CommandOutdated, cli.CommandVerify:
		return true
	}
	return realizesProject(command)
}

// notRealizedNotice reports the live selection after a failed command. The
// realize advice holds only while the accepted agents are still selected.
func (application *Application) notRealizedNotice(ctx context.Context, projectDirectory string, accepted []string) cli.Notice {
	live, err := dependency.LoadProject(projectDirectory)
	if err != nil {
		return cli.Notice{Code: cli.CodeSelectedAgentsChanged, Message: "could not re-read " + dependency.ProjectFilename + " after the error (" + err.Error() + "), so the accepted agents may no longer be selected; check which agents it selects before running '" + cli.ProjectCommand(projectDirectory, "acr", "realize") + "'."}
	}
	for _, agent := range accepted {
		if !contains(live.Agents, agent) {
			return cli.Notice{Code: cli.CodeSelectedAgentsChanged, Message: dependency.ProjectFilename + " changed after you accepted " + strings.Join(accepted, ", ") + " and now selects " + selectionText(live.Agents) + "; the accepted agents are no longer all selected."}
		}
	}
	return cli.Notice{Code: cli.CodeSelectedAgentsNotRealized, Message: "Saved " + strings.Join(live.Agents, ", ") + " in agents.yaml. After fixing the error, run " + cli.RecoveryCommand(ctx, cli.CommandRealize, nil)}
}

// selectionText names a selection, saying so when it is empty.
func selectionText(agents []string) string {
	if len(agents) == 0 {
		return "no agents"
	}
	return strings.Join(agents, ", ")
}
