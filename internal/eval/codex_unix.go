//go:build darwin || linux

package eval

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

const codexModel = "gpt-6.2-sol"
const codexSolverReads = `permissions.eval.filesystem={":workspace_roots"="read",":minimal"="read"}`
const codexNetwork = "permissions.eval.network.enabled=false"

// Seatbelt cannot start inside another Seatbelt profile. Use the same
// native permissions for the offline probe and both macOS roles.
func codexCommand(dir, exe string, args []string) (string, []string) {
	if runtime.GOOS == "darwin" {
		return exe, args
	}
	return scratchCommand(dir, exe, args)
}

func codexHome(dir string) (string, error) {
	home := filepath.Join(dir, ".tmp", ".codex")
	if runtime.GOOS == "darwin" {
		// Codex refuses to install its command helpers below TMPDIR.
		home = filepath.Join(dir, ".codex-home")
	}
	return home, os.MkdirAll(home, 0700)
}

func checkCodexSandbox(ctx context.Context, executable, dir string) error {
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("probe"), 0600); err != nil {
		return err
	}
	home := filepath.Join(dir, ".tmp")
	check := []string{"/bin/cat", "SKILL.md"}
	if runtime.GOOS == "darwin" {
		var err error
		home, err = codexHome(dir)
		if err != nil {
			return err
		}
		check = []string{"/bin/bash", "-c", `set -euo pipefail
if : >> SKILL.md || /bin/ls .. >/dev/null; then exit 1; fi
exec /bin/cat SKILL.md`}
	}
	args := []string{"sandbox", "-P", "eval", "-c", codexNetwork, "-c", codexSolverReads, "--"}
	exe, args := codexCommand(dir, executable, append(args, check...))
	data, err := agentexec.Capture(ctx, dir, exe, append(isolatedEnv(dir), "CODEX_HOME="+home), 5, args...)
	if err != nil || string(data) != "probe" {
		return failure("eval_runner_unavailable", "Codex sandbox failed its offline permissions check. Verify native sandbox availability or choose another runner.")
	}
	return nil
}

func prepareCodex(ctx context.Context, executable, dir string, rev revision, report *runReport) (runner, []cli.Notice, error) {
	if err := rev.install(ctx, dir, codex.New()); err != nil {
		return nil, nil, err
	}
	version, err := evalVersion(ctx, executable, dir, "codex-cli")
	if err != nil {
		return nil, nil, err
	}
	report.AgentVersion = version
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
		prefix := []string{"--ask-for-approval", "never", "exec"}
		reads := codexSolverReads
		home, err := codexHome(in.dir)
		if err != nil {
			return invocationResult{}, errors.Join(errWorkspace, err)
		}
		if in.role == judge {
			if runtime.GOOS == "linux" {
				reads = `permissions.eval.filesystem={":workspace_roots"="read"}`
			}
			prefix = append(prefix, "--ignore-user-config", "--disable", "goals", "--disable", "remote_plugin", "--disable", "memories", "--disable", "tool_suggest", "--disable", "hooks", "--disable", "shell_tool", "--disable", "unified_exec",
				"--disable", "multi_agent_v2", "--disable", "browser_use", "--disable", "computer_use",
				"--disable", "code_mode", "-c", "project_doc_max_bytes=0", "-c", "skills.include_instructions=false")
		} else {
			// Trust only this generated project in a disposable CLI home.
			config := fmt.Sprintf("[projects.%q]\ntrust_level = \"trusted\"\n", in.dir)
			if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
				return invocationResult{}, errors.Join(errWorkspace, err)
			}
			hooks := len(rev.pkg.Artifacts.Hooks) > 0
			if runtime.GOOS == "darwin" {
				hooks = hooks && in.treatment
				if !hooks {
					prefix = append(prefix, "--disable", "hooks")
				} else if err := sandboxCodexHooks(executable, in.dir); err != nil {
					return invocationResult{}, errors.Join(errWorkspace, err)
				}
			}
			if hooks {
				prefix = append([]string{"--dangerously-bypass-hook-trust"}, prefix...)
			}
		}
		args := []string{"--ephemeral", "--ignore-rules",
			"--skip-git-repo-check", "--web-search", "disabled", "--no-read-memories", "--no-subagents",
			"--disable", "apps", "--disable", "plugins", "--disable", "image_generation",
			"-c", "mcp_servers={}", "-c", "shell_environment_policy.inherit='none'",
			"-c", "default_permissions='eval'", "-c", codexNetwork, "-c", reads, "--model", codexModel, "--json", "-"}
		env := []string{"CODEX_HOME=" + home, "CODEX_API_KEY=" + os.Getenv("CODEX_API_KEY")}
		return runIsolatedInput(ctx, codexCommand, executable, in, in.dir, append(prefix, args...), env, bytes.NewReader(in.prompt), in.role == solve, func(r io.Reader) (invocationResult, error) {
			return readCodex(r, rev, in)
		})
	}
	return run, []cli.Notice{{Code: "eval_activation_unverified", Message: "Codex reports command activity. Only successful reads of package skill descriptors count as activation."}}, nil
}

