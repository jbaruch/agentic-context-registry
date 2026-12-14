//go:build !windows

package realizeapp

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/copilot"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestCopilotRuleAndSkillReuse(t *testing.T) {
	const skill = "acr__example__all-agents__guide/SKILL.md"
	for _, test := range []struct {
		name   string
		agents []string
		shared bool
		host   string
		tree   string
	}{
		{"native", []string{"copilot"}, false, "AGENTS.md", ".github/skills"},
		{"Claude", []string{"claude-code", "copilot"}, false, "CLAUDE.md", ".claude/skills"},
		{"Codex", []string{"codex", "copilot"}, false, "AGENTS.md", ".github/skills"},
		{"Grok", []string{"grok", "copilot"}, false, "CLAUDE.md", ".github/skills"},
		{"shared", []string{"copilot"}, true, "AGENTS.md", ".agents/skills"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := grokSkillFixture(t, test.agents, test.shared)
			writeFixture(t, filepath.Join(root, "CLAUDE.md"), []byte("Existing notes.\n"), 0o644)
			_, stderr, code := runCLI(t, app, "realize", "--project", root)
			if code != cli.ExitSuccess {
				t.Fatalf("realize exit %d: %s", code, stderr)
			}
			for _, host := range []string{"AGENTS.md", "CLAUDE.md"} {
				content, err := os.ReadFile(filepath.Join(root, host))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				if count := strings.Count(string(content), "# Guidance"); (host == test.host && count != 1) || (host != test.host && count != 0) {
					t.Fatalf("unexpected rule count in %s: %s", host, content)
				}
				if host == test.host && (test.name == "native" || test.name == "shared") && !strings.Contains(string(content), test.tree+"/"+skill) {
					t.Fatalf("rule link does not reach the realized skill: %s", content)
				}
			}
			for _, tree := range []string{".github/skills", ".claude/skills", ".agents/skills"} {
				_, err := os.Stat(filepath.Join(root, tree, skill))
				if (tree == test.tree && err != nil) || (tree != test.tree && !os.IsNotExist(err)) {
					t.Fatalf("unexpected skill visibility in %s: %v", tree, err)
				}
			}
		})
	}
}

func TestCopilotRefusesRuleHosts(t *testing.T) {
	for _, test := range []struct {
		name   string
		agents []string
		file   string
		detail string
	}{
		{"two hosts", []string{"claude-code", "codex", "copilot"}, "CLAUDE.md", "would show twice in Copilot"},
		{"invisible host", []string{"codex", "copilot"}, "AGENTS.override.md", "Copilot does not load"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root, app := grokSkillFixture(t, test.agents, false)
			writeFixture(t, filepath.Join(root, test.file), []byte("Existing notes.\n"), 0o644)
			_, stderr, code := runCLI(t, app, "realize", "--project", root, "--json")
			if code != cli.ExitOperational || !strings.Contains(stderr, test.detail) {
				t.Fatalf("realize exit %d: %s", code, stderr)
			}
			assertCopilotAbsent(t, root, ".github/skills")
		})
	}
}

func TestCopilotRefusesTwoSkillTrees(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"claude-code", "copilot"}, true)
	stdout, stderr, code := runCLI(t, app, "realize", "--project", root, "--json")
	if code != cli.ExitConflict || !strings.Contains(stderr, "unsupported_adapter_capability") || !strings.Contains(stderr, ".claude/skills and .agents/skills") {
		t.Fatalf("realize exit %d: %s %s", code, stdout, stderr)
	}
	assertCopilotAbsent(t, root, ".claude/skills", ".agents/skills")
}

func TestCopilotReusesClaudePackageHooks(t *testing.T) {
	for _, args := range [][]string{nil, {"--agent", "claude-code"}} {
		root, app := copilotHookFixture(t, []string{"claude-code", "copilot"})
		initRepository(t, root)
		stdout, stderr, code := runCLI(t, app, append([]string{"realize", "--project", root, "--json"}, args...)...)
		if code != cli.ExitSuccess || strings.Contains(stdout+stderr, adapter.CodeHookSkipped) {
			t.Fatalf("realize %v exit %d: %s %s", args, code, stdout, stderr)
		}
		settings := readProjectFile(t, root, ".claude/settings.json")
		if !strings.Contains(string(settings), "'literal $arg'") {
			t.Fatalf("Claude hook is missing its literal argument: %s", settings)
		}
		assertCopilotAbsent(t, root, ".github/hooks")
	}
}

func TestClaudeSubsetRefusesRetainedCopilotHooks(t *testing.T) {
	root, app := copilotHookFixture(t, []string{"copilot"})
	if output, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	realizeGrokSubset(t, app, root)
	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "claude-code", "--json")
	if code != cli.ExitUsage || !strings.Contains(stderr, "keeps Copilot package hooks") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, ".claude/settings.json")
	realizeGrokSubset(t, app, root, "--agent", "claude-code", "--agent", "copilot")
	assertCopilotAbsent(t, root, copilot.HooksConfig)
}

