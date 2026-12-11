package setupapp

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// detector reports which agents a project already uses. It is a field on
// Application so a test drives the selection without building an agent tree.
type detector func(context.Context, string) ([]string, error)

// initialize answers the setup questions, writes the selections, and renders
// the result.
func (application *Application) initialize(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	configured, err := setup.Configured(invocation.ProjectDirectory)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	selection, err := application.chooseSetup(ctx, invocation, configured)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	result, err := setup.Apply(invocation.ProjectDirectory, selection, invocation.DryRun)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	return cli.Result{Message: initMessage(result, invocation.DryRun), Value: result}, nil
}

// chooseSetup answers the agent and freshness questions without writing them.
func (application *Application) chooseSetup(ctx context.Context, invocation cli.Invocation, configured bool) (setup.Selection, error) {
	stored, err := setup.Stored(invocation.ProjectDirectory)
	if err != nil {
		return setup.Selection{}, err
	}
	agents, err := application.chooseAgents(ctx, invocation, configured, stored)
	if err != nil {
		return setup.Selection{}, err
	}
	policy, err := application.chooseFreshness(ctx, invocation, stored)
	if err != nil {
		return setup.Selection{}, err
	}
	return setup.Selection{Agents: agents, Freshness: string(policy), Track: invocation.Track}, nil
}

// chooseAgents resolves the agent selection. A repeated --agent wins outright
// and replaces a stored selection, which is the only way to narrow one. On a
// project that already has an agents.yaml the stored selection is
// pre-selected and detection only contributes candidates, so nothing is
// overwritten silently.
//
// A project with no agents.yaml pre-selects every detected agent, in the
// project tree or installed on the machine, except one setup.CompatibleDefault
// withholds. A withheld agent the answer still omits is reported by name.
//
// A configured project that cannot prompt returns its stored selection before
// detection runs. Detection contributes only candidates for a question nobody
// will be asked, so running it would let a malformed detected agent file fail
// an acr init --non-interactive that has nothing to decide.
func (application *Application) chooseAgents(ctx context.Context, invocation cli.Invocation, configured bool, stored setup.Selection) ([]string, error) {
	if len(invocation.Agents) != 0 {
		return supportedAgents(invocation.Agents)
	}
	interactive := application.interactive(invocation)
	if configured && !interactive {
		return refuseEmptySelection(stored.Agents)
	}
	detected, err := application.detectAgents(ctx, invocation.ProjectDirectory)
	if err != nil {
		return nil, err
	}
	preselected, withheld := stored.Agents, []string(nil)
	if !configured {
		preselected, withheld = setup.CompatibleDefault(detected)
	}
	selected := preselected
	if interactive {
		answer, err := application.prompter.Ask(ctx, agentQuestion(detected, preselected, withheld))
		if err != nil {
			return nil, err
		}
		if answer.Cancelled {
			return nil, cancelledSetup()
		}
		selected = answer.Values
	}
	agents, err := supportedAgents(selected)
	if err != nil {
		return nil, err
	}
	for _, agent := range withheld {
		if !contains(agents, agent) {
			cli.ReportNotice(ctx, withheldNotice(agent, agents))
		}
	}
	return agents, nil
}

// detectAgents merges the agents the project tree shows evidence of with the
// agents installed on the machine. Only the project half can fail.
func (application *Application) detectAgents(ctx context.Context, projectDirectory string) ([]string, error) {
	project, err := application.detect(ctx, projectDirectory)
	if err != nil {
		return nil, err
	}
	return setup.Union(project, setup.Installed(application.host)), nil
}

// expandAllAgents replaces --agent all with every detected agent. The parser
// has already refused all beside a name.
//
// init and install run before packages are resolved, so they refuse a
// detected set setup.CompatibleDefault would not offer rather than write a
// selection the first hook-carrying package breaks. realize and check know the
// packages, so their own refusals decide.
func (application *Application) expandAllAgents(ctx context.Context, invocation cli.Invocation) (cli.Invocation, error) {
	if len(invocation.Agents) != 1 || invocation.Agents[0] != cli.AllAgents {
		return invocation, nil
	}
	detected, err := application.detectAgents(ctx, invocation.ProjectDirectory)
	if err != nil {
		return invocation, err
	}
	if len(detected) == 0 {
		return invocation, &cli.Error{
			ExitCode: cli.ExitUsage,
			Code:     "no_agent_selected",
			Message:  "--agent all found no supported agent in this project or installed on this machine; rerun with --agent claude-code, --agent codex, --agent cursor, --agent antigravity, or --agent grok",
		}
	}
	if invocation.Command == cli.CommandInit || invocation.Command == cli.CommandInstall {
		if compatible, withheld := setup.CompatibleDefault(detected); len(withheld) != 0 {
			return invocation, &cli.Error{
				ExitCode: cli.ExitUsage,
				Code:     "usage",
				Message: fmt.Sprintf("--agent all would select %s, but %s; nothing was written. Name the agents instead, for example %s",
					strings.Join(detected, ", "), withheldReason(withheld[0]), agentFlags(compatible)),
			}
		}
	}
	invocation.Agents = detected
	return invocation, nil
}

