package setupapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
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
	result, err := setup.Initialize(ctx, invocation.ProjectDirectory, selection, invocation.DryRun, application.check)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	response := cli.Result{Message: initMessage(ctx, result, invocation.DryRun), Value: result}
	if result.InstructionNotice != "" {
		response.Notices = []cli.Notice{{Code: "instruction_migration_skipped", Message: result.InstructionNotice}}
	}
	if result.SharedEnabled {
		response.Notices = append(response.Notices, dependency.SharedSkillsNotice(invocation.DryRun))
	}
	return response, nil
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
// A project with no agents.yaml pre-selects every agent its tree shows, as it
// always has, and every agent installed on the machine except one
// setup.Compatible withholds because realization would refuse it beside them.
// A layout refusal among project agents also needs a compatible default.
// A withheld agent the answer still omits is reported by name, also when
// nothing else is left to select.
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
	project, installed, err := application.detectAgents(ctx, invocation.ProjectDirectory)
	if err != nil {
		return nil, err
	}
	layout := projectLayout(ctx, invocation.ProjectDirectory, stored.SharedSkills, stored.Track || invocation.Track)
	preselected, withheld := stored.Agents, []setup.Withheld(nil)
	if !configured {
		preselected, withheld = setup.CompatibleDefaults(project, installed, layout)
	}
	selected := preselected
	if interactive {
		answer, err := application.prompter.Ask(ctx, agentQuestion(setup.Union(project, installed), preselected, withheld))
		if err != nil {
			return nil, err
		}
		if answer.Cancelled {
			return nil, cancelledSetup()
		}
		selected = answer.Values
	}
	agents, err := supportedAgents(selected)
	for _, held := range withheld {
		if !contains(selected, held.Agent) {
			cli.ReportNotice(ctx, withheldNotice(held, agents, layout))
		}
	}
	return agents, err
}

// detectAgents reports the agents the project tree shows evidence of and the
// agents installed on the machine. Only the project half can fail.
func (application *Application) detectAgents(ctx context.Context, projectDirectory string) (project, installed []string, err error) {
	project, err = application.detect(ctx, projectDirectory)
	if err != nil {
		return nil, nil, err
	}
	return project, setup.Installed(application.host), nil
}

// expandAllAgents replaces --agent all with every detected agent. The parser
// has already refused all beside a name.
//
// init and install run before packages are resolved, so they refuse a
// detected set that conflicts as a whole in the stored layout, rather than
// write a selection the first package breaks. Unlike the implicit default,
// all asks for the set by name, so a conflict the project tree already shows
// refuses it too. realize and check know the packages, so their own refusals
// decide.
//
// install reads --agent only on the first install of a SOURCE into a project
// with no agents.yaml. Anywhere else all is dropped unexpanded, like the
// agent names install ignores there, so detection cannot fail an install
// whose selection it could not change.
func (application *Application) expandAllAgents(ctx context.Context, invocation cli.Invocation) (cli.Invocation, error) {
	if len(invocation.Agents) != 1 || invocation.Agents[0] != cli.AllAgents {
		return invocation, nil
	}
	if invocation.Command == cli.CommandInstall {
		configured, err := setup.Configured(invocation.ProjectDirectory)
		if err != nil {
			return invocation, err
		}
		if configured || invocation.Source == "" && invocation.LocalPath == "" {
			invocation.Agents = nil
			return invocation, nil
		}
	}
	project, installed, err := application.detectAgents(ctx, invocation.ProjectDirectory)
	if err != nil {
		return invocation, err
	}
	detected := setup.Union(project, installed)
	if len(detected) == 0 {
		return invocation, cli.Error{ExitCode: cli.ExitUsage, Code: "no_agent_selected"}.WithMessage("--agent all found no supported agent in this project or installed on this machine\nrerun with --agent claude-code, --agent codex, --agent cursor, --agent antigravity, --agent grok, or --agent copilot")
	}
	if invocation.Command == cli.CommandInit || invocation.Command == cli.CommandInstall {
		stored, err := setup.Stored(invocation.ProjectDirectory)
		if err != nil {
			return invocation, err
		}
		layout := projectLayout(ctx, invocation.ProjectDirectory, stored.SharedSkills, stored.Track || invocation.Track)
		if contains(detected, "antigravity") {
			layout.SharedSkills = true
		}
		conflicts := slices.DeleteFunc(layout.Conflicts(detected), func(c adapter.SelectionConflict) bool { return c.Kind == adapter.ConflictAntigravityRules })
		if len(conflicts) != 0 {
			example := ""
			if compatible, _ := setup.Compatible(project, installed, layout); len(compatible) != 0 && len(layout.Conflicts(compatible)) == 0 {
				example = ", for example " + agentFlags(compatible)
			}
			selection := strings.Join(detected, ", ")
			reason := explain(conflicts[0]).reason
			return invocation, &cli.Error{
				ExitCode: cli.ExitUsage,
				Code:     "usage",
				Message: fmt.Sprintf("--agent all would select %s, but %s; nothing was written. Name the agents instead%s",
					selection, reason, example),
				TextMessage: diagnostic.Textf("--agent all would select %s\n%s\nnothing was written\nName the agents instead%s",
					selection, reason, example),
			}
		}
	}
	invocation.Agents = detected
	return invocation, nil
}

