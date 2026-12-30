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
	selection, err := application.chooseSetup(ctx, invocation, configured, nil)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	result, err := setup.Initialize(ctx, invocation.ProjectDirectory, selection, invocation.DryRun, application.check)
	if err != nil {
		return cli.Result{}, setupError(err)
	}
	response := cli.Result{Message: initMessage(ctx, result, invocation.DryRun), Value: result}
	if !configured && result.Changed && !invocation.DryRun {
		response.Message = "Wrote " + dependency.ProjectFilename + " and " + dependency.LockFilename + ".\n" + response.Message
	}
	if result.InstructionNotice != "" {
		response.Notices = []cli.Notice{{Code: "instruction_migration_skipped", Message: result.InstructionNotice}}
	}
	if result.SharingNotice.Code != "" {
		response.Notices = append(response.Notices, result.SharingNotice)
	}
	if selection.Expected == nil || invocation.DryRun || len(result.InstructionHosts) != 0 || !result.Changed && !result.HasLockedPackages {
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
	}
	return next, err
}

// chooseSetup answers the setup questions without writing the selection.
func (application *Application) chooseSetup(ctx context.Context, invocation cli.Invocation, configured bool, contents *cli.PackageContents) (setup.Selection, error) {
	stored, snapshot, err := setup.StoredSnapshot(invocation.ProjectDirectory)
	if err != nil {
		return setup.Selection{}, err
	}
	layout := projectLayout(ctx, invocation.ProjectDirectory, stored.SharedSkills || invocation.SharedSkills, stored.Track || invocation.Track, contents)
	agents, err := application.chooseAgents(ctx, invocation, stored, layout, configured)
	if err != nil {
		return setup.Selection{}, err
	}
	policy, err := application.chooseFreshness(ctx, invocation, stored)
	if err != nil {
		return setup.Selection{}, err
	}
	selection := setup.Selection{Agents: agents, Freshness: string(policy), Track: invocation.Track, SharedSkills: invocation.SharedSkills}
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

	needsSharing := !invocation.LockOnly && !layout.SharedSkills && layout.Contents != nil && layout.Contents.Skills
	var feedback string
	for {
		if interactive && len(selected) == 0 {
			question := agentQuestion(detected, preselected, withheld, layout, needsSharing)
			question.Prompt = feedback + question.Prompt
			question.action = map[bool]string{true: "preview", false: "continue"}[invocation.DryRun]
			if !invocation.DryRun && invocation.Command == cli.CommandInit && (stored.Freshness != "" || invocation.FreshnessExplicit) {
				question.action = "save and apply"
			}
			answer, err := application.prompter.Ask(ctx, question)
			if err != nil {
				return nil, err
			}
			if answer.Cancelled {
				return nil, cancelledSetup()
			}
			selected = answer.Values
		}
		agents, err := supportedAgents(selected)
		if layout.Contents != nil && err == nil {
			conflicts := layout.Conflicts(agents)
			if !invocation.LockOnly && contains(agents, "antigravity") {
				// The capability preflight can offer a verified host or consumer choice.
				conflicts = slices.DeleteFunc(conflicts, func(c adapter.SelectionConflict) bool {
					return c.Kind == adapter.ConflictAntigravityRules || c.Kind == adapter.ConflictCursorRules ||
						c.Kind == adapter.ConflictPackageScripts && slices.Contains(c.Agents, "antigravity")
				})
			}
			if len(conflicts) > 0 {
				reason := explain(conflicts[0], layout.Contents).reason
				if len(preselected) == 0 {
					preselected, _ = setup.Compatible(nil, agents, layout)
				}
				if len(preselected) == 0 {
					// Codex supports every package artifact on its own.
					preselected = []string{"codex"}
				}
				if !interactive {
					return nil, incompatibleInstall(invocation, reason, preselected)
				}
				feedback = reason + ".\n"
				selected = nil
				continue
			}
		}
		for _, held := range withheld {
			if !contains(selected, held.Agent) {
				cli.ReportNotice(ctx, withheldNotice(held, agents, layout))
			}
		}
		return agents, err
	}
}

