package setupapp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	if application.interactive(invocation) && (invocation.Command == cli.CommandRealize || invocation.Command == cli.CommandInit || invocation.Command == cli.CommandInstall || invocation.Command == cli.CommandUpdate) {
		ctx = realizeapp.WithHostChoice(ctx, application.chooseHost)
	}
	if invocation.Command == cli.CommandInstall || invocation.Command == cli.CommandInit {
		invocation.ProjectDirectory, err = filepath.Abs(invocation.ProjectDirectory)
		if err != nil {
			return cli.Result{}, setupError(realize.WrapProjectAccessError("resolve project directory", err))
		}
	}
	invocation, err = application.expandAllAgents(ctx, invocation)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	if invocation.Command == cli.CommandInit {
		return application.initialize(ctx, invocation)
	}
	firstInstall, err := needsInstallSetup(ctx, invocation)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	var verified *cli.PackageContents
	var lockOnlyPackage *dependency.SetupPackage
	if firstInstall {
		pkg := &dependency.SetupPackage{}
		if invocation.LockOnly {
			lockOnlyPackage = pkg
		}
		ctx = dependency.WithSetupPackage(ctx, pkg)
		defer func() {
			if cleanupErr := pkg.Close(); cleanupErr != nil {
				err = dependency.WithPackageCleanup(err, cleanupErr)
			}
		}()
		invocation.ChooseInstallSetup = func(contents cli.PackageContents) (*cli.InstallSetup, error) {
			verified = &contents
			selection, err := application.chooseSetup(ctx, invocation, false, verified, pkg)
			if err != nil {
				return nil, setupError(err)
			}
			return &cli.InstallSetup{Agents: selection.Agents, Freshness: selection.Freshness, Track: selection.Track}, nil
		}
	}
	var accepted []string
	var changed []cli.Notice
	if !firstInstall {
		// A first install just asked which agents to select, so the user chose.
		accepted, changed, err = application.offerUnselected(ctx, &invocation)
		if err != nil {
			return cli.Result{}, setupError(err)
		}
	}
	result, err = application.inner.Execute(ctx, invocation)
	if invocation.Command == cli.CommandInstall && downgradeChoiceRequired(err) && application.interactive(invocation) {
		result, err = application.chooseDowngrade(ctx, invocation)
	}
	if err != nil && accepted != nil {
		// The command's typed error renders alone, so the kept yes gets a notice.
		result.Notices = append(result.Notices, application.notRealizedNotice(invocation.ProjectDirectory, accepted))
	}
	switch {
	case changed != nil:
		result.Notices = append(result.Notices, changed...)
	case application.reportsUnselected(invocation) && ((err == nil && result.ExitCode == cli.ExitSuccess) || reportsDrift(err)) && (!firstInstall || len(invocation.Agents) > 0):
		if verified == nil {
			verified = result.PackageContents
		}
		result.Notices = append(result.Notices, application.unselectedNotices(ctx, invocation.ProjectDirectory, invocation.Output, verified, lockOnlyPackage)...)
	}
	return result, err
}

func (application *Application) chooseHost(ctx context.Context, kind realizeapp.Choice, options []realizeapp.SelectionOption, note string) (string, error) {
	question := Question{ID: "delivery-agent", Prompt: "Which agent should deliver plugin scripts for Antigravity?", Kind: QuestionSingleChoice, Cancel: "cancel"}
	if kind == realizeapp.RuleConsumer {
		question.Prompt = "Which agent should ACR keep for these rules?"
	}
	if note != "" {
		question.Prompt = note + "\n" + question.Prompt
	}
	for _, option := range options {
		agent := option.Name
		label := strings.Join(option.Agents, ", ")
		if len(option.Agents) > 1 {
			label = agent + " — select " + label
		}
		question.Options = append(question.Options, Option{Value: agent, Label: label})
	}
	question.Options = append(question.Options, Option{Value: "cancel", Label: "Cancel"})
	answer, err := application.prompter.Ask(ctx, question)
	if err != nil {
		return "", err
	}
	if answer.Cancelled || len(answer.Values) != 1 || answer.Values[0] == "cancel" {
		return "", nil
	}
	return answer.Values[0], nil
}

// needsInstallSetup checks the first-install boundary before resolving a package.
func needsInstallSetup(ctx context.Context, invocation cli.Invocation) (bool, error) {
	if invocation.Command != cli.CommandInstall || (invocation.Source == "" && invocation.LocalPath == "") {
		return false, nil
	}
	configured, err := setup.Configured(invocation.ProjectDirectory)
	if err != nil || configured {
		return false, err
	}
	if err := dependency.ValidateInstallSource(ctx, invocation); err != nil {
		return false, err
	}
	if !invocation.DryRun {
		if err := realize.CheckSetupMutation(invocation.ProjectDirectory, invocation.Track); err != nil {
			return false, err
		}
	}
	return true, nil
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
	switch command {
	case cli.CommandUpdate, cli.CommandRealize:
		return application.prompter.Interactive() || invocation.Output == cli.OutputJSON || invocation.NonInteractive ||
			invocation.DryRun || invocation.LockOnly || invocation.Track || invocation.Source != "" || len(invocation.Agents) > 0
	case cli.CommandResume, cli.CommandCheck, cli.CommandOutdated, cli.CommandVerify:
		return true
	}
	return realizesProject(command)
}