// projectLayout is the layout setup judges a selection against: the stored
// sharedSkills setting and the project's own instruction files. A project
// whose instruction files realization cannot plan shows no conflict here;
// realization reports that failure itself, and setup must still be able to
// select agents for it.
func projectLayout(ctx context.Context, projectDirectory string, sharedSkills, track bool) setup.Layout {
	return setup.Layout{SharedSkills: sharedSkills, RuleHosts: func(agents []string) []adapter.SelectionConflict {
		root, err := os.OpenRoot(projectDirectory)
		if err != nil {
			return nil
		}
		defer root.Close()
		var source []byte
		if !track {
			source, err = adapter.ProjectInstructionSource(ctx, root)
			if err != nil {
				return nil
			}
		}
		conflicts, err := adapter.RuleHostConflicts(adapter.SnapshotFromRoot(root), agents, preserve.NewCompiler(), source)
		if err != nil {
			return nil
		}
		return conflicts
	}}
}

// explanation is how setup words one realization refusal: the reason an agent
// is withheld, the short form of it for a prompt label, and what the operator
// must do besides selecting the agent.
type explanation struct {
	reason, label, fix string
}

// explain is the one statement of each refusal operators read. The rules
// themselves are adapter.Selection's; nothing here decides a conflict.
func explain(conflict adapter.SelectionConflict) explanation {
	switch conflict.Kind {
	case adapter.ConflictAntigravitySkills, adapter.ConflictAntigravityRules, adapter.ConflictAntigravityRuleHost:
		found := explanation{
			reason: "antigravity loads package skills only with 'sharedSkills: true' in " + dependency.ProjectFilename +
				" and package rules only from a root AGENTS.md that codex or claude-code realizes, without cursor",
			label: "needs sharedSkills and a root AGENTS.md from codex or claude-code",
			fix:   " once codex or claude-code realizes package rules into root AGENTS.md",
		}
		if conflict.Kind == adapter.ConflictAntigravitySkills {
			found.fix = " (ACR enables shared skills when a plugin needs them)"
		}
		return found
	case adapter.ConflictAntigravityRuleContent:
		return explanation{
			reason: "root AGENTS.md already exceeds Antigravity's 24,000-byte rule limit or contains an inline include whose expanded size cannot be verified",
			label:  "root AGENTS.md exceeds or cannot verify Antigravity's rule limit",
		}
	case adapter.ConflictCursorRules:
		return explanation{
			reason: "cursor would load package rules twice beside antigravity, from AGENTS.md and .cursor/rules, and realization refuses that once a package ships a rule",
			label:  "would load package rules twice beside antigravity",
		}
	case adapter.ConflictCopilotRuleHost:
		return explanation{reason: "this project's instruction files put package rules where copilot would miss them or see them twice", label: "does not load this project's package rule file exactly once"}
	case adapter.ConflictCopilotSkillTrees:
		return explanation{reason: "copilot would discover both .claude/skills and .agents/skills", label: "copilot sees two package skill trees"}
	case adapter.ConflictGrokRuleHost:
		return explanation{
			reason: "grok loads root AGENTS.md, CLAUDE.md and .claude/CLAUDE.md but not AGENTS.override.md or a file they import, this project's instruction files put package rules where grok would miss them or see them twice, and realization refuses that once a package ships a rule",
			label:  "does not load this project's package rule file exactly once",
		}
	default:
		return explanation{
			reason: "grok also loads the hook and skill files ACR realizes for claude-code and cursor, and realization refuses that combination once a package ships a hook",
			label:  "grok conflicts with claude-code and cursor",
		}
	}
}

