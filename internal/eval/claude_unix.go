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
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/mod/semver"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/claudecode"
	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

var errClaudeStream = errors.New("invalid Claude event stream; check CLI compatibility")
var errClaudeActivation = errors.New("Claude skill evidence is incomplete; check CLI compatibility")
var errClaudeInventory = fmt.Errorf("%w: Claude did not confirm the required tool inventory; check the installed CLI and project settings", errRunnerPolicy)

type claudeSkill struct {
	id       string
	selected bool
}
type claudeSkills map[string]claudeSkill

var solveTools = []string{"Read", "Glob", "Grep", "Skill", "Write", "Edit"}

func prepareClaude(ctx context.Context, executable, dir string, rev revision, report *runReport) (runner, []cli.Notice, error) {
	skills, err := rev.installClaude(ctx, dir)
	if err != nil {
		return nil, nil, err
	}
	probeDir, err := os.MkdirTemp(filepath.Dir(dir), "probe-*")
	if err != nil {
		return nil, nil, err
	}
	probe, args := scratchCommand(probeDir, executable, []string{"--version"})
	infoBytes, err := agentexec.Capture(ctx, probeDir, probe, nil, 1024, args...)
	if err != nil {
		return nil, nil, failure("eval_runner_unavailable", "Enable %s to run Claude with scratch-only writes.", probe)
	}
	fields := strings.Fields(string(infoBytes))
	if len(fields) == 0 || semver.Compare("v"+fields[0], "v2.1.314") < 0 {
		return nil, nil, failure("eval_runner_unavailable", "Use Claude Code 2.1.314 or later for the working-directory write restriction. Check claude --version.")
	}
	// Both solves need independent discovery roots. Seed one empty repository
	// after rendering so the adapter never consults ambient Git state.
	if _, err := gitOutput(ctx, probeDir, "init", "--quiet", "--template=", dir); err != nil {
		return nil, nil, errors.Join(errWorkspace, err)
	}
	report.AgentVersion = fields[0]
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
		if in.role == solve && !in.treatment {
			if err := os.CopyFS(filepath.Join(in.dir, ".git"), os.DirFS(filepath.Join(dir, ".git"))); err != nil {
				return invocationResult{}, errors.Join(errWorkspace, err)
			}
		}
		return runClaude(ctx, executable, skills, in)
	}
	return run, []cli.Notice{{Code: "eval_activation_unverified", Message: "Confirm native skill discovery on this CLI version."}}, nil
}

func (rev revision) installClaude(ctx context.Context, dir string) (claudeSkills, error) {
	if err := rev.install(ctx, dir, claudecode.New()); err != nil {
		return nil, err
	}
	skills := claudeSkills{}
	for _, s := range rev.pkg.Artifacts.Skills {
		name, err := adapter.NativeArtifactName("github:"+rev.pkg.Name, s.ID)
		if err != nil {
			return nil, err
		}
		selected := rev.skill == "" || s.ID == rev.skill
		descriptor := filepath.Join(rev.source, s.Path, "SKILL.md")
		if selected {
			descriptor = filepath.Join(dir, claudecode.SkillsRoot, name, "SKILL.md")
		}
		content, err := os.ReadFile(descriptor)
		if err != nil {
			return nil, err
		}
		fields, _, err := adapter.ParseFrontmatter(content, "package skill")
		if err != nil {
			return nil, err
		}
		alias, _ := fields["name"].(string)
		for _, n := range []string{name, alias} {
			if n == "" {
				continue
			}
			if old, ok := skills[n]; ok && old.id != s.ID {
				return nil, errClaudeActivation
			}
			skills[n] = claudeSkill{s.ID, selected}
		}
	}
	return skills, nil
}

