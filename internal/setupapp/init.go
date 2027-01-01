package setupapp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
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
	notices, err := realizeapp.InitFreshnessNotices(ctx, invocation, selection.Agents, freshness.Policy(selection.Freshness))
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	checkCtx := cli.WithSetupPolicy(ctx, cli.CommandInit, selection.Freshness)
	result, err := setup.Initialize(checkCtx, invocation.ProjectDirectory, selection, invocation.DryRun, application.check)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	response := cli.Result{Message: replacedAgents(result, invocation.DryRun) + initMessage(ctx, result, invocation.DryRun, invocation.ProjectDirectory), Value: result}
	if !configured && result.Changed && !invocation.DryRun {
		response.Message = "Wrote " + dependency.ProjectFilename + " and " + dependency.LockFilename + ".\n" + response.Message
	}
	if result.InstructionNotice != "" {
		response.Notices = []cli.Notice{{Code: "instruction_migration_skipped", Message: result.InstructionNotice}}
	}
	if result.SharingNotice.Code != "" {
		response.Notices = append(response.Notices, result.SharingNotice)
	}
	response.Notices = append(response.Notices, notices...)
	// Realization would refuse packages that still need their grants or a lock.
	if selection.Expected == nil || invocation.DryRun || len(result.InstructionHosts) != 0 || !result.Changed && !result.HasLockedPackages ||
		installFirst(result, cli.RecoveryProject(ctx, invocation.ProjectDirectory)) {
		return response, nil
	}
	command := map[bool]cli.Command{true: cli.CommandRealize, false: cli.CommandCheck}[result.Changed]
	next, err := application.inner.Execute(ctx, cli.Invocation{Command: command, ProjectDirectory: invocation.ProjectDirectory})
	if reportsDrift(err) && !result.Changed {
		return response, nil
	}
	next.Notices = append(response.Notices, next.Notices...)
	if err != nil && result.Changed {
		next.Notices = append(next.Notices, application.notRealizedNotice(ctx, invocation.ProjectDirectory, result.Agents))
	} else if !result.HasLockedPackages {
		next.Message += "\n" + response.Message
	} else {
		next.Message = replacedAgents(result, false) + next.Message
	}
	return next, err
}