// withheldReason explains why setup keeps agent out of a selection that holds
// claude-code or cursor. It is the one statement of the rule operators read.
func withheldReason(agent string) string {
	return agent + " also loads the hook and skill files ACR realizes for claude-code and cursor, and realization refuses that combination once a package ships a hook"
}

func withheldNotice(agent string, selected []string) cli.Notice {
	return cli.Notice{
		Code: "detected_agent_not_selected",
		Message: fmt.Sprintf("%s was detected but left out of the default selection: %s. To select it anyway, run 'acr init %s'.",
			agent, withheldReason(agent), agentFlags(setup.Union(selected, []string{agent}))),
	}
}

// agentFlags renders agents as the repeated --agent flags that select them.
func agentFlags(agents []string) string {
	return "--agent " + strings.Join(agents, " --agent ")
}

// unselectedNotices names the agents installed on this machine that
// agents.yaml does not select, with the command that adds them. An agent that
// setup.Conflicts with the stored selection is not offered. The stored
// selection is read after the command succeeded, so a read that fails here is
// a concurrent edit; the advisory is dropped instead of failing a command
// that already did its work.
func (application *Application) unselectedNotices(projectDirectory string) []cli.Notice {
	stored, err := setup.Stored(projectDirectory)
	if err != nil || len(stored.Agents) == 0 {
		return nil
	}
	var addable []string
	for _, agent := range setup.Installed(application.host) {
		if !contains(stored.Agents, agent) && !setup.Conflicts(agent, stored.Agents) {
			addable = append(addable, agent)
		}
	}
	// CompatibleDefault settles conflicts among the addable agents only. The
	// suggested command repeats every stored agent, because --agent replaces
	// the selection and a stored grok beside claude-code must not be dropped.
	compatible, _ := setup.CompatibleDefault(setup.Union(stored.Agents, addable))
	var missing []string
	for _, agent := range compatible {
		if !contains(stored.Agents, agent) {
			missing = append(missing, agent)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	wanted := setup.Union(stored.Agents, missing)
	notice := cli.Notice{
		Code: "installed_agent_not_selected",
		Message: fmt.Sprintf("installed on this machine but not selected in %s: %s; nothing is realized for an agent the project does not select. To add, run 'acr init %s' and then 'acr realize'.",
			dependency.ProjectFilename, strings.Join(missing, ", "), agentFlags(wanted)),
	}
	return []cli.Notice{notice}
}

// chooseFreshness resolves the session-start policy. An explicit --freshness
// wins, then the stored value, and only an unconfigured project is asked;
// pressing Enter accepts the preselected outdated.
//
// A cancelled answer is not that default. Only an operator who answered the
// question chose outdated, so end of input refuses instead of writing a policy
// nobody selected.
func (application *Application) chooseFreshness(ctx context.Context, invocation cli.Invocation, stored setup.Selection) (freshness.Policy, error) {
	policy, _ := freshness.Resolve(stored.Freshness, string(invocation.Freshness), invocation.FreshnessExplicit)
	if invocation.FreshnessExplicit || stored.Freshness != "" || !application.interactive(invocation) {
		return policy, nil
	}
	answer, err := application.prompter.Ask(ctx, freshnessQuestion())
	if err != nil {
		return "", err
	}
	if answer.Cancelled || len(answer.Values) != 1 {
		return "", cancelledSetup()
	}
	return freshness.Policy(answer.Values[0]), nil
}

// detectProject runs every adapter's detection over a root-confined snapshot.
func detectProject(ctx context.Context, projectDirectory string) (detected []string, err error) {
	snapshot, err := adapter.NewRootSnapshot(projectDirectory)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, snapshot.Close()) }()
	return setup.Detect(ctx, snapshot)
}