func runClaude(ctx context.Context, executable string, skills claudeSkills, in invocation) (invocationResult, error) {
	var args []string
	var timeout time.Duration
	var limit int
	switch in.role {
	case solve:
		args = []string{"-p", "--verbose", "--output-format", "stream-json", "--no-session-persistence", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--effort", "low"}
		timeout, limit = 10*time.Minute, maxFileBytes
		args = append(args, "--max-turns", "10", "--tools", strings.Join(solveTools, ","), "--settings", `{"permissions":{"blockReadsOutsideWorkingDirectories":true,"blockWritesOutsideWorkingDirectories":true}}`, "--disallowedTools", "Bash", "PowerShell", "mcp__*")
		for _, path := range strings.Fields(".claude .codex .cursor .agents .agent _agent _agents .grok .github .copilot .gemini .git .mcp.json agents.yaml CLAUDE.md GEMINI.md AGENTS.md") {
			args = append(args, "Edit(/"+path+")", "Edit(/"+path+"/**)")
		}
	case judge:
		timeout, limit = 5*time.Minute, 2<<20
		args = append(agentexec.RestrictedClaudeArgs(), "--effort", "low", "--max-turns", "1")
	default:
		return invocationResult{}, errors.New("select a solve or judge invocation")
	}
	if !filepath.IsAbs(executable) || !filepath.IsAbs(in.dir) || len(in.prompt) == 0 || len(in.prompt) > limit {
		return invocationResult{}, errors.New("supply an absolute CLI and working directory and a bounded nonempty prompt")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	executable, args = scratchCommand(in.dir, executable, args)
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = in.dir
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	temp := filepath.Join(in.dir, ".tmp")
	if err := os.Mkdir(temp, 0700); err != nil {
		return invocationResult{}, errors.Join(errWorkspace, err)
	}
	cmd.Env = append(cmd.Env, "CLAUDE_CODE_EFFORT_LEVEL=low", "TMPDIR="+temp, "CLAUDE_CODE_TMPDIR="+temp)
	cmd.Stdin = bytes.NewReader(in.prompt)
	var stderr agentexec.Stderr
	cmd.Stderr = &stderr
	var result invocationResult
	var err error
	err = agentexec.Run(ctx, cmd, func(r io.Reader) error {
		result, err = readClaude(r, skills, in)
		return err
	})
	switch {
	case err == nil || ctx.Err() != nil || errors.Is(err, agentexec.ErrCleanup):
		return result, err
	case stderr.Failure != "":
		return result, fmt.Errorf("%s: %w", stderr.Failure, agentexec.ErrAccount)
	case in.role == judge && errors.Is(err, io.ErrUnexpectedEOF):
		return result, errors.Join(errVerdict, err)
	case errors.Is(err, agentexec.ErrRestrictedSession):
		return result, errors.Join(errRunnerPolicy, err)
	}
	return result, err
}

// Keep native approvals and inherited restrictions inside the OS file-write boundary.
func scratchCommand(dir, exe string, args []string) (string, []string) {
	if runtime.GOOS == "darwin" {
		const profile = `(version 1)(allow default)(deny file-write*)(allow file-write* (subpath (param "SCRATCH")) (literal "/dev/null"))`
		return "/usr/bin/sandbox-exec", append([]string{"-D", "SCRATCH=" + dir, "-p", profile, exe}, args...)
	}
	return "/usr/bin/bwrap", append([]string{"--unshare-pid", "--die-with-parent", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--bind", dir, dir, "--", exe}, args...)
}

type claudeBlock struct {
	Type  string `json:"type"`
	Name  string `json:"name"`
	ID    string `json:"id"`
	Input struct {
		Skill string `json:"skill"`
	} `json:"input"`
	ToolUseID string `json:"tool_use_id"`
	IsError   bool   `json:"is_error"`
}

func readClaude(r io.Reader, skills claudeSkills, in invocation) (invocationResult, error) {
	if in.role == judge {
		answer, model, err := agentexec.ReadClaude(r, errVerdict, nil)
		if len(answer) > 64<<10 {
			return invocationResult{}, errVerdict
		}
		return invocationResult{answer: string(answer), model: model}, err
	}
	evidence := skillEvidence{calls: map[string]string{}, completed: map[string]bool{}}
	answer, model, err := agentexec.ReadClaude(r, errClaudeStream, func(event agentexec.ClaudeEvent) error {
		return evidence.observe(event, skills, in.treatment)
	})
	if err != nil {
		return invocationResult{}, err
	}
	if len(answer) > maxFileBytes {
		return invocationResult{}, errClaudeStream
	}
	result := invocationResult{answer: string(answer), model: model, activated: []string{}}
	for _, call := range evidence.order {
		if evidence.completed[call] && !slices.Contains(result.activated, evidence.calls[call]) {
			result.activated = append(result.activated, evidence.calls[call])
		}
	}
	if evidence.incomplete || len(evidence.calls) != len(evidence.completed) {
		result.activated, result.activationErr = nil, errClaudeActivation
	}
	return result, nil
}

func validInventory(e agentexec.ClaudeEvent, skills claudeSkills, treatment bool) bool {
	if e.MCP == nil || len(e.MCP) != 0 || e.Tools == nil || len(skills) > 0 && e.Skills == nil {
		return false
	}
	if slices.ContainsFunc(e.Tools, func(tool string) bool { return !slices.Contains(solveTools, tool) }) {
		return false
	}
	seen := map[string]bool{}
	for _, name := range e.Skills {
		if skill, ok := skills[name]; ok {
			if !treatment || !skill.selected || seen[skill.id] {
				return false
			}
			seen[skill.id] = true
		}
	}
	for _, skill := range skills {
		if treatment && skill.selected && !seen[skill.id] {
			return false
		}
	}
	return len(seen) == 0 || slices.Contains(e.Tools, "Skill")
}

// A tool request and its result can arrive in separate events. Keep request
// order even if the client returns several results out of order.
type skillEvidence struct {
	order      []string
	calls      map[string]string
	incomplete bool
	completed  map[string]bool
}

func (s *skillEvidence) observe(e agentexec.ClaudeEvent, skills claudeSkills, treatment bool) error {
	if e.Type == "system" && e.Subtype == "init" && !validInventory(e, skills, treatment) {
		return errClaudeInventory
	}
	if e.Type != "assistant" && e.Type != "user" || e.Type == "user" && e.Message.Content.Kind() == '"' {
		return nil
	}
	var blocks []claudeBlock
	if e.Message.Content.Kind() != '[' || json.Unmarshal(e.Message.Content, &blocks) != nil {
		return errClaudeStream
	}
	for _, b := range blocks {
		switch {
		case e.Type == "assistant" && b.Type == "tool_use":
			if !slices.Contains(solveTools, b.Name) {
				return errClaudeInventory
			}
			if b.Name != "Skill" {
				continue
			}
			if b.ID == "" || b.Input.Skill == "" || s.calls[b.ID] != "" {
				s.incomplete = true
				continue
			}
			skill, owned := skills[b.Input.Skill]
			if !owned {
				continue
			}
			if !treatment || !skill.selected {
				return errClaudeInventory
			}
			s.calls[b.ID] = skill.id
			s.order = append(s.order, b.ID)
		case e.Type == "user" && b.Type == "tool_result" && s.calls[b.ToolUseID] != "":
			if _, duplicate := s.completed[b.ToolUseID]; duplicate {
				s.incomplete = true
			}
			s.completed[b.ToolUseID] = !b.IsError
		}
	}
	return nil
}

var claudeModels = []string{
	"claude-fable-5-2", "claude-fable-5-1", "claude-fable-5",
	"claude-opus-5-6", "claude-opus-5-5", "claude-opus-5", "claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "claude-opus-4-5-20251101",
	"claude-sonnet-5-6", "claude-sonnet-5-5", "claude-sonnet-5", "claude-sonnet-4-6", "claude-sonnet-4-5-20250929",
	"claude-haiku-5-5", "claude-haiku-4-5-20251001",
}