// Trusted hooks run outside Codex's tool sandbox. Apply Seatbelt directly
// to each generated command, retaining scratch writes and the Python runtime.
func sandboxCodexHooks(executable, dir string) error {
	path := filepath.Join(dir, ".codex", "config.toml")
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var config struct {
		Hooks map[string][]struct {
			Matcher string           `toml:"matcher,omitempty"`
			Hooks   []map[string]any `toml:"hooks"`
		} `toml:"hooks"`
	}
	if err := toml.NewDecoder(bytes.NewReader(data)).DisallowUnknownFields().Decode(&config); err != nil {
		return err
	}
	const hookFiles = `permissions.eval.filesystem={":workspace_roots"="write",":minimal"="read","/Library/Developer/CommandLineTools"="read"}`
	for _, groups := range config.Hooks {
		for _, group := range groups {
			for _, hook := range group.Hooks {
				command, ok := hook["command"].(string)
				if !ok {
					return errors.New("expected a generated Codex command hook")
				}
				hook["command"] = adapter.ShellJoin("exec", []string{executable, "sandbox", "-C", dir, "-P", "eval", "-c", codexNetwork, "-c", hookFiles, "--", "/bin/sh", "-c", command})
			}
		}
	}
	data, err = toml.Marshal(config)
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0600)
}

func readCodex(r io.Reader, rev revision, in invocation) (invocationResult, error) {
	invalid := errors.New("invalid Codex event stream; check codex exec --json")
	lines := agentexec.NewStream(r, invalid)
	out := invocationResult{activated: []string{}}
	var thread, turn, answer, done bool
	for lines.Scan() {
		var e struct {
			Type    string `json:"type"`
			Model   string `json:"model"`
			Message string `json:"message"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
			Item struct {
				Message string `json:"message"`
				Type    string `json:"type"`
				Text    string `json:"text"`
				Phase   string `json:"phase"`
				Status  string `json:"status"`
				Command string `json:"command"`
				Exit    *int   `json:"exit_code"`
			} `json:"item"`
		}
		if json.Unmarshal(lines.Bytes(), &e) != nil {
			return invocationResult{}, fmt.Errorf("%w: %s", invalid, agentexec.CleanDiagnostic(lines.Text()))
		}
		if done {
			return invocationResult{}, invalid
		}
		if e.Item.Type == "error" {
			e.Message = e.Item.Message
		}
		if e.Model != "" && e.Model != codexModel || strings.HasPrefix(strings.ToLower(e.Message), "model rerout") {
			return invocationResult{}, fmt.Errorf("%w: Codex changed model; check access to %s", errRunnerPolicy, codexModel)
		}
		switch e.Type {
		case "thread.started":
			if thread {
				return invocationResult{}, invalid
			}
			thread = true
		case "turn.started":
			if !thread || turn {
				return invocationResult{}, invalid
			}
			turn = true
		case "item.started", "item.updated", "item.completed":
			if !turn {
				return invocationResult{}, invalid
			}
			switch e.Item.Type {
			case "error":
				return invocationResult{}, agentexec.NativeFailure("codex", "", e.Message)
			case "todo_list":
				if in.role == judge {
					return invocationResult{}, errRunnerPolicy
				}
			case "reasoning":
			case "agent_message":
				if e.Type == "item.completed" && e.Item.Phase != "commentary" {
					if answer || len(e.Item.Text) > maxFileBytes {
						return invocationResult{}, invalid
					}
					out.answer, answer = e.Item.Text, true
				}
			case "command_execution":
				if in.role == judge {
					return invocationResult{}, errRunnerPolicy
				}
				if in.treatment && e.Type == "item.completed" && e.Item.Status == "completed" && e.Item.Exit != nil && *e.Item.Exit == 0 {
					for _, s := range rev.pkg.Artifacts.Skills {
						if rev.skill != "" && rev.skill != s.ID {
							continue
						}
						name, err := adapter.NativeArtifactName("github:"+rev.pkg.Name, s.ID)
						if err != nil {
							return invocationResult{}, err
						}
						path := filepath.Join(codex.SkillsRoot, name, "SKILL.md")
						if readsCodexSkill(e.Item.Command, path, in.dir) && !slices.Contains(out.activated, s.ID) {
							out.activated = append(out.activated, s.ID)
						}
					}
				}
			default:
				return invocationResult{}, fmt.Errorf("%w: unexpected Codex tool; check CLI permissions", errRunnerPolicy)
			}
		case "error", "turn.failed":
			return invocationResult{}, agentexec.NativeFailure("codex", "", strings.TrimSpace(e.Message+" "+e.Error.Message))
		case "turn.completed":
			if !turn || !answer {
				return invocationResult{}, invalid
			}
			done = true
		default:
			return invocationResult{}, fmt.Errorf("%w: %s", invalid, agentexec.CleanDiagnostic(lines.Text()))
		}
	}
	if err := lines.Err(); err != nil {
		return invocationResult{}, err
	}
	if !done {
		return invocationResult{}, io.ErrUnexpectedEOF
	}
	out.model = codexModel
	return out, nil
}

// Match a single completed descriptor read, never a path mentioned in output.
func readsCodexSkill(command, path, dir string) bool {
	for _, shell := range []string{"/bin/zsh -lc ", "/bin/bash -lc ", "/bin/sh -c "} {
		if tail, ok := strings.CutPrefix(command, shell); ok {
			command = strings.Trim(tail, "'")
			break
		}
	}
	return command == "cat "+path || command == "cat ./"+path || command == "cat "+filepath.Join(dir, path)
}
