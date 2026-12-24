package eval

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter/antigravity"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/grok"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

type preview struct {
	Package         string       `json:"package"`
	Version         string       `json:"version"`
	Agent           *string      `json:"agent"`
	AgentVersion    *string      `json:"agentVersion"`
	Model           *string      `json:"model"`
	JudgeModel      *string      `json:"judgeModel"`
	Skill           *string      `json:"skill"`
	Repeats         int          `json:"repeats"`
	Run             bool         `json:"run"`
	Invocations     int          `json:"invocations"`
	MaxAgentMinutes int          `json:"maxAgentMinutes"`
	Scenarios       []scenario   `json:"scenarios"`
	Runners         []string     `json:"runners"`
	Hooks           []hook       `json:"hooks"`
	Notices         []cli.Notice `json:"notices"`
}
type hook struct {
	ID    string             `json:"id"`
	Event manifest.HookEvent `json:"event"`
}

func detectedRunners() []string {
	binaries := map[string]string{"claude-code": "claude", "codex": "codex", "cursor": "cursor-agent", "antigravity": "agy", "grok": "grok", "copilot": "copilot"}
	found := []string{}
	for _, id := range setup.SupportedAgents() {
		if executable, err := exec.LookPath(binaries[id]); err == nil && filepath.IsAbs(executable) {
			found = append(found, id)
		}
	}
	return found
}

func plan(pkg manifest.Manifest, input cli.Invocation, scenarios []scenario) cli.Result {
	pairs := len(scenarios) * input.EvalRepeats
	p := preview{
		Package: pkg.Name, Version: pkg.Version, Repeats: input.EvalRepeats,
		Invocations:     pairs * 4,
		MaxAgentMinutes: pairs * 2 * (10 + 5),
		Scenarios:       scenarios, Runners: detectedRunners(),
		Hooks: []hook{}, Notices: []cli.Notice{},
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Preview %s %s: %d scenarios × %d repeats × 4 = %d invocations\nUp to %d minutes of agent time, excluding setup and cleanup.\n", pkg.Name, pkg.Version, len(scenarios), p.Repeats, p.Invocations, p.MaxAgentMinutes)
	if input.EvalRunner != "" {
		p.Agent = &input.EvalRunner
		fmt.Fprintf(&out, "Runner: %s\n", input.EvalRunner)
	}
	if len(p.Runners) == 0 {
		out.WriteString("No supported runners detected.\n")
	} else {
		fmt.Fprintf(&out, "Detected runners: %s\n", strings.Join(p.Runners, ", "))
	}
	if input.EvalSkill != "" {
		p.Skill = &input.EvalSkill
		fmt.Fprintf(&out, "Skill: %s\n", diagnostic.Escape(input.EvalSkill))
	}
	for _, s := range scenarios {
		fmt.Fprintf(&out, "  %s (%d criteria)\n", diagnostic.Escape(s.ID), len(s.Criteria))
	}
	notice := func(code, message string) {
		p.Notices = append(p.Notices, cli.Notice{Code: code, Message: message})
		fmt.Fprintln(&out, message)
	}
	notice("eval_preview", "Solver edits may be restricted or read-only. Eligible new answer files, including files written by hooks, go to the judge model. Keep secrets out of these files.")
	if input.EvalRunner != "" {
		notice("eval_activation_unverified", "Activation unverified. Preview does not probe the agent version.")
	}
	if input.EvalRunner != "" && input.EvalRunner != "claude-code" {
		notice("eval_preview", "User settings and instructions may affect both solves.")
	}
	if input.EvalRunner == "codex" {
		notice("eval_preview", "Codex may solve read-only. Its judge uses the default model and can read local files.")
	}
	if input.EvalRunner == "cursor" {
		notice("eval_preview", "Cursor uses the configured model and cannot pin reasoning effort.")
	}
	if input.EvalSkill != "" {
		notice("eval_preview", "Only the selected skill and package hooks are included. Hooks that depend on other artifacts may fail.")
	}
	if len(pkg.Artifacts.Hooks) > 0 {
		notice("eval_preview", "Trust package hooks before execution. Hooks can run host code with your credentials, approve tools and incur additional costs. A detached hook process can outlive the run.")
		for _, h := range pkg.Artifacts.Hooks {
			p.Hooks = append(p.Hooks, hook{ID: h.ID, Event: h.Event})
			fmt.Fprintf(&out, "Hook %s (%s)\n", h.ID, h.Event)
			for _, agent := range setup.SupportedAgents() {
				if input.EvalRunner != "" && input.EvalRunner != agent {
					continue
				}
				if skipsEvent(agent, h.Event) {
					notice("adapter_hook_skipped", fmt.Sprintf("%s skips hook %s (%s).", agent, h.ID, h.Event))
				}
			}
		}
	}
	return cli.Result{Message: strings.TrimSpace(out.String()), Value: p}
}

// Grok and Copilot have Git roots in the planned solve layout.
func skipsEvent(agent string, event manifest.HookEvent) bool {
	switch agent {
	case "antigravity":
		return !slices.Contains(antigravity.Adapter{}.SupportedEvents(), event)
	case "grok":
		prefix := ""
		return !slices.Contains(grok.Adapter{GitPrefix: &prefix}.SupportedEvents(), event)
	}
	return false
}
