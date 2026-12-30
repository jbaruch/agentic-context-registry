package eval

import (
	"fmt"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter/antigravity"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/grok"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

const antigravityNotice = "Antigravity uses GEMINI_API_KEY in a private home. The model is null when agy omits it from initialization. Unclassified failures stop all remaining calls."

const cursorNotice = "The Cursor solver uses its configured model and cannot pin reasoning effort. Supply CURSOR_API_KEY. Its Ask judge can read files, and host writes are limited to the invocation directory."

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

func workload(scenarios, repeats int) (calls, minutes int) {
	pairs := scenarios * repeats
	return pairs * 4, pairs * 2 * (10 + 5)
}

func plan(pkg manifest.Manifest, input cli.Invocation, scenarios []scenario) cli.Result {
	calls, minutes := workload(len(scenarios), input.EvalRepeats)
	p := preview{
		Package: pkg.Name, Version: pkg.Version, Repeats: input.EvalRepeats,
		Invocations:     calls,
		MaxAgentMinutes: minutes,
		Scenarios:       scenarios, Runners: setup.InstalledExecutables(),
		Hooks: []hook{},
	}
	var out strings.Builder
	var notices []cli.Notice

	out.WriteString("Preview only. No agents or hooks ran.\n")
	fmt.Fprintf(&out, "%s %s: %s × %d repeats × 4 = %d invocations, up to %d minutes of agent time.\n", pkg.Name, pkg.Version, count(len(scenarios), "scenario", "scenarios"), p.Repeats, p.Invocations, p.MaxAgentMinutes)
	if input.EvalRunner != "" {
		p.Agent = &input.EvalRunner
		if slices.Contains(p.Runners, input.EvalRunner) {
			fmt.Fprintf(&out, "Selected runner: %s (available).\n", input.EvalRunner)
		} else {
			fmt.Fprintf(&out, "Selected runner %s is unavailable on this machine.\n", input.EvalRunner)
		}
	} else if len(p.Runners) == 0 {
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
		notices = append(notices, cli.Notice{Code: code, Message: message, JSONOnly: true})
	}
	notice("eval_preview", "Each solver uses the CLI default model. For both arms and every repeat of a scenario, ACR requests the first solver’s reported model via --model. Without a usable first ID, the judge uses its CLI default. ACR reports each role’s model when available. Solvers may be read-only. The judge model sees new answer files, including hook output. Keep secrets out.")
	if input.EvalRunner != "" {
		notice("eval_activation_unverified", "Skill activation unverified. Preview runs no agent.")
	}
	if input.EvalRunner == "copilot" {
		notice("eval_preview", "Copilot uses an isolated home. Supply a Copilot token through COPILOT_GITHUB_TOKEN, GH_TOKEN or GITHUB_TOKEN.")
	} else if input.EvalRunner == "" || input.EvalRunner == "claude-code" {
		notice("eval_preview", "User settings and instructions may affect both solves.")
	}
	if input.EvalRunner == "codex" {
		notice("eval_preview", "Codex solves read-only. Both roles require CODEX_API_KEY.")
	}
	if input.EvalRunner == "grok" {
		notice("eval_preview", "Grok requires XAI_API_KEY. Both solves trust the temporary project and have ten turns. Each judge has one turn.")
	}
	if input.EvalRunner == "cursor" {
		notice("eval_preview", cursorNotice)
	}
	if input.EvalRunner == "cursor" && !slices.Contains(p.Runners, "cursor") {
		notice("eval_preview", "Preview found neither cursor-agent nor cursor on PATH. Execution checks agent --help to identify the Cursor CLI.")
	}
	if input.EvalRunner == "antigravity" {
		notice("eval_preview", antigravityNotice)
	}
	if input.EvalSkill != "" {
		notice("eval_preview", "Only the selected skill and package hooks are included. Hooks that depend on other artifacts may fail.")
	}
	if len(pkg.Artifacts.Hooks) > 0 {
		notice("eval_preview", "Hooks can run host code with your credentials, approve tools and incur extra costs. Hooks and their children running outside the agent’s supervised process group can survive completion or cancellation, even if a child never detaches itself.")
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
	if input.Output != cli.OutputJSON {
		out.WriteString("\nBefore running agents\nRuns can cost money on your own login. ")
		for i, n := range notices {
			if i > 0 {
				out.WriteByte(' ')
			}
			out.WriteString(n.Message)
		}
		if input.EvalRunner != "" && slices.Contains(p.Runners, input.EvalRunner) {
			input.EvalRun = true
			fmt.Fprintf(&out, "\n\nStart these %d calls with %s", calls, input.AuthorCommand())
		}
		notices = nil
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
