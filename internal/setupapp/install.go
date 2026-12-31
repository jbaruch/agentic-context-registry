package setupapp

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

// Stage explicit setup choices for the install transaction, including a bare
// reconcile. The installer checks the snapshot again before applying them.
func (application *Application) installSelection(ctx context.Context, invocation *cli.Invocation) error {
	stored, snapshot, err := setup.StoredSnapshot(invocation.ProjectDirectory)
	if err != nil {
		return err
	}
	requested := stored.Agents
	if len(invocation.Agents) > 0 {
		requested, err = supportedAgents(invocation.Agents)
		if err != nil {
			return err
		}
	}
	combined := setup.Union(stored.Agents, requested)
	add := len(combined) > len(stored.Agents)
	current, _ := freshness.Resolve(stored.Freshness, "", false)
	policy, _ := freshness.Resolve(stored.Freshness, string(invocation.Freshness), invocation.FreshnessExplicit)
	change := current != policy
	if !add && !change {
		return nil
	}
	if !application.interactive(*invocation) {
		proposed := cli.InstallSetup{Agents: combined, Freshness: string(policy)}
		if err := invocation.CheckInstallSetup(snapshot.Content, proposed); err != nil {
			return err
		}
	} else if len(stored.Agents) > 0 || change && stored.Freshness != "" {
		prompt := "This project uses " + selectionText(stored.Agents) + "."
		if add {
			prompt += " You requested " + strings.Join(requested, ", ") + "."
		}
		if change {
			prompt += fmt.Sprintf(" You requested a freshness change from %s to %s.", current, invocation.Freshness)
		}
		combined, err = application.confirmInstall(ctx, *invocation, prompt, requested, combined, add)
		if err != nil {
			return err
		}
	}
	invocation.AddingInstallAgents = add
	invocation.OfferedAgents = combined
	invocation.OfferedAgainst = snapshot.Content
	return nil
}

func (application *Application) confirmInstall(ctx context.Context, invocation cli.Invocation, prompt string, requested, combined []string, add bool) ([]string, error) {
	replace := add && len(combined) > len(requested)
	question := Question{ID: "install-setup", Kind: QuestionSingleChoice, Cancel: "cancel", Prompt: prompt}
	if add {
		question.Options = []Option{{Value: "add", Label: "Add agents and use " + strings.Join(combined, ", ")}}
		if replace {
			question.Prompt += " Which agents should this project use?"
			question.Options = append(question.Options, Option{Value: "replace", Label: "Replace the selection with " + strings.Join(requested, ", ")})
		}
	} else {
		question.Options = []Option{{Value: "change", Label: "Change freshness to " + string(invocation.Freshness)}}
	}
	question.Options = append(question.Options, Option{Value: "cancel", Label: "Cancel installation"})
	answer, err := application.prompter.Ask(ctx, question)
	if err != nil {
		return nil, err
	}
	if answer.Cancelled || len(answer.Values) != 1 || answer.Values[0] == "cancel" {
		return nil, &cli.Error{ExitCode: cli.ExitUsage, Code: "setup_cancelled", Actionable: true, Message: "Installation cancelled. Nothing was written. To install with the saved settings, run " + cli.InstallAfterSetupCommand(ctx)}
	}
	if answer.Values[0] == "replace" {
		return requested, nil
	}
	return combined, nil
}

// Compare with the transaction's original YAML. An absent setting can receive
// its first value, without replacing an existing preference.
func (application *Application) checkInstallSetup(ctx context.Context, invocation cli.Invocation, original []byte, proposed cli.InstallSetup) error {
	var saved struct {
		Agents    []string `yaml:"agents"`
		Freshness string   `yaml:"freshness"`
	}
	if err := yaml.Unmarshal(original, &saved); err != nil {
		return err
	}
	if application.interactive(invocation) {
		return nil
	}
	slices.Sort(saved.Agents)
	var conflicts []string
	if len(saved.Agents) > 0 && !slices.Equal(saved.Agents, proposed.Agents) {
		conflicts = append(conflicts, fmt.Sprintf("requested agents %s differ from saved agents %s", selectionText(invocation.Agents), selectionText(saved.Agents)))
	}
	if saved.Freshness != "" && saved.Freshness != proposed.Freshness {
		conflicts = append(conflicts, fmt.Sprintf("freshness would change from %s to %s", saved.Freshness, proposed.Freshness))
	}
	if len(conflicts) == 0 {
		return nil
	}
	reason := "Install needs confirmation because " + strings.Join(conflicts, " and ") + "."
	project := cli.RecoveryProject(ctx, invocation.ProjectDirectory)
	message := reason + " Nothing was written. Choose agents for this project with\n" + cli.ProjectCommand(project, "acr", "init") +
		"\nScripts pass their full agent list using acr init --agent NAME ... --non-interactive."
	if saved.Freshness != "" && saved.Freshness != proposed.Freshness {
		message += " To change freshness, pass --freshness " + proposed.Freshness + " to init."
	}
	return &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true, Message: message}
}

func (application *Application) confirmSharing(ctx context.Context) error {
	answer, err := application.prompter.Ask(ctx, Question{
		ID: "shared-skills", Kind: QuestionSingleChoice, Cancel: "no",
		Prompt: "Antigravity needs shared skills. Enable sharedSkills and make plugin skills available to agents that read .agents/skills?",
		Options: []Option{
			{Value: "no", Label: "No, keep skills private", Selected: true},
			{Value: "yes", Label: "Yes, enable shared skills"},
		},
	})
	if err != nil {
		return err
	}
	if answer.Cancelled || !slices.Equal(answer.Values, []string{"yes"}) {
		return &cli.Error{ExitCode: cli.ExitUsage, Code: "setup_cancelled", Actionable: true, Message: "Shared skills remain disabled. Nothing was written."}
	}
	return nil
}

// chooseBareInstallAgents covers a bare install in a project with no
// agents.yaml: no package carries the setup, so ask the same questions as
// 'install SOURCE', or refuse before anything is written.
func (application *Application) chooseBareInstallAgents(ctx context.Context, invocation *cli.Invocation) error {
	// A lock left without agents.yaml needs that restore, not new agents.
	if _, err := setup.Stored(invocation.ProjectDirectory); err != nil {
		return setupError(err)
	}
	if !application.interactive(*invocation) {
		init := cli.ProjectCommand(cli.RecoveryProject(ctx, invocation.ProjectDirectory), "acr", "init", "--agent", "NAME")
		return cli.Error{ExitCode: cli.ExitUsage, Code: "no_agent_selected", Actionable: true}.WithMessage("No agents selected. Nothing was written.\nRun %s", init)
	}
	selection, err := application.chooseSetup(ctx, *invocation, false, nil)
	if err != nil {
		return setupError(err)
	}
	invocation.Agents = selection.Agents
	invocation.Freshness, invocation.FreshnessExplicit = cli.FreshnessPolicy(selection.Freshness), true
	return application.installSelection(ctx, invocation)
}