// incompatibleInstall keeps the source, project and install options in a retry.
func incompatibleInstall(invocation cli.Invocation, reason string, agents []string) error {
	source := invocation.Source
	if invocation.LocalPath != "" {
		source = "file:" + invocation.LocalPath
	} else if invocation.RequestedVersion != "" && invocation.RequestedVersion != "latest" {
		source += "@" + invocation.RequestedVersion
	}
	args := []string{source, "--project", invocation.ProjectDirectory}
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
	for _, agent := range agents {
		args = append(args, "--agent", agent)
	}
	return cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("%s. Nothing was written. Retry with:\n%s", reason, adapter.ShellJoin("acr install", args))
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
		stored, err := setup.Stored(invocation.ProjectDirectory)
		if err != nil {
			return invocation, err
		}
		layout := projectLayout(ctx, invocation.ProjectDirectory, stored.SharedSkills, stored.Track || invocation.Track, nil)
		if contains(detected, "antigravity") {
			layout.SharedSkills = true
		}
		conflicts := slices.DeleteFunc(layout.Conflicts(detected), func(c adapter.SelectionConflict) bool { return c.Kind == adapter.ConflictAntigravityRules })
		if len(conflicts) != 0 {
			example := ""
			if compatible, _ := setup.Compatible(project, installed, layout); len(compatible) != 0 && len(layout.Conflicts(compatible)) == 0 {
				example = ", for example " + strings.Join(cli.InitAgentFlags(compatible, !stored.SharedSkills), " ")
			}
			selection := strings.Join(detected, ", ")
			reason := explain(conflicts[0], layout.Contents).reason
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
func projectLayout(ctx context.Context, projectDirectory string, sharedSkills, track bool, contents *cli.PackageContents) setup.Layout {
	return setup.Layout{Contents: contents, SharedSkills: sharedSkills, RuleHosts: func(agents []string) []adapter.SelectionConflict {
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
		if contents != nil && !contents.Rules && len(source) == 0 {
			return nil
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

// explain describes a selection refusal for setup notices and recovery commands.
func explain(conflict adapter.SelectionConflict, contents *cli.PackageContents) explanation {
	switch conflict.Kind {
	case adapter.ConflictAntigravitySkills, adapter.ConflictAntigravityRules, adapter.ConflictAntigravityRuleHost:
		if contents != nil {
			return explanation{reason: "Antigravity needs package rules in a root AGENTS.md from Codex or Claude Code", label: "needs a root AGENTS.md for package rules"}
		}
		found := explanation{
			reason: "antigravity loads package skills only with 'sharedSkills: true' in " + dependency.ProjectFilename +
				" and package rules only from a root AGENTS.md that codex or claude-code realizes, without cursor",
			label: "needs sharedSkills and a root AGENTS.md from codex or claude-code",
			fix:   " once codex or claude-code realizes package rules into root AGENTS.md",
		}
		if conflict.Kind == adapter.ConflictAntigravitySkills {
			found.fix = " (this shares plugin skills through .agents/skills)"
		}
		return found
	case adapter.ConflictAntigravityRuleContent:
		return explanation{
			reason: "root AGENTS.md already exceeds Antigravity's 24,000-byte rule limit or contains an inline include whose expanded size cannot be verified",
			label:  "root AGENTS.md exceeds or cannot verify Antigravity's rule limit",
		}
	case adapter.ConflictPackageScripts:
		return explanation{reason: conflict.Agents[0] + " cannot load standalone package scripts in this selection", label: "cannot load standalone package scripts in this selection"}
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
	case adapter.ConflictGrokSkillTrees:
		found := explanation{
			reason: "Grok would load the same package skill from multiple directories",
			label:  "would load duplicate package skills in Grok",
		}
		if contents == nil {
			found.reason += " if a package ships skills"
			found.label += " if a package ships skills"
		}
		return found
	default:
		return explanation{reason: "realization refuses this agent selection", label: "incompatible agent selection"}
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
	found := explain(held.Conflict, layout.Contents)
	enableSharing := held.Conflict.Kind == adapter.ConflictAntigravitySkills
	layout.SharedSkills = layout.SharedSkills || enableSharing
	wanted, dropped := setup.Compatible([]string{held.Agent}, selected, layout)
	message := fmt.Sprintf("%s was detected but left out of the default selection: %s.", held.Agent, found.reason)
	if remaining := layout.Conflicts(wanted); len(remaining) != 0 {
		return cli.Notice{Code: "detected_agent_not_selected", Message: message + " No 'acr init --agent' command is suggested, because " + refusedSelection(remaining, found.reason, layout.Contents)}
	}
	flags := cli.InitAgentFlags(wanted, enableSharing)
	remedy := fmt.Sprintf(" To select it, run 'acr init %s' in the project directory", strings.Join(flags, " "))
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
func refusedSelection(conflicts []adapter.SelectionConflict, given string, contents *cli.PackageContents) string {
	const refused = "realization would refuse that selection in this project layout"
	if reason := explain(conflicts[0], contents).reason; reason != given {
		return refused + ": " + reason + "."
	}
	return refused + "."
}

// unselectedOffer is what the stored selection lacks among the agents
// installed on this machine, and how to add it.
type unselectedOffer struct {
	omitted  []string
	missing  []string
	proposed []string
	withheld []setup.Withheld
	// conflicts is why the proposed selection cannot be written. It is empty
	// when the command is safe to print or run.
	conflicts    []adapter.SelectionConflict
	sharedSkills bool
}

// unselectedFor reads agents.yaml and names every agent installed on this
// machine that it does not select. The agents realization accepts beside the
// stored selection are missing; the rest are withheld with the reason. An
// agents.yaml that selects nothing omits every installed agent, so only a
// project without the file stays silent. A read that fails is dropped: the
// advisory must not fail a command.
func (application *Application) unselectedFor(ctx context.Context, projectDirectory string, contents *cli.PackageContents) (unselectedOffer, bool) {
	configured, err := setup.Configured(projectDirectory)
	if err != nil || !configured {
		return unselectedOffer{}, false
	}
	stored, err := setup.Stored(projectDirectory)
	if err != nil {
		return unselectedOffer{}, false
	}
	return application.unselectedFrom(ctx, projectDirectory, stored, contents)
}

// unselectedFrom judges an already-read stored selection.
func (application *Application) unselectedFrom(ctx context.Context, projectDirectory string, stored setup.Selection, contents *cli.PackageContents) (unselectedOffer, bool) {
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
	layout := projectLayout(ctx, projectDirectory, stored.SharedSkills, stored.Track, contents)
	compatible, withheld := setup.Compatible(stored.Agents, omitted, layout)
	var missing []string
	for _, agent := range omitted {
		if contains(compatible, agent) {
			missing = append(missing, agent)
		}
	}
	proposed := setup.Union(stored.Agents, missing)
	return unselectedOffer{sharedSkills: stored.SharedSkills, omitted: omitted, missing: missing, proposed: proposed, withheld: withheld, conflicts: layout.Conflicts(proposed)}, true
}

// unselectedNotices renders the offer as the installed_agent_not_selected
// notice.
func (application *Application) unselectedNotices(ctx context.Context, projectDirectory string, output cli.OutputFormat, contents *cli.PackageContents, interactive bool) []cli.Notice {
	offer, ok := application.unselectedFor(ctx, projectDirectory, contents)
	if !ok {
		return nil
	}
	omitted, missing, proposed, withheld := offer.omitted, offer.missing, offer.proposed, offer.withheld
	// Adding agents is a separate opt-in write, even if a preview revealed them.
	root := cli.RecoveryProject(ctx, projectDirectory)
	if interactive {
		return []cli.Notice{{Code: "installed_agent_not_selected", Message: "Unselected agents: " + strings.Join(offer.omitted, ", ") + ". To change agents, run " + cli.ProjectCommand(root, "acr", "init") + "."}}
	}
	share := contents != nil && contents.Skills && !offer.sharedSkills
	initArgs := append([]string{"acr", "init"}, cli.InitAgentFlags(proposed, share)...)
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
					lines = append(lines, "Cannot add "+strings.Join(missing, ", ")+": "+explain(conflict, contents).label+".")
				}
			} else {
				lines = append(lines, "To also save "+strings.Join(missing, ", ")+" in agents.yaml and write their files:", addCommand, realizeCommand)
			}
		}
		for _, entry := range withheld {
			lines = append(lines, entry.Agent+": "+explain(entry.Conflict, contents).label+".")
		}
		return []cli.Notice{{Code: "installed_agent_not_selected", Message: strings.Join(lines, "\n")}}
	}
	held := map[string][]string{}
	var reasons []string
	for _, entry := range withheld {
		reason := explain(entry.Conflict, contents).reason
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
		message += fmt.Sprintf(" No 'acr init --agent' command is suggested to add %s, because ", strings.Join(missing, ", ")) + refusedSelection(remaining, "", contents)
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
	question := freshnessQuestion()
	question.action = map[bool]string{true: "preview", false: "continue"}[invocation.DryRun]
	answer, err := application.prompter.Ask(ctx, question)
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

func agentQuestion(detected, preselected []string, withheld []setup.Withheld, layout setup.Layout, needsSharing bool) Question {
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
			if agentID == "antigravity" {
				if needsSharing {
					option.Label += " - needs sharedSkills"
				}
				if layout.Contents != nil && layout.Contents.Rules {
					option.Label += " - root AGENTS.md for rules"
				}
			}
			held := slices.ContainsFunc(withheld, func(entry setup.Withheld) bool { return entry.Agent == agentID })
			if held && !option.Selected {
				option.Label += " (detected, not pre-selected)"
			} else if contains(detected, agentID) {
				option.Label += " (detected)"
			}
			conflicts := current
			if !option.Selected {
				conflicts = layout.Conflicts(setup.Union(selected, []string{agentID}))
			}
			for _, c := range conflicts {
				if !slices.Contains(c.Agents, agentID) {
					continue
				}
				if reason := agentConflictLabel(c, agentID, layout.Contents); reason != "" {
					option.explanation = reason
					option.Label += " (" + reason + ")"
					break
				}
			}
			options = append(options, option)
		}
		return options
	}
	// Rule-host conflicts have the longest wording and can name every other
	// instruction host. Reserve that space even before a conflict is focused.
	hosts := adapter.SelectionConflict{Kind: adapter.ConflictCopilotRuleHost, Agents: []string{"copilot", "claude-code", "codex", "grok"}}
	question.longestConflict = agentConflictLabel(hosts, "copilot", layout.Contents)
	question.Options = question.optionsFor(preselected)
	return question
}

// The first conflict member is the affected reader. Describe its behavior
// from the perspective of the row, naming the other participants.
func agentConflictLabel(c adapter.SelectionConflict, agent string, contents *cli.PackageContents) string {
	var effect, artifact string
	switch c.Kind {
	case adapter.ConflictCursorRules:
		effect, artifact = "would load package rules twice", "rules"
	case adapter.ConflictGrokSkillTrees, adapter.ConflictCopilotSkillTrees:
		effect, artifact = "would load duplicate package skills", "skills"
	case adapter.ConflictGrokRuleHost, adapter.ConflictCopilotRuleHost:
		effect, artifact = "would miss or duplicate package rules", "rules"
	case adapter.ConflictAntigravitySkills, adapter.ConflictAntigravityRules, adapter.ConflictAntigravityRuleHost:
		// Verified requirements already appear in Antigravity's row.
		return ""
	default:
		return explain(c, contents).label
	}
	if agent != c.Agents[0] {
		effect = c.Agents[0] + " " + effect
	}
	companions := slices.DeleteFunc(slices.Clone(c.Agents[1:]), func(id string) bool { return id == agent })
	if len(companions) > 0 {
		effect += " beside " + strings.Join(companions, ", ")
	}
	if contents == nil {
		effect += " if a package ships " + artifact
	}
	return effect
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
		"\nrerun the same command and answer the questions, or pass --agent claude-code, --agent codex, --agent cursor, --agent antigravity, --agent grok, or --agent copilot with --freshness outdated, --freshness install, or --freshness none")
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
	if len(result.Agents) == 0 {
		if dryRun {
			return fmt.Sprintf("Would set freshness to %s in agents.yaml without selecting agents.", result.Freshness)
		}
		return fmt.Sprintf("Freshness is %s in agents.yaml. No agents are selected.", result.Freshness)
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
