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
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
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
	selection, err := application.chooseSetup(ctx, invocation, configured, nil, nil)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	result, err := setup.Initialize(ctx, invocation.ProjectDirectory, selection, invocation.DryRun, application.check)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	response := cli.Result{Message: initMessage(ctx, result, invocation.DryRun, invocation.ProjectDirectory), Value: result}
	if result.InstructionNotice != "" {
		response.Notices = []cli.Notice{{Code: "instruction_migration_skipped", Message: result.InstructionNotice}}
	}
	if result.SharingNotice.Code != "" {
		response.Notices = append(response.Notices, result.SharingNotice)
	}
	return response, nil
}

// chooseSetup answers the setup questions without writing the selection.
func (application *Application) chooseSetup(ctx context.Context, invocation cli.Invocation, configured bool, contents *cli.PackageContents, pkg *dependency.SetupPackage) (setup.Selection, error) {
	stored, err := setup.Stored(invocation.ProjectDirectory)
	if err != nil {
		return setup.Selection{}, err
	}
	stored.Track = stored.Track || invocation.Track
	layout := projectLayout(ctx, invocation.ProjectDirectory, stored, contents, pkg)
	agents, err := application.chooseAgents(ctx, invocation, stored, layout, configured)
	if err != nil {
		return setup.Selection{}, err
	}
	policy, err := application.chooseFreshness(ctx, invocation, stored)
	if err != nil {
		return setup.Selection{}, err
	}
	return setup.Selection{Agents: agents, Freshness: string(policy), Track: invocation.Track}, nil
}

func (application *Application) chooseAgents(ctx context.Context, invocation cli.Invocation, stored setup.Selection, layout setup.Layout, configured bool) ([]string, error) {
	interactive := application.interactive(invocation)
	selected := invocation.Agents
	preselected := stored.Agents
	var detected []string
	var withheld []setup.Withheld
	if len(selected) != 0 {
		if layout.Contents == nil {
			return supportedAgents(selected)
		}
	} else if configured && !interactive {
		return refuseEmptySelection(stored.Agents)
	} else {
		project, installed, err := application.detectAgents(ctx, invocation.ProjectDirectory)
		if err != nil {
			return nil, err
		}
		detected = setup.Union(project, installed)
		if !configured {
			preselected, withheld = setup.CompatibleDefaults(project, installed, layout)
		}
		if !interactive {
			selected = preselected
		}
	}

	if !interactive && len(selected) == 0 && len(withheld) > 0 && layout.Contents != nil {
		return nil, incompatibleInstall(invocation, explain(withheld[0].Conflict).reason, []string{"codex"}, layout)
	}
	question := agentQuestion(detected, preselected, withheld)
	for {
		if interactive && len(selected) == 0 {
			answer, err := application.prompter.Ask(ctx, question)
			if err != nil {
				return nil, err
			}
			if answer.Cancelled {
				return nil, cancelledSetup(invocation.ProjectDirectory)
			}
			selected = answer.Values
		}
		agents, err := supportedAgents(selected)
		if layout.Contents != nil && err == nil {
			conflicts := layout.Conflicts(agents)
			if !invocation.LockOnly {
				// Capability preflight can offer a verified script delivery agent.
				conflicts = slices.DeleteFunc(conflicts, func(c adapter.SelectionConflict) bool {
					return c.Kind == adapter.ConflictPackageScripts && slices.Contains(c.Agents, "antigravity")
				})
			}
			if len(conflicts) > 0 {
				reason := explain(conflicts[0]).reason
				if len(preselected) == 0 {
					preselected, withheld = setup.Compatible(nil, agents, layout)
				}
				if len(preselected) == 0 {
					// Codex supports every package artifact on its own.
					preselected = []string{"codex"}
				}
				if !interactive {
					return nil, incompatibleInstall(invocation, reason, preselected, layout)
				}
				question = agentQuestion(detected, preselected, withheld)
				question.Prompt = reason + ".\n" + question.Prompt
				selected = nil
				continue
			}
		}
		for _, held := range withheld {
			// The selection prompt already displayed the rule limit.
			if interactive && layout.Contents != nil && held.Conflict.Kind == adapter.ConflictAntigravityRuleContent {
				continue
			}
			if !contains(selected, held.Agent) {
				cli.ReportNotice(ctx, withheldNotice(held, agents, layout, invocation.ProjectDirectory))
			}
		}
		return agents, err
	}
}