func TestCopilotRefusesRetainedClaudeHook(t *testing.T) {
	root, pkg, state, value := realizationFixture(t)
	writeFixture(t, filepath.Join(pkg, "hooks", "start.sh"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	value.Artifacts.Hooks = []manifest.HookArtifact{{ID: "start", Event: manifest.HookSessionStart, Path: "hooks/start.sh"}}
	state.Project.Agents = []string{"claude-code"}
	state.Project.Freshness = "none"
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	app := &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
	realizeGrokSubset(t, app, root)

	live, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	live.Project.Agents = []string{"copilot"}
	if err := dependency.WriteState(root, live); err != nil {
		t.Fatal(err)
	}
	value.Artifacts.Hooks = nil
	app = &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "codex", "--json")
	if code != cli.ExitConflict || !strings.Contains(stderr, "retains Claude Code package hook") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, "AGENTS.md", copilot.HooksConfig)
}

func TestCopilotSubsetRequiresHostProducer(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"codex", "copilot"}, false)
	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "copilot")
	if code != cli.ExitUsage || !strings.Contains(stderr, "--agent copilot also needs codex") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, "AGENTS.md", ".github/skills")
}

func TestSubsetRefusesCopyBesideRetainedCopilot(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"copilot"}, false)
	if _, stderr, code := runCLI(t, app, "realize", "--project", root); code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "claude-code")
	if code != cli.ExitUsage || !strings.Contains(stderr, "claude-code would add a second copy") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	assertCopilotAbsent(t, root, "CLAUDE.md", ".claude/skills")
	if _, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "claude-code", "--agent", "copilot"); code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
	assertCopilotAbsent(t, root, "AGENTS.md", ".github/skills/acr__example__all-agents__guide/SKILL.md")
}

func TestCopilotRefusesRelocatedRetainedRule(t *testing.T) {
	root, app := grokSkillFixture(t, []string{"claude-code", "copilot"}, false)
	realizeGrokSubset(t, app, root)
	claude := readProjectFile(t, root, "CLAUDE.md")
	writeFixture(t, filepath.Join(root, "CLAUDE.md"), append([]byte("@AGENTS.md\n"), claude...), 0o644)
	writeFixture(t, filepath.Join(root, "AGENTS.md"), []byte("Project notes.\n"), 0o644)

	_, stderr, code := runCLI(t, app, "realize", "--project", root, "--agent", "codex")
	if code != cli.ExitUsage || !strings.Contains(stderr, "keeps package rules in CLAUDE.md") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	if got := string(readProjectFile(t, root, "AGENTS.md")); got != "Project notes.\n" {
		t.Fatalf("refused realization changed AGENTS.md: %q", got)
	}
}

func TestCopilotRetiresHooksAndKeepsUserVersion(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Copilot native hooks require Linux or macOS")
	}
	root, app := copilotHookFixture(t, []string{"copilot"})
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	const userConfig = `{"version":1,"hooks":{"sessionStart":[{"type":"command","bash":"echo hello"}]}}`
	writeFixture(t, filepath.Join(root, copilot.HooksConfig), []byte(userConfig), 0o644)
	realizeGrokSubset(t, app, root)
	state, err := dependency.LoadState(root)
	if err != nil {
		t.Fatal(err)
	}
	state.Project.Agents = []string{"codex"}
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	realizeGrokSubset(t, app, root)
	var retired struct {
		Version int
		Hooks   map[string][]json.RawMessage
	}
	if err := json.Unmarshal(readProjectFile(t, root, copilot.HooksConfig), &retired); err != nil {
		t.Fatal(err)
	}
	if start := retired.Hooks["sessionStart"]; retired.Version != 1 || len(start) != 1 || string(start[0]) != `{"type":"command","bash":"echo hello"}` {
		t.Fatalf("user version or handler changed after retiring Copilot hooks: %+v", retired)
	}
	delete(retired.Hooks, "sessionStart")
	for event, commands := range retired.Hooks {
		if len(commands) != 0 {
			t.Fatalf("retired Copilot handler is still registered for %s", event)
		}
	}
	assertCopilotAbsent(t, root, ".github/hooks/acr-hook.py")
}