// chooseSetup answers the setup questions without writing the selection.
func (application *Application) chooseSetup(ctx context.Context, invocation cli.Invocation, configured bool, contents *cli.PackageContents, pkg *dependency.SetupPackage) (setup.Selection, error) {
	stored, snapshot, err := setup.StoredSnapshot(invocation.ProjectDirectory)
	if err != nil {
		return setup.Selection{}, err
	}
	judged := stored
	judged.Track = stored.Track || invocation.Track
	layout := projectLayout(ctx, invocation.ProjectDirectory, judged, contents, pkg)
	agents, err := application.chooseAgents(ctx, invocation, stored, layout, configured)
	if err != nil {
		return setup.Selection{}, err
	}
	policy, err := application.chooseFreshness(ctx, invocation, stored)
	if err != nil {
		return setup.Selection{}, err
	}
	selection := setup.Selection{Agents: agents, Freshness: string(policy), Track: invocation.Track}
	if invocation.Command == cli.CommandInit && application.interactive(invocation) && len(invocation.Agents) == 0 {
		selection.Expected = &snapshot
	}
	return selection, nil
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
		if invocation.FreshnessExplicit && len(stored.Agents) == 0 {
			return nil, nil
		}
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

	if interactive && len(selected) == 0 {
		question := agentQuestion(detected, preselected, withheld, layout)
		question.action = saveAction(invocation)
		if !invocation.DryRun && stored.Freshness == "" && !invocation.FreshnessExplicit {
			question.action = "continue"
		}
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
	if invocation.LockOnly && layout.Contents != nil && err == nil {
		if conflicts := layout.Conflicts(agents); len(conflicts) > 0 {
			var reasons []string
			for _, conflict := range conflicts {
				reasons = append(reasons, explain(conflict).reason+".")
			}
			reason := strings.Join(reasons, "\n")
			options, err := realizeapp.VerifiedRemovals(agents, conflicts[0].Agents[0], func(ids []string) (bool, bool, error) {
				return len(layout.Conflicts(ids)) == 0, false, nil
			})
			if err != nil {
				return nil, err
			}
			if interactive && len(options) > 0 {
				option, err := application.chooseSelection(ctx, options, reason)
				if err != nil {
					return nil, err
				}
				return option.Agents, nil
			}
			ctx = cli.WithSetupPolicy(ctx, cli.CommandInstall, string(invocation.Freshness))
			commands := realizeapp.SelectionCommands(ctx, options)
			if len(commands) == 0 {
				compatible, _ := setup.Compatible(nil, agents, layout)
				if len(compatible) == 0 {
					compatible, _ = setup.Compatible([]string{"codex"}, agents, layout)
				}
				commands = []string{"Retry with: " + cli.SetupRecoveryCommand(ctx, compatible)}
			}
			lines := append([]string{reason, "Nothing was written."}, commands...)
			return nil, &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true, Message: strings.Join(lines, "\n")}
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
func (application *Application) expandAllAgents(ctx context.Context, invocation cli.Invocation) (cli.Invocation, error) {
	if len(invocation.Agents) != 1 || invocation.Agents[0] != cli.AllAgents {
		return invocation, nil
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
		state, err := dependency.LoadState(invocation.ProjectDirectory)
		if err != nil {
			return invocation, err
		}
		if len(state.Lock.Dependencies) > 0 {
			invocation.Agents = detected
			return invocation, nil // The capability check uses the locked packages.
		}
		stored := setup.Selection{Agents: state.Project.Agents, SharedSkills: state.Project.SharedSkills, Track: state.Project.TrackRealized || invocation.Track}
		layout := projectLayout(ctx, invocation.ProjectDirectory, stored, nil, nil)
		if conflicts := layout.Conflicts(detected); len(conflicts) != 0 {
			options, err := realizeapp.VerifiedRemovals(detected, conflicts[0].Agents[0], func(ids []string) (bool, bool, error) {
				return len(layout.Conflicts(ids)) == 0, false, nil
			})
			if err != nil {
				return invocation, err
			}
			message := fmt.Sprintf("--agent all would select %s\n%s\nnothing was written\nName the agents instead.", strings.Join(detected, ", "), explain(conflicts[0]).reason)
			lines := append([]string{message}, realizeapp.SelectionCommands(ctx, options)...)
			return invocation, &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true, Message: strings.Join(lines, "\n")}
		}
	}
	invocation.Agents = detected
	return invocation, nil
}

// projectLayout is the layout setup judges a selection against: the verified
// package contents and the project’s instruction files.
func projectLayout(ctx context.Context, projectDirectory string, stored setup.Selection, contents *cli.PackageContents, pkg *dependency.SetupPackage) setup.Layout {
	if stored.Track {
		ctx = adapter.WithDefaultSkillSettings(ctx)
	}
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
		if err != nil {
			return nil // Not a choice of agents; realization reports it.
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
		if adapter.IsAntigravitySizeNote(conflict.Detail) {
			return explanation{reason: conflict.Detail, label: "AGENTS.md too large"}
		}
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

// withReasons lists agents, each withheld one with the short reason it is not added.
func withReasons(agents []string, withheld []setup.Withheld) string {
	named := slices.Clone(agents)
	for i, agent := range agents {
		if held := slices.IndexFunc(withheld, func(entry setup.Withheld) bool { return entry.Agent == agent }); held >= 0 {
			named[i] += " (" + explain(withheld[held].Conflict).label + ")"
		}
	}
	return strings.Join(named, ", ")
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
	message := fmt.Sprintf("%s was detected but left out of the default selection: %s.", held.Agent, strings.TrimSuffix(found.reason, "."))
	if held.Conflict.Kind == adapter.ConflictAntigravityRuleContent {
		return cli.Notice{Code: "detected_agent_not_selected", Message: message}
	}
	wanted, dropped := setup.Compatible([]string{held.Agent}, selected, layout)
	if remaining := layout.Conflicts(wanted); len(remaining) != 0 {
		return cli.Notice{Code: "detected_agent_not_selected", Message: message + " No 'acr init --agent' command is suggested, because " + refusedSelection(remaining, found.reason)}
	}
	remedy := " To select it"
	if len(dropped) != 0 {
		names := make([]string, len(dropped))
		for index, other := range dropped {
			names[index] = other.Agent
		}
		remedy += ", which leaves out " + strings.Join(names, " and ")
	}
	return cli.Notice{Code: "detected_agent_not_selected", Message: message + remedy + ", run:\n" + cli.AgentProjectCommand(projectDirectory, wanted, "init")}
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

// withRealizeRefusals adds the locked packages' realization refusal for a
// selection that adds agents, so the offer names no command realize refuses.
// A check that cannot run withholds nothing: the advisory must not fail a command.
// ctx can share the locked packages between checks.
func (application *Application) withRealizeRefusals(ctx context.Context, projectDirectory string, stored []string, base func([]string) []adapter.SelectionConflict) func([]string) []adapter.SelectionConflict {
	ctx = realizeapp.WithRefusalOnly(ctx)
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
		err = application.check(ctx, root, &state, nil, nil)
		var refused *adapter.UnsupportedError
		if errors.As(err, &refused) && len(refused.Combinations) != 0 {
			return []adapter.SelectionConflict{refusalConflict(refused)}
		}
		// Other refusals, such as two package skills Grok loads under one
		// name, hold back the agents this selection adds. A failure does not.
		var failed *cli.Error
		if errors.As(err, &failed) && (failed.Code == "realization_conflict" || errors.Is(err, realizeapp.ErrGrokSkillCollision)) {
			line, _, _ := strings.Cut(failed.Message, "\n")
			added := slices.DeleteFunc(slices.Clone(agents), func(agent string) bool { return slices.Contains(stored, agent) })
			return []adapter.SelectionConflict{{Agents: added, Detail: strings.TrimSuffix(line, ".")}}
		}
		return nil
	}
}

// refusalConflict states a realization refusal as the selection conflict setup explains.
func refusalConflict(refused *adapter.UnsupportedError) adapter.SelectionConflict {
	var agents []string
	for _, combination := range refused.Combinations {
		if combination.Code == string(adapter.ConflictAntigravityRuleContent) {
			conflict := adapter.SelectionConflict{Kind: adapter.ConflictAntigravityRuleContent, Agents: []string{"antigravity"}}
			if adapter.IsAntigravitySizeNote(refused.SelectionNote) {
				conflict.Detail = strings.TrimSuffix(refused.SelectionNote, ".")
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

// unselectedNotices skips the advisory when project settings cannot be read.
func (application *Application) unselectedNotices(ctx context.Context, projectDirectory string, output cli.OutputFormat, contents *cli.PackageContents, pkg *dependency.SetupPackage, interactive, check, readsPackages bool) (notices []cli.Notice) {
	configured, err := setup.Configured(projectDirectory)
	if err != nil || !configured {
		return nil
	}
	stored, err := setup.Stored(projectDirectory)
	if err != nil {
		return nil
	}
	var omitted []string
	for _, agent := range setup.Installed(application.host) {
		if !contains(stored.Agents, agent) {
			omitted = append(omitted, agent)
		}
	}
	if len(omitted) == 0 {
		return nil
	}
	omitted = setup.Union(omitted)
	root := cli.RecoveryProject(ctx, projectDirectory)
	line := "Also installed here: " + strings.Join(omitted, ", ") + "."
	choose := " To choose agents, run " + cli.ProjectCommand(root, "acr", "init") + "."
	if interactive && !check {
		return []cli.Notice{{Code: "installed_agent_not_selected", Message: line + choose}}
	}
	if !readsPackages {
		// Only the packages can say whether an agent fits, so offer no command that may fail.
		args := []string{"acr", "check"}
		if output == cli.OutputJSON {
			args = append(args, "--json")
		}
		return []cli.Notice{{Code: "installed_agent_not_selected", Message: line + " To see which can be added, run " + cli.ProjectCommand(root, args...) + "."}}
	}
	// --agent replaces the selection, so keep every stored agent in the suggestion.
	layout := projectLayout(ctx, projectDirectory, stored, contents, pkg)
	if application.check != nil && pkg == nil {
		// Name no agent realize would refuse, so a refused agent is not offered again.
		checkContext, release := dependency.WithCapabilityPackages(ctx)
		defer func() {
			if err := release(); err != nil {
				notices = append(notices, cli.Notice{Code: "package_cleanup_failed", Message: "could not remove temporary package files: " + err.Error()})
			}
		}()
		layout.ProjectConflicts = application.withRealizeRefusals(checkContext, projectDirectory, stored.Agents, layout.ProjectConflicts)
	}
	proposed, withheld := setup.Compatible(stored.Agents, omitted, layout)
	var missing []string
	for _, agent := range omitted {
		if contains(proposed, agent) {
			missing = append(missing, agent)
		}
	}
	conflicts := layout.Conflicts(proposed)
	initArgs := append([]string{"acr", "init"}, cli.InitAgentFlags(proposed)...)
	realizeArgs := []string{"acr", "realize"}
	if output == cli.OutputJSON {
		initArgs = append(initArgs, "--json")
		realizeArgs = append(realizeArgs, "--json")
	}
	addCommand := cli.ProjectCommand(root, append(initArgs, "--non-interactive")...)
	realizeCommand := cli.ProjectCommand(root, realizeArgs...)
	if interactive && len(withheld) == 0 {
		return []cli.Notice{{Code: "installed_agent_not_selected", Message: line + choose}}
	}
	if interactive {
		// An interactive check names why each agent is not added, as JSON does.
		lines := []string{line}
		for _, entry := range withheld {
			lines = append(lines, entry.Agent+": "+strings.TrimSuffix(explain(entry.Conflict).reason, ".")+".")
		}
		lines = append(lines, strings.TrimPrefix(choose, " "))
		return []cli.Notice{{Code: "installed_agent_not_selected", Message: strings.Join(lines, "\n")}}
	}
	if output != cli.OutputJSON {
		switch {
		case len(missing) == 0 && len(conflicts) == 0 && len(withheld) != 0:
			line = "Also installed here: " + withReasons(omitted, withheld) + "."
		case len(missing) == 0 || len(conflicts) != 0:
			line += " None can be added. For the reasons, run " + cli.ProjectCommand(root, "acr", "check", "--json") + "."
		default:
			if len(withheld) != 0 {
				line = "Also installed here: " + withReasons(omitted, withheld) + "."
			}
			line += " To add " + strings.Join(missing, ", ") + ", run:\n" + addCommand + " && " + realizeCommand
		}
		return []cli.Notice{{Code: "installed_agent_not_selected", Message: line}}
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
	if len(missing) != 0 && len(conflicts) != 0 {
		message += fmt.Sprintf(" No 'acr init --agent' command is suggested to add %s, because ", strings.Join(missing, ", ")) + refusedSelection(conflicts, "")
	} else if len(missing) != 0 {
		message += fmt.Sprintf(" To also save %s in agents.yaml and write their files, run `%s`, then `%s`.", strings.Join(missing, ", "), addCommand, realizeCommand)
	}
	for _, reason := range reasons {
		message += fmt.Sprintf(" Not offered: %s, because %s.", strings.Join(held[reason], ", "), reason)
	}

	return []cli.Notice{{Code: "installed_agent_not_selected", Message: message}}
}

func saveAction(invocation cli.Invocation) string {
	switch {
	case invocation.DryRun:
		return "preview"
	case invocation.LockOnly || invocation.Command == cli.CommandInit && len(invocation.Agents) > 0:
		return "save"
	default:
		return "save and apply"
	}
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
	question := freshnessQuestion()
	question.action = saveAction(invocation)
	answer, err := application.prompter.Ask(ctx, question)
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

func agentQuestion(detected, preselected []string, withheld []setup.Withheld, layout setup.Layout) Question {
	question := Question{
		ID:     "agents",
		Prompt: "Which agents should this project realize context for?",
		Kind:   QuestionMultipleChoice,
	}
	question.optionsFor = func(selected []string) []Option {
		var options []Option
		current := layout.Conflicts(selected)
		for _, agentID := range setup.SupportedAgents() {
			option := Option{Value: agentID, Label: agentID, Selected: contains(selected, agentID)}
			held := slices.IndexFunc(withheld, func(entry setup.Withheld) bool { return entry.Agent == agentID })
			if held >= 0 && !option.Selected {
				// Say why it is not preselected.
				option.Label += " (" + explain(withheld[held].Conflict).label + ")"
			} else {
				if agentID == "antigravity" && layout.Contents != nil && layout.Contents.Rules {
					option.Label += " - root AGENTS.md for rules"
				}
				if contains(detected, agentID) {
					option.Label += " (detected)"
				}
			}
			conflicts := current
			if !option.Selected {
				conflicts = layout.Conflicts(setup.Union(selected, []string{agentID}))
			}
			for _, c := range conflicts {
				if !slices.Contains(c.Agents, agentID) {
					continue
				}
				option.explanation = agentConflictLabel(c, agentID, layout.Contents)
				if !strings.HasSuffix(option.Label, " ("+option.explanation+")") {
					option.Label += " (" + option.explanation + ")"
				}
				break
			}
			options = append(options, option)
		}
		return options
	}
	// Reserve space for the longest explanation before a conflict is focused.
	hosts := adapter.SelectionConflict{Kind: adapter.ConflictCopilotRuleHost, Agents: []string{"copilot", "claude-code"}}
	question.longestConflict = agentConflictLabel(hosts, "claude-code", layout.Contents)
	question.Options = question.optionsFor(preselected)
	return question
}

var agentNames = map[string]string{
	"claude-code": "Claude Code", "codex": "Codex", "cursor": "Cursor",
	"antigravity": "Antigravity", "grok": "Grok", "copilot": "Copilot",
}

// The first conflict member reads the artifacts affected by the focused row.
func agentConflictLabel(c adapter.SelectionConflict, agent string, contents *cli.PackageContents) string {
	reader := agentNames[c.Agents[0]]
	var effect, artifact string
	switch c.Kind {
	case adapter.ConflictGrokRuleHost, adapter.ConflictCopilotRuleHost:
		effect, artifact = "make "+reader+" miss or duplicate rules", "rules"
	case adapter.ConflictAntigravityRuleContent:
		// The row already carries the short label; the focused line gives the size.
		return explain(c).reason
	default:
		return explain(c).label
	}
	reason := "Adding " + agentNames[agent] + " would " + effect
	if contents == nil {
		reason += " if a package ships " + artifact
	}
	return reason + "."
}

func freshnessQuestion() Question {
	return Question{
		ID:     "freshness",
		Prompt: "What should ACR do at session start?",
		Kind:   QuestionSingleChoice,
		Options: []Option{
			{Value: string(cli.FreshnessInstall), Label: "install — download updates and refresh agent files", Selected: true},
			{Value: string(cli.FreshnessOutdated), Label: "outdated — report newer stable releases"},
			{Value: string(cli.FreshnessNone), Label: "none — install no session-start hook"},
		},
	}
}

// supportedAgents validates and canonicalizes one selection.
func supportedAgents(values []string) ([]string, error) {
	for _, value := range values {
		if !contains(setup.SupportedAgents(), value) {
			return nil, cli.Error{ExitCode: cli.ExitUsage, Code: "usage"}.WithMessage("unsupported agent %q\npass --agent with claude-code, codex, cursor, antigravity, grok, or copilot", value)
		}
	}
	return refuseEmptySelection(setup.Union(values))
}

// cancelledSetup refuses a setup question the operator declined or a stream
// that ended before the answer arrived. Nothing is written, and the refusal
// names the flags that answer the same questions without a terminal.
func cancelledSetup(projectDirectory string) error {
	return cli.Error{ExitCode: cli.ExitUsage, Code: "setup_cancelled", Actionable: true}.WithMessage("setup cancelled. Nothing was written. For unattended setup, pass --agent and --freshness. To answer the questions, run:\n%s", cli.ProjectCommand(projectDirectory, "acr", "init"))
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

// replacedAgents names the saved agents a new selection drops, so a returning
// owner who named one agent sees that the others are gone.
func replacedAgents(result setup.Result, dryRun bool) string {
	if !result.Changed || !slices.ContainsFunc(result.Previous, func(agent string) bool { return !slices.Contains(result.Agents, agent) }) {
		return ""
	}
	verb := "Replaced"
	if dryRun {
		verb = "Would replace"
	}
	return fmt.Sprintf("%s %s with %s. Name every agent to keep.\n", verb, strings.Join(result.Previous, ", "), selectionText(result.Agents))
}

func installFirst(result setup.Result, projectDirectory string) bool {
	commands, _ := declaredInstall(result, projectDirectory)
	return commands != nil
}

// declaredInstall lists the local grants, Tessl pins and the install that
// declared packages need before realization can load them, or nil when realize
// can. unpinned reports a Tessl pin that restoring the lock would also provide.
func declaredInstall(result setup.Result, projectDirectory string) (commands []string, unpinned bool) {
	if len(result.Project.Dependencies) == 0 {
		return nil, false
	}
	state := dependency.State{Project: result.Project, Lock: result.Lock}
	state.Project.Freshness = result.Freshness
	pins := state.PinCommands(projectDirectory)
	commands = result.Project.SchemaUpgradeCommands(projectDirectory)
	if result.HasLockedPackages && len(commands) == 1 && len(pins) == 0 {
		return nil, false
	}
	return append(commands[:len(commands)-1], append(pins, commands[len(commands)-1])...), len(pins) != 0
}

func initMessage(ctx context.Context, result setup.Result, dryRun bool, projectDirectory string) string {
	projectDirectory = cli.RecoveryProject(ctx, projectDirectory)
	if len(result.InstructionHosts) != 0 {
		return instructionMigrationMessage(result, dryRun, projectDirectory)
	}
	if len(result.Agents) == 0 {
		if dryRun {
			return fmt.Sprintf("Would set freshness to %s in agents.yaml without selecting agents.", result.Freshness)
		}
		return fmt.Sprintf("Freshness is %s in agents.yaml. No agents are selected.", result.Freshness)
	}
	selection := strings.Join(result.Agents, ", ")
	followup := "To preview a package, replace OWNER/REPO with its GitHub repository:\n" + cli.ProjectCommand(projectDirectory, "acr", "install", "OWNER/REPO", "--dry-run")
	if commands, unpinned := declaredInstall(result, projectDirectory); commands != nil {
		followup = "To install the declared packages, run:\n" + strings.Join(commands, "\n")
		if unpinned {
			followup = "To install the declared packages, restore the reviewed lock or run:\n" + strings.Join(commands, "\n")
		}
	} else if result.HasLockedPackages {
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