// withheldNotice names the command that selects a withheld agent: the agent
// with every selected agent realization accepts beside it, in the layout the
// notice asks for. --agent replaces the selection, so the notice says which
// agents the command leaves out. The command must run in the project it
// changes, which --project may have named from elsewhere.
//
// The command is printed only when that whole selection has no conflict left
// in that layout. Otherwise the notice gives the remaining refusal instead of
// a command realization would still refuse.
func withheldNotice(held setup.Withheld, selected []string, layout setup.Layout) cli.Notice {
	found := explain(held.Conflict)
	if held.Conflict.Kind == adapter.ConflictAntigravitySkills {
		layout.SharedSkills = true
	}
	wanted, dropped := setup.Compatible([]string{held.Agent}, selected, layout)
	message := fmt.Sprintf("%s was detected but left out of the default selection: %s.", held.Agent, found.reason)
	if remaining := layout.Conflicts(wanted); len(remaining) != 0 {
		return cli.Notice{Code: "detected_agent_not_selected", Message: message + " No 'acr init --agent' command is suggested, because " + refusedSelection(remaining, found.reason)}
	}
	remedy := fmt.Sprintf(" To select it, run 'acr init %s' in the project directory", agentFlags(wanted))
	if len(dropped) != 0 {
		names := make([]string, len(dropped))
		for index, other := range dropped {
			names[index] = other.Agent
		}
		remedy += ", which leaves out " + strings.Join(names, " and ")
	}
	return cli.Notice{Code: "detected_agent_not_selected", Message: message + remedy + found.fix + "."}
}

// refusedSelection ends the sentence of a notice that prints no acr init
// command because the whole selection it would name still has conflicts.
// given is a reason the notice already printed, which is not repeated.
func refusedSelection(conflicts []adapter.SelectionConflict, given string) string {
	const refused = "realization would refuse that selection in this project layout"
	if reason := explain(conflicts[0]).reason; reason != given {
		return refused + ": " + reason + "."
	}
	return refused + "."
}

// agentFlags renders agents as the repeated --agent flags that select them.
func agentFlags(agents []string) string {
	return "--agent " + strings.Join(agents, " --agent ")
}

// unselectedOffer is what the stored selection lacks among the agents
// installed on this machine, and how to add it.
type unselectedOffer struct {
	stored   setup.Selection
	omitted  []string
	missing  []string
	proposed []string
	withheld []setup.Withheld
	// conflicts is why the proposed selection cannot be written. It is empty
	// when the command is safe to print or run.
	conflicts []adapter.SelectionConflict
}

// unselectedFor reads agents.yaml and names every agent installed on this
// machine that it does not select. The agents realization accepts beside the
// stored selection are missing; the rest are withheld with the reason. An
// agents.yaml that selects nothing omits every installed agent, so only a
// project without the file stays silent. A read that fails is dropped: the
// advisory must not fail a command.
func (application *Application) unselectedFor(projectDirectory string) (unselectedOffer, bool) {
	configured, err := setup.Configured(projectDirectory)
	if err != nil || !configured {
		return unselectedOffer{}, false
	}
	stored, err := setup.Stored(projectDirectory)
	if err != nil {
		return unselectedOffer{}, false
	}
	return application.unselectedFrom(projectDirectory, stored)
}

// unselectedFrom judges an already-read stored selection.
func (application *Application) unselectedFrom(projectDirectory string, stored setup.Selection) (unselectedOffer, bool) {
	var omitted []string
	for _, agent := range setup.Installed(application.host) {
		if !contains(stored.Agents, agent) {
			omitted = append(omitted, agent)
		}
	}
	if len(omitted) == 0 {
		return unselectedOffer{}, false
	}
	omitted = setup.Union(omitted)
	// The stored selection is kept whole: the suggested command repeats every
	// stored agent, because --agent replaces the selection and must not drop
	// one. Compatible judges only the additions.
	layout := projectLayout(context.Background(), projectDirectory, stored.SharedSkills, stored.Track)
	compatible, withheld := setup.Compatible(stored.Agents, omitted, layout)
	var missing []string
	for _, agent := range omitted {
		if contains(compatible, agent) {
			missing = append(missing, agent)
		}
	}
	proposed := setup.Union(stored.Agents, missing)
	return unselectedOffer{stored: stored, omitted: omitted, missing: missing, proposed: proposed, withheld: withheld, conflicts: layout.Conflicts(proposed)}, true
}