// incompatibleInstall keeps the source, project and install options in a retry.
func incompatibleInstall(invocation cli.Invocation, reason string, agents []string, layout setup.Layout) error {
	if len(agents) == 0 || len(layout.Conflicts(agents)) != 0 {
		return cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("%s. Nothing was written.", reason)
	}
	source := invocation.Source
	if invocation.LocalPath != "" {
		source = "file:" + invocation.LocalPath
	} else if invocation.RequestedVersion != "" && invocation.RequestedVersion != "latest" {
		source += "@" + invocation.RequestedVersion
	}
	args := []string{source}
	if invocation.FreshnessExplicit {
		args = append(args, "--freshness", string(invocation.Freshness))
	}
	if invocation.Track {
		args = append(args, "--track")
	}
	if invocation.LockOnly {
		args = append(args, "--lock-only")
	}
	if invocation.DryRun {
		args = append(args, "--dry-run")
	}
	if invocation.IfMissing {
		args = append(args, "--if-missing")
	}
	if invocation.Downgrade != cli.DowngradeUnset {
		args = append(args, "--"+string(invocation.Downgrade))
	}
	if invocation.Output == cli.OutputJSON {
		args = append(args, "--json")
	}
	args = append(args, "--non-interactive")

	return cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("%s. Nothing was written. Retry with %s", reason, cli.AgentProjectCommand(invocation.ProjectDirectory, agents, "install", args...))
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
// init checks the project layout. First install checks the expanded set
// after verifying the package, just like an explicitly named set.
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
	if invocation.Command == cli.CommandInit {
		stored, err := setup.Stored(invocation.ProjectDirectory)
		if err != nil {
			return invocation, err
		}
		stored.Track = stored.Track || invocation.Track
		layout := projectLayout(ctx, invocation.ProjectDirectory, stored, nil, nil)
		if conflicts := layout.Conflicts(detected); len(conflicts) != 0 {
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

// projectLayout is the layout setup judges a selection against: the verified
// package contents and the project’s instruction files.
func projectLayout(ctx context.Context, projectDirectory string, stored setup.Selection, contents *cli.PackageContents, pkg *dependency.SetupPackage) setup.Layout {
	return setup.Layout{Contents: contents, ProjectConflicts: func(agents []string) []adapter.SelectionConflict {
		if contents != nil && contents.Skills {
			layout, _ := realizeapp.ProjectSkillLayout(ctx, agents, stored.SharedSkills, true)
			if conflicts := layout.DuplicateSkills(); len(conflicts) > 0 {
				return conflicts
			}
		}
		root, err := os.OpenRoot(projectDirectory)
		if err != nil {
			return nil
		}
		defer root.Close()
		var source []byte
		if !stored.Track {
			source, err = adapter.ProjectInstructionSource(ctx, root)
			if err != nil {
				return nil
			}
		}
		if contents != nil && !contents.Rules && len(source) == 0 {
			return nil
		}
		snapshot := adapter.SnapshotFromRoot(root)
		var preview func() ([]byte, error)
		if pkg != nil && (pkg.Root != "" || len(source) != 0) {
			preview = func() ([]byte, error) {
				return realizeapp.FirstInstallRuleRoot(ctx, snapshot, adapter.Selection{Agents: agents, SharedSkills: stored.SharedSkills}, source, *pkg)
			}
		}
		conflicts, err := adapter.RuleHostConflicts(snapshot, agents, preserve.NewCompiler(), source, preview)
		if err != nil && len(agents) > 0 {
			return []adapter.SelectionConflict{{Kind: adapter.ConflictRootRuleHost, Agents: agents, Detail: err.Error()}}
		}
		return conflicts
	}}
}

// explanation is how setup words one realization refusal: the reason an agent
// is withheld and the short form for the prompt label.
type explanation struct {
	reason, label string
}

// explain is the one statement of each refusal operators read. The rules
// themselves are adapter.Selection's; nothing here decides a conflict.
func explain(conflict adapter.SelectionConflict) explanation {
	switch conflict.Kind {
	case adapter.ConflictAntigravityRuleContent:
		if conflict.Detail != "" {
			return explanation{reason: conflict.Detail, label: conflict.Detail}
		}
		return explanation{
			reason: "proposed AGENTS.md exceeds Antigravity's 24,000-byte rule limit or contains an inline include whose expanded size cannot be verified",
			label:  "root AGENTS.md exceeds or cannot verify Antigravity's rule limit",
		}
	case adapter.ConflictSkillCopies:
		return explanation{reason: conflict.Detail, label: conflict.Detail}
	case adapter.ConflictPackageScripts:
		return explanation{reason: conflict.Agents[0] + " cannot load standalone package scripts in this selection", label: "cannot load standalone package scripts in this selection"}
	case adapter.ConflictRootRuleHost:
		return explanation{reason: conflict.Detail, label: "needs a shared root AGENTS.md"}
	case adapter.ConflictCopilotRuleHost:
		return explanation{reason: "this project's instruction files put package rules where copilot would miss them or see them twice", label: "does not load this project's package rule file exactly once"}
	case adapter.ConflictGrokRuleHost:
		return explanation{
			reason: "grok loads root AGENTS.md, CLAUDE.md and .claude/CLAUDE.md but not AGENTS.override.md or a file they import, this project's instruction files put package rules where grok would miss them or see them twice, and realization refuses that once a package ships a rule",
			label:  "does not load this project's package rule file exactly once",
		}
	default: // a realization refusal from refusalConflict
		return explanation{reason: conflict.Detail, label: conflict.Detail}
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
func withheldNotice(held setup.Withheld, selected []string, layout setup.Layout, projectDirectory string) cli.Notice {
	found := explain(held.Conflict)
	message := fmt.Sprintf("%s was detected but left out of the default selection: %s.", held.Agent, found.reason)
	if held.Conflict.Kind == adapter.ConflictAntigravityRuleContent {
		return cli.Notice{Code: "detected_agent_not_selected", Message: message}
	}
	wanted, dropped := setup.Compatible([]string{held.Agent}, selected, layout)
	if remaining := layout.Conflicts(wanted); len(remaining) != 0 {
		return cli.Notice{Code: "detected_agent_not_selected", Message: message + " Setup cannot offer a compatible selection, because " + refusedSelection(remaining, found.reason)}
	}
	remedy := fmt.Sprintf(" To select it, run '%s'", cli.AgentProjectCommand(projectDirectory, wanted, "init"))
	if len(dropped) != 0 {
		names := make([]string, len(dropped))
		for index, other := range dropped {
			names[index] = other.Agent
		}
		remedy += ", which leaves out " + strings.Join(names, " and ")
	}
	return cli.Notice{Code: "detected_agent_not_selected", Message: message + remedy + "."}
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
func (application *Application) unselectedFor(ctx context.Context, projectDirectory string, contents *cli.PackageContents, pkg *dependency.SetupPackage) (unselectedOffer, bool) {
	configured, err := setup.Configured(projectDirectory)
	if err != nil || !configured {
		return unselectedOffer{}, false
	}
	stored, err := setup.Stored(projectDirectory)
	if err != nil {
		return unselectedOffer{}, false
	}
	return application.unselectedFrom(ctx, projectDirectory, stored, contents, pkg)
}

// unselectedFrom judges an already-read stored selection.
func (application *Application) unselectedFrom(ctx context.Context, projectDirectory string, stored setup.Selection, contents *cli.PackageContents, pkg *dependency.SetupPackage) (unselectedOffer, bool) {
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
	layout := projectLayout(ctx, projectDirectory, stored, contents, pkg)
	if application.check != nil && pkg == nil {
		layout.ProjectConflicts = application.withRealizeRefusals(ctx, projectDirectory, stored.Agents, layout.ProjectConflicts)
	}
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

// withRealizeRefusals adds the locked packages' realization refusal for a
// selection that adds agents, so the offer names no command realize refuses.
// A check that cannot run withholds nothing: the advisory must not fail a command.
func (application *Application) withRealizeRefusals(ctx context.Context, projectDirectory string, stored []string, base func([]string) []adapter.SelectionConflict) func([]string) []adapter.SelectionConflict {
	ctx = realizeapp.WithHostChoice(ctx, nil)
	return func(agents []string) []adapter.SelectionConflict {
		conflicts := base(agents)
		if len(conflicts) != 0 || slices.Equal(setup.Union(agents), setup.Union(stored)) {
			return conflicts
		}
		root, err := os.OpenRoot(projectDirectory)
		if err != nil {
			return nil
		}
		defer root.Close()
		state, _, err := dependency.LoadRootStateFiles(root)
		if err != nil || len(state.Lock.Dependencies) == 0 {
			return nil
		}
		state.Project.Agents = agents
		var refused *adapter.UnsupportedError
		if !errors.As(application.check(ctx, root, &state, nil, nil), &refused) || len(refused.Combinations) == 0 {
			return nil
		}
		return []adapter.SelectionConflict{refusalConflict(refused)}
	}
}

// refusalConflict states a realization refusal as the selection conflict setup explains.
func refusalConflict(refused *adapter.UnsupportedError) adapter.SelectionConflict {
	var agents []string
	for _, combination := range refused.Combinations {
		if combination.Code == string(adapter.ConflictAntigravityRuleContent) {
			conflict := adapter.SelectionConflict{Kind: adapter.ConflictAntigravityRuleContent, Agents: []string{"antigravity"}}
			if refused.SelectionNote != "" {
				conflict.Detail = "AGENTS.md would exceed 24,000 bytes"
			}
			return conflict
		}
		if !contains(agents, combination.AdapterID) {
			agents = append(agents, combination.AdapterID)
		}
	}
	line, _, _ := strings.Cut(refused.TextMessage(), "\n")
	return adapter.SelectionConflict{Kind: adapter.ConflictKind(refused.Combinations[0].Code), Agents: agents, Detail: strings.TrimSuffix(line, ".")}
}

// unselectedNotices renders the offer as the installed_agent_not_selected
// notice.
func (application *Application) unselectedNotices(ctx context.Context, projectDirectory string, output cli.OutputFormat, contents *cli.PackageContents, pkg *dependency.SetupPackage) []cli.Notice {
	offer, ok := application.unselectedFor(ctx, projectDirectory, contents, pkg)
	if !ok {
		return nil
	}
	omitted, missing, proposed, withheld := offer.omitted, offer.missing, offer.proposed, offer.withheld
	// Adding agents is a separate opt-in write, even if a preview revealed them.
	root := cli.RecoveryProject(ctx, projectDirectory)
	initArgs := []string{"acr", "init"}
	for _, agent := range proposed {
		initArgs = append(initArgs, "--agent", agent)
	}
	realizeArgs := []string{"acr", "realize"}
	if output == cli.OutputJSON {
		initArgs = append(initArgs, "--json")
		realizeArgs = append(realizeArgs, "--json")
	}
	addCommand := cli.ProjectCommand(root, append(initArgs, "--non-interactive")...)
	realizeCommand := cli.ProjectCommand(root, realizeArgs...)
	if output != cli.OutputJSON {
		lines := []string{"Unselected in agents.yaml:", strings.Join(omitted, ", ")}
		if len(missing) != 0 {
			if remaining := offer.conflicts; len(remaining) != 0 {
				for _, conflict := range remaining {
					lines = append(lines, "Cannot add "+strings.Join(missing, ", ")+": "+explain(conflict).label+".")
				}
			} else {
				lines = append(lines, "To also save "+strings.Join(missing, ", ")+" in agents.yaml and write their files:", addCommand, realizeCommand)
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
	message := fmt.Sprintf("installed on this machine but not selected in %s: %s; realization and checks cover only the selected agents unless --agent names others.",
		dependency.ProjectFilename, strings.Join(omitted, ", "))
	// The command is printed only when the whole selection it names has no
	// conflict; one the stored selection or the project's instruction files
	// already cause would make realization refuse the command's result too.
	if remaining := offer.conflicts; len(missing) != 0 && len(remaining) != 0 {
		message += fmt.Sprintf(" Setup cannot offer a compatible selection to add %s, because ", strings.Join(missing, ", ")) + refusedSelection(remaining, "")
	} else if len(missing) != 0 {
		message += fmt.Sprintf(" To also save %s in agents.yaml and write their files, run `%s`, then `%s`.", strings.Join(missing, ", "), addCommand, realizeCommand)
	}
	for _, reason := range reasons {
		message += fmt.Sprintf(" Not offered: %s, because %s.", strings.Join(held[reason], ", "), reason)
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
		return "", cancelledSetup(invocation.ProjectDirectory)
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
func cancelledSetup(projectDirectory string) error {
	return cli.Error{ExitCode: cli.ExitUsage, Code: "setup_cancelled"}.WithMessage("setup cancelled\nnothing was written to "+dependency.ProjectFilename+
		"\nrerun '%s' and answer the questions, or pass --agent claude-code, --agent codex, --agent cursor, --agent antigravity, --agent grok, or --agent copilot with --freshness outdated, --freshness install, or --freshness none", cli.ProjectCommand(projectDirectory, "acr", "init"))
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

func initMessage(ctx context.Context, result setup.Result, dryRun bool, projectDirectory string) string {
	if len(result.InstructionHosts) != 0 {
		return instructionMigrationMessage(result, dryRun, projectDirectory)
	}
	selection := strings.Join(result.Agents, ", ")
	followup := "To add a package, run " + cli.ProjectCommand(projectDirectory, "acr", "install", "SOURCE")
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

func instructionMigrationMessage(result setup.Result, dryRun bool, projectDirectory string) string {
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
		"  git rm --cached -- %s\n  rm -f -- %s\n  %s\n"+
		"If a root ignore rule hides these files, update and stage the ignore file.\nSee docs/preservation.md#migrate-project-instructions-to-a-tracked-source.\n"+
		"%s  %s\nReview the staged changes, then run:\n  git commit",
		action, hosts, hosts, cli.ProjectCommand(projectDirectory, "acr", "install"), lock, stage)
}