// asks reports whether this run can realize additions and may prompt. On a
// configured project --agent narrows realize but install ignores it.
func (application *Application) asks(invocation cli.Invocation) bool {
	narrowed := invocation.Command == cli.CommandRealize && len(invocation.Agents) != 0
	return realizesProject(invocation.Command) && !invocation.DryRun && !invocation.LockOnly && !narrowed && application.interactive(invocation)
}

// offerUnselected asks to add installed agents the project does not select
// and writes a yes before the command runs, changing only the agents field and
// only if agents.yaml still holds the bytes read before asking. It returns the selection a
// yes wrote, or, when another acr init changed agents.yaml meanwhile, the
// notice that replaces the usual one. A pending journal that blocks the write
// leaves the offer to the notice: realization owns that recovery.
func (application *Application) offerUnselected(ctx context.Context, invocation *cli.Invocation) (accepted []string, changed []cli.Notice, err error) {
	if !application.asks(*invocation) {
		return nil, nil, nil
	}
	configured, err := setup.Configured(invocation.ProjectDirectory)
	if err != nil || !configured {
		return nil, nil, nil
	}
	stored, snapshot, err := setup.StoredSnapshot(invocation.ProjectDirectory)
	if invocation.Command == cli.CommandUninstall && (err != nil || !snapshot.LockExists) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, []cli.Notice{{Code: "installed_agent_not_selected", Message: "could not load the project state (" + err.Error() + "), so ACR did not offer to add installed agents; fix the reported problem, then run '" + cli.ProjectCommand(invocation.ProjectDirectory, "acr", "init") + "'."}}, nil
	}
	offer, ok := application.unselectedFrom(ctx, invocation.ProjectDirectory, stored, nil, nil)
	if !ok || len(offer.missing) == 0 || len(offer.conflicts) != 0 {
		return nil, nil, nil
	}
	if realize.CheckSetupMutation(invocation.ProjectDirectory, false) != nil {
		return nil, nil, nil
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
		return nil, nil, err
	}
	if answer.Cancelled || len(answer.Values) != 1 || answer.Values[0] != "yes" {
		return nil, nil, nil
	}
	if invocation.Command == cli.CommandInstall || invocation.Command == cli.CommandRealize {
		invocation.OfferedAgents = offer.proposed
		invocation.OfferedAgainst = snapshot.Content
		return nil, nil, nil
	}
	layout := projectLayout(ctx, invocation.ProjectDirectory, stored, nil, nil)
	selected, err := setup.SelectAgents(ctx, invocation.ProjectDirectory, snapshot, offer.proposed, layout, invocation.Command == cli.CommandUninstall)
	if err != nil || selected.Written || selected.LockUnavailable {
		return selected.Stored, nil, err
	}
	changed = application.unselectedNotices(ctx, invocation.ProjectDirectory, invocation.Output, nil, nil)
	reason := dependency.ProjectFilename + " changed while ACR asked, so the yes was not written; it now selects " + selectionText(selected.Stored) + "."
	if len(selected.Conflicts) != 0 {
		reason = "the yes was not written, because " + refusedSelection(selected.Conflicts, "")
	}
	if len(changed) == 0 {
		changed = []cli.Notice{{Code: "installed_agent_not_selected", Message: reason}}
	} else {
		changed[0].Message = reason + "\n" + changed[0].Message
	}
	return nil, changed, nil
}

// notRealizedNotice reports the live selection after a failed command. The
// realize advice holds only while the accepted agents are still selected.
func (application *Application) notRealizedNotice(projectDirectory string, accepted []string) cli.Notice {
	live, err := dependency.LoadProject(projectDirectory)
	if err != nil {
		return cli.Notice{Code: cli.CodeSelectedAgentsChanged, Message: "could not re-read " + dependency.ProjectFilename + " after the error (" + err.Error() + "), so the accepted agents may no longer be selected; check which agents it selects before running '" + cli.ProjectCommand(projectDirectory, "acr", "realize") + "'."}
	}
	for _, agent := range accepted {
		if !contains(live.Agents, agent) {
			return cli.Notice{Code: cli.CodeSelectedAgentsChanged, Message: dependency.ProjectFilename + " changed after you accepted " + strings.Join(accepted, ", ") + " and now selects " + selectionText(live.Agents) + "; the accepted agents are no longer all selected."}
		}
	}
	return cli.Notice{Code: cli.CodeSelectedAgentsNotRealized, Message: dependency.ProjectFilename + " now selects " + strings.Join(live.Agents, ", ") + "; run '" + cli.ProjectCommand(projectDirectory, "acr", "realize") + "' after fixing the error."}
}

// selectionText names a selection, saying so when it is empty.
func selectionText(agents []string) string {
	if len(agents) == 0 {
		return "no agents"
	}
	return strings.Join(agents, ", ")
}