// unselectedNotices renders the offer as the installed_agent_not_selected
// notice.
func (application *Application) unselectedNotices(projectDirectory string, output cli.OutputFormat) []cli.Notice {
	offer, ok := application.unselectedFor(projectDirectory)
	if !ok {
		return nil
	}
	omitted, missing, proposed, withheld := offer.omitted, offer.missing, offer.proposed, offer.withheld
	if output != cli.OutputJSON {
		lines := []string{"Unselected in agents.yaml:", strings.Join(omitted, ", ")}
		if len(missing) != 0 {
			if remaining := offer.conflicts; len(remaining) != 0 {
				for _, conflict := range remaining {
					lines = append(lines, "Cannot add "+strings.Join(missing, ", ")+": "+explain(conflict).label+".")
				}
			} else {
				lines = append(lines, "To add "+strings.Join(missing, ", ")+", run in the project directory:", "acr init "+agentFlags(proposed), "acr realize")
			}
		}
		for _, entry := range withheld {
			lines = append(lines, entry.Agent+": "+explain(entry.Conflict).label+".")
		}
		return []cli.Notice{{Code: "installed_agent_not_selected", Message: strings.Join(lines, "\n")}}
	}
	held := map[string][]string{}
	var reasons []string
	for _, entry := range withheld {
		reason := explain(entry.Conflict).reason
		if held[reason] == nil {
			reasons = append(reasons, reason)
		}
		held[reason] = append(held[reason], entry.Agent)
	}
	message := fmt.Sprintf("installed on this machine but not selected in %s: %s; 'acr realize' and 'acr check' cover only the selected agents unless --agent names others.",
		dependency.ProjectFilename, strings.Join(omitted, ", "))
	// The command is printed only when the whole selection it names has no
	// conflict; one the stored selection or the project's instruction files
	// already cause would make realization refuse the command's result too.
	if remaining := offer.conflicts; len(missing) != 0 && len(remaining) != 0 {
		message += fmt.Sprintf(" No 'acr init --agent' command is suggested to add %s, because ", strings.Join(missing, ", ")) + refusedSelection(remaining, "")
	} else if len(missing) != 0 {
		message += fmt.Sprintf(" To add %s, run 'acr init %s' and then 'acr realize' in the project directory.", strings.Join(missing, ", "), agentFlags(proposed))
	}
	for _, reason := range reasons {
		message += fmt.Sprintf(" Not offered: %s, because %s.", strings.Join(held[reason], ", "), reason)
	}
	if len(reasons) != 0 {
		message += " To select one anyway, name the whole selection with 'acr init --agent' in the project directory."
	}
	return []cli.Notice{{Code: "installed_agent_not_selected", Message: message}}
}

// chooseFreshness resolves the session-start policy. An explicit --freshness
// wins, then the stored value, and only an unconfigured project is asked;
// pressing Enter accepts the preselected install.
//
// A cancelled answer is not that default. Only an operator who answered the
// question chose install, so end of input refuses instead of writing a policy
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

func agentQuestion(detected, preselected []string, withheld []setup.Withheld) Question {
	question := Question{
		ID:     "agents",
		Prompt: "Which agents should this project realize context for?",
		Kind:   QuestionMultipleChoice,
	}
	for _, agentID := range setup.SupportedAgents() {
		label := agentID
		held := slices.IndexFunc(withheld, func(entry setup.Withheld) bool { return entry.Agent == agentID })
		switch {
		case held >= 0:
			label += " (detected, not pre-selected: " + explain(withheld[held].Conflict).label + ")"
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
			{Value: string(cli.FreshnessInstall), Label: "install — reconcile latest dependencies and realize them", Selected: true},
			{Value: string(cli.FreshnessOutdated), Label: "outdated — report newer stable releases"},
			{Value: string(cli.FreshnessNone), Label: "none — install no session-start hook"},
		},
	}
}

