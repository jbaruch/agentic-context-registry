//go:build darwin || linux

package eval

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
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
	skills := map[string]string{}
	for _, skill := range rev.pkg.Artifacts.Skills {
		if rev.skill != "" && skill.ID != rev.skill {
			continue
		}
		name, err := adapter.NativeArtifactName("github:"+rev.pkg.Name, skill.ID)
		if err != nil {
			return nil, nil, err
		}
		skills[filepath.Join(copilot.SkillsRoot, name, "SKILL.md")] = skill.ID
	}
	probe, err := os.MkdirTemp(filepath.Dir(dir), "probe-*")
	if err != nil {
		return nil, nil, err
	}
	env, err := copilotEnv(probe)
	if err != nil {
		return nil, nil, err
	}
	cmd, args := scratchCommand(probe, executable, []string{"--version"})
	version, err := agentexec.Capture(ctx, probe, cmd, env, 1024, args...)
	fields := strings.Fields(string(version))
	if err != nil || len(fields) < 4 || strings.Join(fields[:3], " ") != "GitHub Copilot CLI" {
		return nil, nil, failure("eval_runner_unavailable", "Check copilot --version and enable %s for scratch-only writes.", cmd)
	}
	report.AgentVersion = strings.TrimSuffix(fields[3], ".")
	if semver.Compare("v"+report.AgentVersion, "v1.0.129") < 0 {
		return nil, nil, failure("eval_runner_unavailable", "Use Copilot CLI 1.0.129 or later for the required tool restrictions and session controls.")
	}
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
		if _, err := gitOutput(ctx, in.dir, "init", "--quiet", "--template="); err != nil {
			return invocationResult{}, errors.Join(errWorkspace, err)
		}
		return runCopilot(ctx, executable, skills, in)
	}
	return run, []cli.Notice{{Code: "eval_activation_unverified", Message: "Check Copilot skill discovery and JSONL events on this CLI version."}}, nil
}

// A fresh home for every prompt keeps sessions, personal skills and settings
// out of the comparison. Only token authentication crosses this boundary.
func copilotEnv(dir string) ([]string, error) {
	home := filepath.Join(dir, ".home")
	if err := os.Mkdir(home, 0700); err != nil {
		return nil, errors.Join(errWorkspace, err)
	}
	env := []string{"HOME=" + home, "COPILOT_HOME=" + home + "/.copilot", "TMPDIR=" + home,
		"PATH=/usr/bin:/bin", "COPILOT_CACHE_HOME=" + home + "/.cache", "COPILOT_AUTO_UPDATE=false",
		"COPILOT_PLUGIN_DIR_ONLY=true", "COPILOT_DISABLE_LOGIN_SHELL_ENV=1", "COPILOT_TELEMETRY_DISABLED=true"}
	for _, key := range []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"} {
		if token := os.Getenv(key); token != "" {
			return append(env, "COPILOT_GITHUB_TOKEN="+token), nil
		}
	}
	return env, nil
}

func runCopilot(ctx context.Context, executable string, skills map[string]string, in invocation) (invocationResult, error) {
	if !filepath.IsAbs(executable) || !filepath.IsAbs(in.dir) || len(in.prompt) == 0 || len(in.prompt) > 2<<20 {
		return invocationResult{}, errors.New("supply an absolute CLI and working directory and a bounded nonempty prompt")
	}
	env, err := copilotEnv(in.dir)
	if err != nil {
		return invocationResult{}, err
	}
	args := []string{"--output-format=json", "--stream=off", "--sync-session=off", "--model=" + copilotModel,
		"--disable-builtin-mcps", "--no-ask-user", "--disallow-temp-dir", "--no-auto-update"}
	timeout := 10 * time.Minute
	if in.role == judge {
		timeout = 5 * time.Minute
		args = append(args, "--available-tools=", "--no-custom-instructions", "--deny-tool=shell,write,read,memory,url")
	} else {
		args = append(args, "--trust-folder", "--available-tools=view,glob,grep,skill,edit,create,apply_patch",
			"--allow-tool=read,write", "--deny-tool=shell,memory,url,write(AGENTS.md)")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	executable, args = scratchCommand(in.dir, executable, args)
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir, cmd.Env = in.dir, env
	// Keep @file references and slash commands in task text inert.
	prompt, err := json.Marshal(string(in.prompt))
	if err != nil {
		return invocationResult{}, err
	}
	cmd.Stdin = strings.NewReader("Respond to this JSON-encoded prompt:\n" + strings.ReplaceAll(string(prompt), "@", `\u0040`))
	var stderr agentexec.Stderr
	cmd.Stderr = &stderr
	var result invocationResult
	err = agentexec.Run(ctx, cmd, func(r io.Reader) error {
		var readErr error
		result, readErr = readCopilot(r, skills, in)
		return readErr
	})
	if err == nil || ctx.Err() != nil || errors.Is(err, agentexec.ErrCleanup) {
		return result, err
	}
	if stderr.Failure != "" {
		return invocationResult{}, fmt.Errorf("%s: %w", stderr.Failure, agentexec.ErrAccount)
	}
	if in.role == judge && errors.Is(err, io.ErrUnexpectedEOF) {
		return result, errors.Join(errVerdict, err)
	}
	return result, err
}

var errCopilotStream = errors.New("incomplete Copilot JSONL response; check CLI compatibility")

func readCopilot(r io.Reader, skills map[string]string, in invocation) (invocationResult, error) {
	var result invocationResult
	models := agentexec.Models{}
	loaded := map[string]bool{}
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
			switch d.ErrorType {
			case "authentication", "quota", "rate_limit", "authorization", "billing", "model_not_found":
				return result, agentexec.ErrAccount
			}
			if d.Status == 401 || d.Status == 402 || d.Status == 403 || d.Status == 429 {
				return result, agentexec.ErrAccount
			}
			return result, errors.New("Copilot session failed")
		}
		if done {
			return result, errCopilotStream
		}
		switch event.Type {
		case "session.skills_loaded":
			clear(loaded)
			for _, skill := range d.Skills {
				if !skill.Enabled || skill.Source == "builtin" {
					continue
				}
				path, err := filepath.Rel(in.dir, skill.Path)
				if err != nil || !in.treatment || skills[path] == "" {
					return result, errRunnerPolicy
				}
				loaded[path] = true
			}
		case "skill.invoked":
			path, err := filepath.Rel(in.dir, d.Path)
			if err != nil || !loaded[path] || in.role == judge {
				return result, errRunnerPolicy
			}
			if !slices.Contains(result.activated, skills[path]) {
				result.activated = append(result.activated, skills[path])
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
	if result.model == "" || in.treatment && len(loaded) != len(skills) {
		return result, fmt.Errorf("%w: check Copilot usage and package skill inventory", errRunnerPolicy)
	}
	return result, nil
}
