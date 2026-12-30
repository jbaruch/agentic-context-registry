//go:build darwin || linux

package eval

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/jbaruch/agentic-context-registry/internal/adapter/cursor"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func prepareCursor(ctx context.Context, executable, dir string, rev revision, report *runReport) (runner, []cli.Notice, error) {
	if err := rev.install(ctx, dir, cursor.New()); err != nil {
		return nil, nil, err
	}
	skills, err := skillPaths(rev, cursor.SkillsRoot)
	if err != nil {
		return nil, nil, err
	}
	report.AgentVersion, err = evalVersion(ctx, executable, dir, "")
	if err != nil {
		return nil, nil, err
	}
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
		data := filepath.Join(in.dir, ".tmp", "cursor")
		key := os.Getenv("CURSOR_API_KEY")
		env := []string{"CURSOR_CONFIG_DIR=" + data, "CURSOR_DATA_DIR=" + data, "CURSOR_API_KEY=" + key}
		workspace := in.dir
		args := []string{"--print", "--trust", "--sandbox", "enabled", "--output-format", "stream-json"}
		if in.role == judge {
			workspace = filepath.Join(in.dir, "evidence")
			if err := os.Mkdir(workspace, 0700); err != nil {
				return invocationResult{}, errors.Join(errWorkspace, err)
			}
			if err := os.WriteFile(filepath.Join(workspace, "evidence.txt"), in.prompt, 0600); err != nil {
				return invocationResult{}, errors.Join(errWorkspace, err)
			}
			args = append(args, "--mode", "ask")
		}
		args = append(args, "--workspace", workspace)
		detail := &nativeDiagnostic{key: key}
		out := invocationResult{activated: []string{}}
		models := agentexec.Models{}
		var init bool
		return runIsolatedInput(ctx, executable, in, workspace, args, env, bytes.NewReader(in.prompt), detail, func(r io.Reader) (invocationResult, error) {
			err := readNativeStream(r, func(line []byte) (bool, error) {
				var e struct {
					Type, Subtype, Model string
					Message              struct{ Model string }
					Result               *string
					Failed               bool `json:"is_error"`
					Tool                 struct {
						Read struct {
							Args   struct{ Path string }
							Result struct{ Success *struct{} }
						} `json:"readToolCall"`
					} `json:"tool_call"`
				}
				if err := json.Unmarshal(line, &e, json.MatchCaseInsensitiveNames(true)); err != nil {
					return false, errors.New("invalid Cursor JSON; check --output-format stream-json")
				}
				switch e.Type {
				case "system":
					if init || e.Subtype != "init" {
						return false, errRunnerPolicy
					}
					init = true
				case "assistant":
					if e.Message.Model != "" {
						models[e.Message.Model] = true
					}
				case "tool_call":
					if e.Subtype == "completed" && e.Tool.Read.Result.Success != nil {
						out.recordRead(in, skills, e.Tool.Read.Args.Path)
					}
				case "user", "thinking", "usage", "connection", "retry":
				case "result":
					if e.Subtype == "error_max_turns" && (e.Result == nil || !accountDiagnostic(*e.Result)) {
						return false, errOrdinaryTurn
					}
					if e.Subtype != "success" || e.Failed || e.Result == nil {
						if e.Result != nil {
							return false, errors.Join(errors.New("Cursor failed; check the CLI diagnostic"), cliDiagnostic(*e.Result, key))
						}
						return false, errors.New("Cursor failed; check the CLI diagnostic")
					}
					if !init || len(*e.Result) > maxFileBytes {
						return false, errRunnerPolicy
					}
					out.answer = *e.Result
					return true, nil
				default:
					return false, errors.New("unexpected Cursor event; check CLI compatibility")
				}
				if (e.Type == "system" || e.Type == "assistant") && e.Model != "" {
					models[e.Model] = true
				}
				return false, nil
			})
			out.model = models.Single("")
			return out, err
		})
	}
	return run, []cli.Notice{{Code: "eval_activation_unverified", Message: cursorNotice + " Only observed skill file reads count as activation."}}, nil
}
