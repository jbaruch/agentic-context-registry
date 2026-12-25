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
	Run             bool       `json:"run"`
	Package         string     `json:"package"`
	Version         string     `json:"version"`
	Agent           *string    `json:"agent"`
	AgentVersion    *string    `json:"agentVersion"`
	Model           *string    `json:"model"`
	JudgeModel      *string    `json:"judgeModel"`
	Skill           *string    `json:"skill"`
	Repeats         int        `json:"repeats"`
	Invocations     int        `json:"invocations"`
	MaxAgentMinutes int        `json:"maxAgentMinutes"`
	Scenarios       []scenario `json:"scenarios"`
	Runners         []string   `json:"runners"`
	Hooks           []hook     `json:"hooks"`
}
type hook struct {
	ID    string             `json:"id"`
	Event manifest.HookEvent `json:"event"`
}

// Only executables count. A configuration directory can outlast its agent.
func detectedRunners() []string {
	return setup.Installed(setup.Host{LookPath: func(name string) (string, error) {
		path, err := exec.LookPath(name)
		if err == nil && !filepath.IsAbs(path) {
			return "", exec.ErrDot
		}
		return path, err
	}})
}

func plan(pkg manifest.Manifest, input cli.Invocation, scenarios []scenario) cli.Result {
	pairs := len(scenarios) * input.EvalRepeats
	p := preview{
		Package: pkg.Name, Version: pkg.Version, Repeats: input.EvalRepeats,
		Invocations:     pairs * 4,
		MaxAgentMinutes: pairs * 2 * (10 + 5),
		Scenarios:       scenarios, Runners: detectedRunners(),
		Hooks: []hook{},
	}
	var out strings.Builder
	var notices []cli.Notice
	fmt.Fprintf(&out, "Preview %s %s: %s × %d repeats × 4 = %d invocations\nUp to %d minutes of agent time, excluding setup and cleanup.\nAgent use would draw on your own login.\n", pkg.Name, pkg.Version, count(len(scenarios), "scenario", "scenarios"), p.Repeats, p.Invocations, p.MaxAgentMinutes)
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
		fmt.Fprintf(&out, "  %s (%s)\n", diagnostic.Escape(s.ID), count(len(s.Criteria), "criterion", "criteria"))
	}
	notice := func(code, message string) {
		notices = append(notices, cli.Notice{Code: code, Message: message})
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
	return cli.Result{Message: strings.TrimSpace(out.String()), Value: p, Notices: notices}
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

func count(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", one)
	}
	return fmt.Sprintf("%d %s", n, many)
}
