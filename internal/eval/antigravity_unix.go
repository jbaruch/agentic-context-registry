//go:build darwin || linux

package eval

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/antigravity"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
	"github.com/jbaruch/agentic-context-registry/internal/realizeapp"
)

// Antigravity delegates rules and scripts to a companion renderer and discovers
// skills on the coordinator-owned shared surface. Only agy executes the package.
func antigravitySurfaces(ctx context.Context, project adapter.Snapshot, image adapter.Package, intents []realize.Intent) ([]realize.Intent, error) {
	shared, err := adapter.SharedSkillIntents([]adapter.Package{image})
	if err != nil {
		return nil, err
	}
	intents = append(intents, shared...)
	if len(image.Manifest.Artifacts.Rules)+len(image.Manifest.Artifacts.Scripts) > 0 {
		companion := image
		// A root rule may link to the companion's installed skill files.
		if len(companion.Manifest.Artifacts.Rules) == 0 {
			companion.Manifest.Artifacts.Skills = nil
		}
		companion.Manifest.Artifacts.Hooks = nil
		coordinator, err := adapter.NewCoordinator(preserve.NewCompiler(), codex.New())
		if err != nil {
			return nil, err
		}
		projected, err := coordinator.Realize(ctx, project, []adapter.Package{companion}, realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion})
		if err != nil {
			return nil, err
		}
		intents = append(intents, projected...)
	}
	return intents, realizeapp.VerifyAntigravityTemplate(image, intents, project)
}

func prepareAntigravity(ctx context.Context, executable, dir string, rev revision, report *runReport) (runner, []cli.Notice, error) {
	if err := rev.install(ctx, dir, antigravity.Adapter{Skills: true, Rules: true, Scripts: true}); err != nil {
		return nil, nil, err
	}
	skills, err := skillPaths(rev, realize.SharedSurfaceRoot)
	if err != nil {
		return nil, nil, err
	}
	if rev.skill == "" && len(rev.pkg.Artifacts.Rules) > 0 {
		companionSkills, err := skillPaths(rev, codex.SkillsRoot)
		if err != nil {
			return nil, nil, err
		}
		maps.Copy(skills, companionSkills)
	}
	report.AgentVersion, err = evalVersion(ctx, executable, dir, "")
	if err != nil {
		return nil, nil, err
	}
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
		key := os.Getenv("GEMINI_API_KEY")
		config := filepath.Join(in.dir, ".tmp", ".gemini", "antigravity-cli")
		if err := os.MkdirAll(config, 0700); err != nil {
			return invocationResult{}, errors.Join(errWorkspace, err)
		}
		if err := os.WriteFile(filepath.Join(config, "settings.json"), []byte(`{"modelProvider":"gemini"}`), 0600); err != nil {
			return invocationResult{}, errors.Join(errWorkspace, err)
		}
		timeout := "10m"
		settings := `{"permissions":{"deny":["command(*)","write_file(*)","read_url(*)","execute_url(*)","mcp(*)"]}}`
		if in.role == judge {
			timeout = "5m"
			settings = `{"permissions":{"deny":["command(*)","read_file(*)","write_file(*)","read_url(*)","execute_url(*)","mcp(*)"]}}`
		}
		args := []string{"--input-format", "stream-json", "--output-format", "stream-json", "--no-server", "--mode", "plan", "--settings", settings, "--print-timeout", timeout, "--effort", "low"}
		if in.role == judge {
			args = append(args, "--disable-slash-commands")
			args = in.withModel(args)
		}
		payload, err := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": string(in.prompt)}})
		if err != nil {
			return invocationResult{}, err
		}
		return runIsolatedInput(ctx, scratchCommand, executable, in, in.dir, args, []string{"GEMINI_API_KEY=" + key}, bytes.NewReader(append(payload, '\n')), in.role == solve, func(r io.Reader) (invocationResult, error) {
			return readAntigravity(r, in, skills)
		})
	}
	return run, []cli.Notice{{Code: "eval_runner_limits", Message: antigravityNotice}}, nil
}

func readAntigravity(r io.Reader, in invocation, skills map[string]string) (invocationResult, error) {
	out := invocationResult{activated: []string{}}
	var init bool
	err := readNativeStream(r, &out, func(stream *agentexec.Stream) (bool, error) {
		line := stream.Bytes()
		var e struct {
			Event string `json:"event"`
			Init  struct {
				Model string `json:"model"`
			} `json:"init"`
			Step struct {
				State    string    `json:"state"`
				Type     string    `json:"step_type"`
				Name     string    `json:"tool_name"`
				Subagent *struct{} `json:"subagent_info"`
				Tool     *struct {
					Params struct {
						AbsolutePath string `json:"AbsolutePath"`
						Path         string `json:"path"`
					} `json:"parameters"`
					Error  *struct{} `json:"error"`
					Output *string   `json:"output"`
				} `json:"tool_info"`
			} `json:"step_update"`
			Result struct {
				Status   string  `json:"status"`
				Response *string `json:"response"`
				Error    string  `json:"error"`
			} `json:"result"`
		}
		if err := json.Unmarshal(line, &e); err != nil {
			return false, errors.New("invalid agy JSON; check --output-format stream-json")
		}
		if in.role == judge && !agentexec.ActivityFree(line) {
			return false, errRunnerPolicy
		}
		switch e.Event {
		case "init":
			if init {
				return false, errors.New("agy started a second session for one prompt")
			}
			init = true
			out.model = e.Init.Model
		case "retry", "error":
			stream.RememberFailure(agentexec.NativeFailure("antigravity", e.Event, string(line)))
		case "step_update":
			if !init {
				return false, errRunnerPolicy
			}
			s := e.Step
			if in.role == judge {
				if s.Tool != nil || s.Name != "" || s.Subagent != nil {
					return false, errors.New("agy judge attempted a tool or subagent")
				}
				switch s.Type {
				case "user_input", "agent_response", "checkpoint":
				default:
					return false, errRunnerPolicy
				}
			}
			if s.State == "DONE" && s.Type == "tool" && s.Tool != nil && s.Tool.Error == nil && s.Tool.Output != nil {
				switch s.Name {
				case "view_file":
					out.recordRead(in, skills, s.Tool.Params.AbsolutePath)
				case "read_file":
					out.recordRead(in, skills, s.Tool.Params.Path)
				}
			}
		case "result":
			if e.Result.Status != "SUCCESS" || e.Result.Error != "" {
				return false, stream.Failed(agentexec.NativeFailure("antigravity", e.Result.Status, e.Result.Error))
			}
			if !init || e.Result.Response == nil || len(*e.Result.Response) > maxFileBytes {
				return false, errRunnerPolicy
			}
			out.answer = *e.Result.Response
			return true, nil
		default:
			return false, errors.New("unexpected agy event; check CLI compatibility")
		}
		return false, nil
	})
	return out, err
}
