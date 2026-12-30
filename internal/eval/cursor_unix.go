//go:build darwin || linux

package eval

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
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
		args := []string{"--print", "--trust", "--sandbox", "disabled", "--output-format", "stream-json"}
		if in.role == judge {
			workspace = filepath.Join(in.dir, "evidence")
			if err := os.Mkdir(workspace, 0700); err != nil {
				return invocationResult{}, errors.Join(errWorkspace, err)
			}
			args = append(args, "--mode", "ask")
			args = in.withModel(args)
		}
		args = append(args, "--workspace", workspace)
		out := invocationResult{activated: []string{}}
		models := agentexec.Models{}
		var init bool
		return runIsolatedInput(ctx, scratchCommand, executable, in, workspace, args, env, bytes.NewReader(in.prompt), in.role == solve, func(r io.Reader) (invocationResult, error) {
			err := readNativeStream(r, &out, func(stream *agentexec.Stream) (bool, error) {
				line := stream.Bytes()
				var e struct {
					Type, Subtype, Model string
					Message              jsontext.Value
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
					var message struct {
						Model string `json:"model"`
					}
					if len(e.Message) > 0 && json.Unmarshal(e.Message, &message) != nil {
						return false, errors.New("invalid Cursor assistant message")
					}
					if message.Model != "" {
						models[message.Model] = true
					}
				case "tool_call":
					if e.Subtype == "completed" && e.Tool.Read.Result.Success != nil {
						out.recordRead(in, skills, e.Tool.Read.Args.Path)
					}
				case "error":
					stream.RememberFailure(agentexec.NativeFailure("cursor", e.Type, string(line)))
				case "retry", "connection":
					if e.Type == "retry" || e.Subtype == "reconnecting" {
						stream.RememberFailure(agentexec.NativeFailure("cursor", e.Type, string(line)))
					}
				case "user", "thinking", "usage":
				case "result":
					if e.Subtype != "success" || e.Failed || e.Result == nil {
						var message string
						if e.Result != nil {
							message = *e.Result
						}
						return false, stream.Failed(agentexec.NativeFailure("cursor", e.Subtype, message))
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
	return run, []cli.Notice{{Code: "eval_runner_limits", Message: cursorNotice}}, nil
}
