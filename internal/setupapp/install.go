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
		proposed := cli.InstallSetup{Agents: combined, Freshness: string(policy), SharedSkills: stored.SharedSkills}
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
// its first value, including when a package capability supplies that value.
func (application *Application) checkInstallSetup(ctx context.Context, invocation cli.Invocation, original []byte, proposed cli.InstallSetup) error {
	var saved struct {
		Agents       []string `yaml:"agents"`
		Freshness    string   `yaml:"freshness"`
		SharedSkills *bool    `yaml:"sharedSkills"`
	}
	if err := yaml.Unmarshal(original, &saved); err != nil {
		return err
	}
	slices.Sort(saved.Agents)
	add := len(saved.Agents) > 0 && !slices.Equal(saved.Agents, proposed.Agents)
	change := saved.Freshness != "" && saved.Freshness != proposed.Freshness
	share := saved.SharedSkills != nil && *saved.SharedSkills != proposed.SharedSkills
	if application.interactive(invocation) {
		// Agent and freshness changes were already confirmed in installSelection.
		if share {
			answer, err := application.prompter.Ask(ctx, Question{
				ID: "shared-skills", Kind: QuestionSingleChoice, Cancel: "no",
				Prompt: "Antigravity needs shared skills. Change sharedSkills from false to true and make plugin skills available to agents that read .agents/skills?",
				Options: []Option{
					{Value: "no", Label: "No, cancel installation", Selected: true},
					{Value: "yes", Label: "Yes, enable shared skills"},
				},
			})
			if err != nil {
				return err
			}
			if answer.Cancelled || !slices.Equal(answer.Values, []string{"yes"}) {
				return &cli.Error{ExitCode: cli.ExitUsage, Code: "setup_cancelled", Actionable: true, Message: "Installation cancelled. Shared skills remain disabled. Nothing was written."}
			}
		}
		return nil
	}
	if !add && !change && !share {
		return nil
	}
	requested := invocation.Agents
	message := "This project uses " + selectionText(saved.Agents) + "."
	if add {
		message += " You requested " + strings.Join(requested, ", ") + "."
	}
	if change {
		message += fmt.Sprintf(" You requested a freshness change from %s to %s.", saved.Freshness, proposed.Freshness)
	}
	if share {
		message += " Antigravity needs sharedSkills: true to load plugin skills, but agents.yaml sets sharedSkills: false."
	}
	message += " Nothing was written."
	if add {
		message += "\nTo add agents, run\n" + cli.InstallSetupCommand(ctx, proposed.Agents, share)
		if len(proposed.Agents) > len(requested) {
			message += "\nTo replace the selection, run\n" + cli.InstallSetupCommand(ctx, requested, share)
		}
	} else {
		message += "\nTo change the saved settings, run\n" + cli.InstallSetupCommand(ctx, proposed.Agents, share)
	}
	message += "\nInstall using the saved settings\n" + cli.InstallAfterSetupCommand(ctx)
	return &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true, Message: message}
}
