package setupapp

import (
	"context"
	"fmt"
	"strings"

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
	change := invocation.FreshnessExplicit && string(current) != string(invocation.Freshness)
	if !add && !change {
		return nil
	}
	hasAgents := len(stored.Agents) > 0
	changeSavedPolicy := change && stored.Freshness != ""
	previewAdditions := invocation.DryRun && !application.interactive(*invocation)
	if !previewAdditions && (hasAgents || changeSavedPolicy) {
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
	if !application.interactive(invocation) {
		message := prompt + " Nothing was written."
		if add {
			message += "\nTo add agents, run\n" + cli.RecoveryCommand(ctx, cli.CommandInit, combined)
			if replace {
				message += "\nTo replace the selection, run\n" + cli.RecoveryCommand(ctx, cli.CommandInit, requested)
			}
		} else if len(combined) == 0 {
			message += "\nTo change the policy without selecting agents, set freshness to " + string(invocation.Freshness) + " in agents.yaml."
		} else {
			message += "\nTo keep the current policy, skip this step. To change it, run\n" + cli.RecoveryCommand(ctx, cli.CommandInit, combined)
		}
		message += "\nInstall using the saved settings\n"
		return nil, &cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true, Message: message + cli.InstallAfterSetupCommand(ctx)}
	}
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
