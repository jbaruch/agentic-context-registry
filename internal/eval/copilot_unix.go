//go:build darwin || linux

package eval

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/mod/semver"

	"github.com/jbaruch/agentic-context-registry/internal/adapter/copilot"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func prepareCopilot(ctx context.Context, executable, dir string, rev revision, report *runReport) (runner, []cli.Notice, error) {
	target := copilot.New()
	target.GitRoot = true
	if err := rev.install(ctx, dir, target); err != nil {
		return nil, nil, err
	}
	skills, err := skillPaths(rev, copilot.SkillsRoot)
	if err != nil {
		return nil, nil, err
	}
	report.AgentVersion, err = evalVersion(ctx, executable, dir, "GitHub Copilot CLI")
	if err != nil {
		return nil, nil, err
	}
	if semver.Compare("v"+report.AgentVersion, "v1.0.129") < 0 {
		return nil, nil, failure("eval_runner_unavailable", "Use Copilot CLI 1.0.129 or later for the required tool restrictions and session controls.")
	}
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
		return runCopilot(ctx, executable, skills, in)
	}
	return run, []cli.Notice{{Code: "eval_activation_unverified", Message: "Check Copilot skill discovery and JSONL events on this CLI version."}}, nil
}

// A fresh home for every prompt keeps sessions, personal skills and settings
// out of the comparison. Only token authentication crosses this boundary.
func runCopilot(ctx context.Context, executable string, skills map[string]string, in invocation) (invocationResult, error) {
	home := filepath.Join(in.dir, ".tmp")
	env := []string{"COPILOT_HOME=" + home + "/.copilot", "COPILOT_CACHE_HOME=" + home + "/.cache", "COPILOT_AUTO_UPDATE=false",
		"PATH=/usr/bin:/bin", "COPILOT_PLUGIN_DIR_ONLY=true", "COPILOT_DISABLE_LOGIN_SHELL_ENV=1", "COPILOT_TELEMETRY_DISABLED=true"}
	for _, key := range []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		if token := os.Getenv(key); token != "" {
			env = append(env, "COPILOT_GITHUB_TOKEN="+token)
			break
		}
	}
	args := []string{"--output-format=json", "--stream=off", "--sync-session=off", "--model=" + copilotModel,
		"--disable-builtin-mcps", "--no-ask-user", "--disallow-temp-dir", "--no-auto-update"}
	if in.role == judge {
		args = append(args, "--available-tools=", "--no-custom-instructions", "--deny-tool=shell,write,read,memory,url")
	} else {
		args = append(args, "--trust-folder", "--available-tools=view,glob,grep,skill,edit,create,apply_patch",
			"--allow-tool=read,write", "--deny-tool=shell,memory,url,write(AGENTS.md)")
	}
	// Keep @file references and slash commands in task text inert.
	prompt, err := json.Marshal(string(in.prompt))
	if err != nil {
		return invocationResult{}, err
	}
	stdin := strings.NewReader("Respond to this JSON-encoded prompt:\n" + strings.ReplaceAll(string(prompt), "@", `\u0040`))
	return runIsolatedInput(ctx, scratchCommand, executable, in, in.dir, args, env, stdin, true, func(r io.Reader) (invocationResult, error) {
		return readCopilot(r, skills, in)
	})
}

var errCopilotStream = errors.New("incomplete Copilot JSONL response; check CLI compatibility")

func readCopilot(r io.Reader, skills map[string]string, in invocation) (invocationResult, error) {
	var result invocationResult
	models := agentexec.Models{}
	loaded := map[string]string{}
	descriptor := func(path string) string {
		return filepath.Join(strings.TrimSuffix(filepath.Clean(path), "/SKILL.md"), "SKILL.md")
	}
	done := false
	stream := agentexec.NewStream(r, errCopilotStream)
	for stream.Scan() {
		var event struct {
			Type string `json:"type"`
			Exit *int   `json:"exitCode"`
			Data struct {
				Content   string `json:"content"`
				Model     string `json:"model"`
				Path      string `json:"path"`
				Message   string `json:"message"`
				ErrorType string `json:"errorType"`
				Status    int    `json:"statusCode"`
				Tools     []any  `json:"toolRequests"`
				Skills    []struct {
					Source  string `json:"source"`
					Path    string `json:"path"`
					Enabled bool   `json:"enabled"`
				} `json:"skills"`
			} `json:"data"`
		}
		if json.Unmarshal(stream.Bytes(), &event) != nil || event.Type == "" {
			return result, errCopilotStream
		}
		d := event.Data
		if event.Type == "session.error" {
			if d.Status == 401 || d.Status == 402 || d.Status == 403 || d.Status == 429 {
				return result, agentexec.ErrAccount
			}
			return result, agentexec.NativeFailure("copilot", d.ErrorType, d.Message)
		}
		if done {
			return result, errCopilotStream
		}
		switch event.Type {
		case "session.skills_loaded":
			clear(loaded)
			for _, skill := range d.Skills {
				if !skill.Enabled {
					continue
				}
				if !filepath.IsAbs(skill.Path) {
					return result, errRunnerPolicy
				}
				path := descriptor(skill.Path)
				if skill.Source == "builtin" {
					loaded[path] = ""
					continue
				}
				rel, err := filepath.Rel(in.dir, path)
				if err != nil || !in.treatment || skills[rel] == "" {
					return result, errRunnerPolicy
				}
				loaded[path] = skills[rel]
			}
		case "skill.invoked":
			id, ok := loaded[descriptor(d.Path)]
			if !ok || in.role == judge {
				return result, errRunnerPolicy
			}
			if id != "" && !slices.Contains(result.activated, id) {
				result.activated = append(result.activated, id)
			}
		case "assistant.usage", "model.call_final_result", "assistant.message":
			if d.Model != "" {
				models[d.Model] = true
			}
			if event.Type != "assistant.message" {
				continue
			}
			if in.role == judge && len(d.Tools) != 0 {
				return result, errRunnerPolicy
			}
			result.answer = d.Content
		case "tool.execution_start", "tool.execution_complete", "subagent.started":
			if in.role == judge {
				return result, errRunnerPolicy
			}
		case "result":
			if event.Exit == nil || *event.Exit != 0 || in.role == judge && result.answer == "" {
				return result, errCopilotStream
			}
			done = true
		}
	}
	if err := stream.Err(); err != nil {
		return result, err
	}
	if !done {
		return result, io.ErrUnexpectedEOF
	}
	if in.role == judge && len(result.answer) > 64<<10 {
		return result, errVerdict
	}
	if len(result.answer) > maxFileBytes {
		return result, errCopilotStream
	}
	result.model = models.Single("")
	for path, id := range skills {
		if in.treatment && loaded[filepath.Join(in.dir, path)] != id {
			return result, fmt.Errorf("%w: check Copilot package skill inventory", errRunnerPolicy)
		}
	}
	if result.model == "" {
		return result, fmt.Errorf("%w: check Copilot model usage", errRunnerPolicy)
	}
	return result, nil
}