func TestCopilotNativeHooks(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Copilot native hooks require Linux or macOS")
	}
	root, app := copilotHookFixture(t, []string{"copilot"})
	cmd := exec.Command("git", "init", "-q", root)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	if _, stderr, code := runCLI(t, app, "realize", "--project", root); code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
	var config struct {
		Version int
		Hooks   map[string][]struct {
			Type       string
			Bash       string
			TimeoutSec int
		}
	}
	if err := json.Unmarshal(readProjectFile(t, root, copilot.HooksConfig), &config); err != nil {
		t.Fatal(err)
	}
	for _, event := range []string{"sessionStart", "sessionEnd", "userPromptSubmitted", "preToolUse", "postToolUse", "agentStop"} {
		if commands := config.Hooks[event]; config.Version != 1 || len(commands) != 1 || commands[0].Type != "command" || commands[0].TimeoutSec != 30 {
			t.Fatalf("unexpected config for %s: %+v", event, config)
		}
	}
	for _, test := range []struct{ name, input, reason string }{
		{"translated payload and argv", `{"sessionId":"session","cwd":"/workspace","toolName":"bash","toolUseId":"call","toolArgs":"{\"command\":\"echo ok\"}"}`, "policy denied"},
		{"malformed payload", `{}`, "invalid native stdin"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command("/bin/bash", "-c", config.Hooks["preToolUse"][0].Bash)
			cmd.Dir = root
			cmd.Stdin = strings.NewReader(test.input)
			var stderr strings.Builder
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("run Copilot handler: %v: %s", err, stderr.String())
			}
			var reply struct{ PermissionDecision, PermissionDecisionReason string }
			if err := json.Unmarshal(out, &reply); err != nil || reply.PermissionDecision != "deny" || !strings.Contains(reply.PermissionDecisionReason, test.reason) {
				t.Fatalf("hook output = %s, error = %v, stderr = %s", out, err, stderr.String())
			}
		})
	}
	for _, test := range []struct{ name, active, decision string }{
		{"first Stop continues", "false", "block"},
		{"continued Stop terminates", "true", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			cmd := exec.Command("/bin/bash", "-c", config.Hooks["agentStop"][0].Bash)
			cmd.Dir = root
			cmd.Stdin = strings.NewReader(`{"sessionId":"session","cwd":"/workspace","stopReason":"end_turn","stop_hook_active":` + test.active + `}`)
			out, err := cmd.Output()
			var reply struct{ Decision, Reason string }
			if err != nil {
				t.Fatalf("agentStop handler failed: %v", err)
			}
			if err := json.Unmarshal(out, &reply); err != nil || reply.Decision != test.decision ||
				(test.decision == "block" && !strings.Contains(reply.Reason, "run a follow-up check")) {
				t.Fatalf("agentStop output = %s, error = %v", out, err)
			}
		})
	}

	if _, stderr, code := runCLI(t, app, "check", "--project", root); code != cli.ExitSuccess {
		t.Fatal(stderr)
	}
}

func TestCopilotSkipsHooksOutsideGitRoot(t *testing.T) {
	root, app := copilotHookFixture(t, []string{"copilot"})
	stdout, stderr, code := runCLI(t, app, "realize", "--project", root, "--json")
	if code != cli.ExitSuccess || !strings.Contains(stderr, "ACR writes no Copilot hook") {
		t.Fatalf("realize exit %d: %s", code, stderr)
	}
	notices := grokNotices(t, stdout)
	if len(notices) != 6 || notices[0].Code != adapter.CodeHookSkipped {
		t.Fatalf("hook notices = %+v", notices)
	}
	assertCopilotAbsent(t, root, copilot.HooksConfig)
}

func copilotHookFixture(t *testing.T, agents []string) (string, *Application) {
	t.Helper()
	root, pkg, state, value := realizationFixture(t)
	value.Artifacts.Rules = nil
	script := "#!/bin/bash\nset -euo pipefail\n" +
		"if [ \"$#\" -ne 1 ] || [ \"$1\" != 'literal $arg' ]; then exit 1; fi\n" +
		"python3 -c 'import json, sys; data = json.load(sys.stdin); assert data[\"session_id\"] == \"session\" and data[\"hook_event_name\"] == \"PreToolUse\" and data[\"tool_use_id\"] == \"call\" and data[\"transcript_path\"] is None and data[\"tool_input\"] == {\"command\": \"echo ok\"}'\n" +
		"printf 'policy denied\\n' >&2\nexit 2\n"
	for _, event := range adapter.SortedEvents() {
		leaf := "hooks/" + string(event) + ".sh"
		content := script
		if event == manifest.HookStop {
			content = "#!/bin/bash\nset -euo pipefail\ncat >/dev/null\nprintf 'run a follow-up check\\n' >&2\nexit 2\n"
		}
		writeFixture(t, filepath.Join(pkg, leaf), []byte(content), 0o755)
		value.Artifacts.Hooks = append(value.Artifacts.Hooks, manifest.HookArtifact{ID: string(event), Event: event, Path: leaf, Args: []string{"literal $arg"}})
	}
	state.Project.Agents = agents
	state.Project.Freshness = "none"
	if err := dependency.WriteState(root, state); err != nil {
		t.Fatal(err)
	}
	return root, &Application{service: NewService(fixtureLoader{root: pkg, manifest: value}), fallback: cli.UnavailableApplication{}}
}

func assertCopilotAbsent(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if _, err := os.Stat(filepath.Join(root, path)); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be absent, stat error = %v", path, err)
		}
	}
}