func agentQuestion(detected, preselected, withheld []string) Question {
	question := Question{
		ID:     "agents",
		Prompt: "Which agents should this project realize context for?",
		Kind:   QuestionMultipleChoice,
	}
	for _, agentID := range setup.SupportedAgents() {
		label := agentID
		switch {
		case contains(withheld, agentID):
			label += " (detected, not pre-selected beside claude-code or cursor)"
		case contains(detected, agentID):
			label += " (detected)"
		}
		question.Options = append(question.Options, Option{Value: agentID, Label: label, Selected: contains(preselected, agentID)})
	}
	return question
}

func freshnessQuestion() Question {
	return Question{
		ID:     "freshness",
		Prompt: "What should ACR do at session start?",
		Kind:   QuestionSingleChoice,
		Options: []Option{
			{Value: string(cli.FreshnessOutdated), Label: "outdated — report newer stable releases", Selected: true},
			{Value: string(cli.FreshnessInstall), Label: "install — reconcile latest dependencies and realize them"},
			{Value: string(cli.FreshnessNone), Label: "none — install no session-start hook"},
		},
	}
}

// supportedAgents validates and canonicalizes one selection.
func supportedAgents(values []string) ([]string, error) {
	agents := make([]string, 0, len(values))
	for _, value := range values {
		if !contains(setup.SupportedAgents(), value) {
			return nil, &cli.Error{
				ExitCode: cli.ExitUsage,
				Code:     "usage",
				Message:  fmt.Sprintf("unsupported agent %q; pass --agent with claude-code, codex, cursor, antigravity, or grok", value),
			}
		}
		if !contains(agents, value) {
			agents = append(agents, value)
		}
	}
	sort.Strings(agents)
	return refuseEmptySelection(agents)
}

// cancelledSetup refuses a setup question the operator declined or a stream
// that ended before the answer arrived. Nothing is written, and the refusal
// names the flags that answer the same questions without a terminal.
func cancelledSetup() error {
	return &cli.Error{
		ExitCode: cli.ExitUsage,
		Code:     "setup_cancelled",
		Message: "setup cancelled; nothing was written to " + dependency.ProjectFilename +
			"; rerun 'acr init' and answer the questions, or pass --agent claude-code, --agent codex, --agent cursor, --agent antigravity, or --agent grok with --freshness outdated, --freshness install, or --freshness none",
	}
}

// refuseEmptySelection rejects a selection of nothing in every mode: an
// agents.yaml that selects no adapter cannot realize anything.
func refuseEmptySelection(agents []string) ([]string, error) {
	if len(agents) == 0 {
		return nil, &cli.Error{
			ExitCode: cli.ExitUsage,
			Code:     "no_agent_selected",
			Message: "no agent adapter selected, and an " + dependency.ProjectFilename +
				" that selects none cannot realize anything; rerun with --agent claude-code, --agent codex, --agent cursor, --agent antigravity, or --agent grok",
		}
	}
	return agents, nil
}

func setupError(err error) error {
	var commandErr *cli.Error
	if errors.As(err, &commandErr) {
		return err
	}
	if transaction := dependency.StateTransactionCLIError(err); transaction != nil {
		return transaction
	}
	return &cli.Error{ExitCode: cli.ExitOperational, Code: "setup_failed", Message: err.Error(), Cause: err}
}

func initMessage(result setup.Result, dryRun bool) string {
	selection := strings.Join(result.Agents, ", ")
	if result.TrackRealized {
		if dryRun && result.Changed {
			return fmt.Sprintf("Would select %s with freshness %s and tracked realization in %s; rerun without --dry-run to write it.", selection, result.Freshness, dependency.ProjectFilename)
		}
		return fmt.Sprintf("%s selects %s with freshness %s and tracked realization; run 'acr install SOURCE' to add a package, then run 'acr realize'.", dependency.ProjectFilename, selection, result.Freshness)
	}
	switch {
	case !result.Changed:
		return fmt.Sprintf("%s already selects %s with freshness %s; run 'acr install SOURCE' to add a package.",
			dependency.ProjectFilename, selection, result.Freshness)
	case dryRun:
		return fmt.Sprintf("Would select %s with freshness %s in %s; rerun without --dry-run to write it.",
			selection, result.Freshness, dependency.ProjectFilename)
	default:
		return fmt.Sprintf("Selected %s with freshness %s in %s; run 'acr install SOURCE' to add a package.",
			selection, result.Freshness, dependency.ProjectFilename)
	}
}
