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
	optional bool
}
type claudeSkills map[string]claudeSkill

var solveTools = []string{"Read", "Glob", "Grep", "Skill", "Write", "Edit"}

func prepareClaude(ctx context.Context, executable, dir string, rev revision, report *runReport) (runner, []cli.Notice, error) {
	skills, err := rev.installClaude(ctx, dir)
	if err != nil {
		return nil, nil, err
	}
	report.AgentVersion, err = evalVersion(ctx, executable, dir, "Claude Code")
	if err != nil {
		return nil, nil, err
	}
	if semver.Compare("v"+report.AgentVersion, "v2.1.314") < 0 {
		return nil, nil, failure("eval_runner_unavailable", "Use Claude Code 2.1.314 or later for the working-directory write restriction. Check claude --version.")
	}
	run := func(ctx context.Context, in invocation) (invocationResult, error) {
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
			skills[n] = claudeSkill{s.ID, selected, fields["disable-model-invocation"] == true || fields["user-invocable"] == false}
		}
	}
	return skills, nil
}

func runClaude(ctx context.Context, executable string, skills claudeSkills, in invocation) (invocationResult, error) {
	var args []string
	switch in.role {
	case solve:
		args = []string{"-p", "--verbose", "--output-format", "stream-json", "--no-session-persistence", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--effort", "low"}
		args = append(args, "--max-turns", "10", "--tools", strings.Join(solveTools, ","), "--settings", `{"permissions":{"blockReadsOutsideWorkingDirectories":true,"blockWritesOutsideWorkingDirectories":true}}`, "--disallowedTools", "Bash", "PowerShell", "mcp__*")
		for _, path := range strings.Fields(".claude .codex .cursor .agents .agent _agent _agents .grok .github .copilot .gemini .git .mcp.json agents.yaml CLAUDE.md GEMINI.md AGENTS.md") {
			args = append(args, "Edit(/"+path+")", "Edit(/"+path+"/**)")
		}
	case judge:
		args = append(agentexec.RestrictedClaudeArgs(), "--effort", "low", "--max-turns", "1")
	default:
		return invocationResult{}, errors.New("select a solve or judge invocation")
	}
	env := slices.DeleteFunc(os.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	temp := filepath.Join(in.dir, ".tmp")
	env = append(env, "TMPDIR="+temp, "CLAUDE_CODE_TMPDIR="+temp, "CLAUDE_CODE_EFFORT_LEVEL=low")
	out, err := runIsolated(ctx, executable, in, args, env, func(r io.Reader) (invocationResult, error) {
		return readClaude(r, skills, in)
	})
	if errors.Is(err, agentexec.ErrRestrictedSession) {
		err = errors.Join(errRunnerPolicy, err)
	}
	return out, err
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
		if treatment && skill.selected && !skill.optional && !seen[skill.id] {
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
