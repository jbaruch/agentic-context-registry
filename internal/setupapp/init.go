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
	"github.com/jbaruch/agentic-context-registry/internal/realize"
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
	detected, err := application.detect(ctx, invocation.ProjectDirectory)
	if err != nil {
		return nil, err
	}
	preselected := detected
	if configured {
		preselected = stored.Agents
	}
	if !interactive {
		return refuseEmptySelection(preselected)
	}
	answer, err := application.prompter.Ask(ctx, agentQuestion(detected, preselected))
	if err != nil {
		return nil, err
	}
	if answer.Cancelled {
		return nil, cancelledSetup()
	}
	return supportedAgents(answer.Values)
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

func agentQuestion(detected, preselected []string) Question {
	question := Question{
		ID:     "agents",
		Prompt: "Which agents should this project realize context for?",
		Kind:   QuestionMultipleChoice,
	}
	for _, agentID := range setup.SupportedAgents() {
		label := agentID
		if contains(detected, agentID) {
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
	var recovery *realize.RecoveryConflictError
	var unsupported *realize.UnsupportedJournalVersionError
	var busy *realize.TransactionBusyError
	var unavailable *realize.TransactionLockUnavailableError
	code := "setup_failed"
	switch {
	case errors.As(err, &recovery):
		code = cli.CodeRecoveryConflict
	case errors.As(err, &unsupported):
		code = cli.CodeUnsupportedJournalVersion
	case errors.As(err, &busy):
		code = cli.CodeTransactionBusy
	case errors.As(err, &unavailable):
		code = cli.CodeTransactionLockUnavailable
	}
	return &cli.Error{ExitCode: cli.ExitOperational, Code: code, Message: err.Error(), Cause: err}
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