// supportedAgents validates and canonicalizes one selection.
func supportedAgents(values []string) ([]string, error) {
	agents := make([]string, 0, len(values))
	for _, value := range values {
		if !contains(setup.SupportedAgents(), value) {
			return nil, cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("unsupported agent %q\npass --agent with claude-code, codex, cursor, antigravity, grok, or copilot", value)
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
	return cli.Error{ExitCode: cli.ExitUsage, Code: "setup_cancelled"}.WithMessage("setup cancelled\nnothing was written to " + dependency.ProjectFilename +
		"\nrerun 'acr init' and answer the questions, or pass --agent claude-code, --agent codex, --agent cursor, --agent antigravity, --agent grok, or --agent copilot with --freshness outdated, --freshness install, or --freshness none")
}

// refuseEmptySelection rejects a selection of nothing in every mode: an
// agents.yaml that selects no adapter cannot realize anything.
func refuseEmptySelection(agents []string) ([]string, error) {
	if len(agents) == 0 {
		return nil, cli.Error{ExitCode: cli.ExitUsage, Code: "no_agent_selected"}.WithMessage("no agent adapter selected, and an " + dependency.ProjectFilename +
			" that selects none cannot realize anything\nrerun with --agent claude-code, --agent codex, --agent cursor, --agent antigravity, --agent grok, or --agent copilot")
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

func initMessage(ctx context.Context, result setup.Result, dryRun bool) string {
	if len(result.InstructionHosts) != 0 {
		return instructionMigrationMessage(result, dryRun)
	}
	selection := strings.Join(result.Agents, ", ")
	followup := "To add a package, run " + cli.RecoveryCommand(ctx, cli.CommandInstall, nil) + " SOURCE"
	if result.HasLockedPackages {
		followup = "To load the locked plugins, run " + cli.RecoveryCommand(ctx, cli.CommandRealize, nil)
	}
	if len(result.Agents) > 1 {
		verb := "Selected agents"
		if dryRun && result.Changed {
			verb = "Would select agents"
			followup = "Rerun without --dry-run to write it."
		} else if !result.Changed {
			verb = "Already selected agents"
		}
		tracking := ""
		if result.TrackRealized {
			tracking = " and tracked realization"
		}
		return fmt.Sprintf("%s in %s with freshness %s%s:\n%s\n%s", verb, dependency.ProjectFilename, result.Freshness, tracking, selection, followup)
	}
	if result.TrackRealized {
		if dryRun && result.Changed {
			return fmt.Sprintf("Would select %s with freshness %s and tracked realization in %s.\nRerun without --dry-run to write it.", selection, result.Freshness, dependency.ProjectFilename)
		}
		return fmt.Sprintf("%s selects %s with freshness %s and tracked realization.\n%s", dependency.ProjectFilename, selection, result.Freshness, followup)
	}
	switch {
	case !result.Changed:
		return fmt.Sprintf("%s already selects %s with freshness %s.\n%s",
			dependency.ProjectFilename, selection, result.Freshness, followup)
	case dryRun:
		return fmt.Sprintf("Would select %s with freshness %s in %s.\nRerun without --dry-run to write it.",
			selection, result.Freshness, dependency.ProjectFilename)
	default:
		return fmt.Sprintf("Selected %s with freshness %s in %s.\n%s",
			selection, result.Freshness, dependency.ProjectFilename, followup)
	}
}

func instructionMigrationMessage(result setup.Result, dryRun bool) string {
	action := "Copied project instructions into AGENTS.source.md."
	if dryRun {
		action = "Would copy project instructions into AGENTS.source.md.\nRerun without --dry-run before following these steps."
	}
	hosts := strings.Join(result.InstructionHosts, " ")
	stage := "git add -- agents.yaml AGENTS.source.md .agents/.gitignore"
	lock := "If .agents/registry.lock is tracked, run: git rm --cached -- .agents/registry.lock\n"
	if result.Freshness != string(freshness.PolicyInstall) {
		stage += " .agents/registry.lock"
		lock = ""
	}
	return fmt.Sprintf("%s\nIn the project directory, review the source and hosts, then run:\n"+
		"  git rm --cached -- %s\n  rm -f -- %s\n  acr install\n"+
		"If a root ignore rule hides these files, update and stage the ignore file.\nSee docs/preservation.md#migrate-project-instructions-to-a-tracked-source.\n"+
		"%s  %s\nReview the staged changes, then run:\n  git commit",
		action, hosts, hosts, lock, stage)
}
