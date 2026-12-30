//go:build darwin || linux

package eval

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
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

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
)

var errClaudeStream = errors.New("invalid Claude event stream; check CLI compatibility")
var errClaudeActivation = errors.New("Claude skill evidence is incomplete; check CLI compatibility")
var errRunnerPolicy = errors.New("Claude did not confirm the required tool inventory; check the installed CLI and project settings")

type projectedSkill struct {
	id       string
	selected bool
}
type skillSet map[string]projectedSkill

var solveTools = []string{"Read", "Glob", "Grep", "Skill", "Write", "Edit"}

func runClaude(ctx context.Context, executable string, in invocation) (invocationResult, error) {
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
	if in.role == solve {
		executable, args = solveCommand(in.dir, executable, args)
	}
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = in.dir
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(v string) bool { return strings.HasPrefix(v, "GIT_") })
	// This native override also bounds skill frontmatter and outranks --effort.
	cmd.Env = append(cmd.Env, "CLAUDE_CODE_EFFORT_LEVEL=low")
	if in.role == solve {
		temp := filepath.Join(in.dir, ".tmp")
		if err := os.Mkdir(temp, 0700); err != nil {
			return invocationResult{}, errors.Join(errWorkspace, err)
		}
		cmd.Env = append(cmd.Env, "TMPDIR="+temp, "CLAUDE_CODE_TMPDIR="+temp)
	}
	cmd.Stdin = bytes.NewReader(in.prompt)
	var stderr agentexec.Stderr
	cmd.Stderr = &stderr
	var result invocationResult
	err := agentexec.Run(ctx, cmd, func(r io.Reader) error {
		if in.role == judge {
			answer, model, err := agentexec.ReadRestrictedClaude(r, errVerdict)
			if err != nil {
				return err
			}
			if len(answer) > 64<<10 {
				return errVerdict
			}
			result.answer = string(answer)
			result.model = model
			return nil
		}
		var err error
		result, err = readClaude(r, in.skills, in.treatment)
		return err
	})
	if err != nil && ctx.Err() == nil && !errors.Is(err, agentexec.ErrCleanup) {
		if stderr.Failure != "" {
			return result, fmt.Errorf("%s: %w", stderr.Failure, agentexec.ErrAccount)
		}
		if in.role == judge && errors.Is(err, io.ErrUnexpectedEOF) {
			return result, errors.Join(errVerdict, err)
		}
	}
	return result, err
}

// Keep native approvals and inherited restrictions inside the OS file-write boundary.
func solveCommand(dir, exe string, args []string) (string, []string) {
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

func readClaude(r io.Reader, skills skillSet, treatment bool) (invocationResult, error) {
	lines := agentexec.NewStream(r, errClaudeStream)
	var initialized, finished bool
	models := agentexec.Models{}
	result := invocationResult{activated: []string{}}
	evidence := skillEvidence{calls: map[string]string{}, completed: map[string]bool{}}
	for lines.Scan() {
		var event claudeEvent
		if finished || json.Unmarshal(lines.Bytes(), &event) != nil || event.Type == "" {
			return invocationResult{}, errClaudeStream
		}
		switch {
		case event.Type == "system" && event.Subtype == "init":
			if initialized || !event.validInventory(skills, treatment) {
				return invocationResult{}, errRunnerPolicy
			}
			initialized = true
			if event.Model != "" && !agentexec.ReportedModel.MatchString(event.Model) {
				return invocationResult{}, errClaudeStream
			}
			result.model = event.Model
		case event.Type == "assistant" || event.Type == "user":
			if !initialized {
				return invocationResult{}, errClaudeStream
			}
			if event.Type == "assistant" {
				if agentexec.TerminalAccountError(event.Error) {
					return invocationResult{}, agentexec.ErrAccount
				}
				if event.Message.Model != "" {
					models[event.Message.Model] = true
				}
			}
			if err := evidence.observe(event, skills, treatment); errors.Is(err, errClaudeActivation) {
				result.activationErr = err
			} else if err != nil {
				return invocationResult{}, err
			}
		case event.Type == "result":
			if event.Subtype != "success" || (event.IsError != nil && *event.IsError) {
				return invocationResult{}, errors.New("Claude Code did not complete the invocation; check the turn cap and native session")
			}
			if !initialized || event.IsError == nil || event.Result == nil {
				return invocationResult{}, errClaudeStream
			}
			if len(*event.Result) > maxFileBytes {
				return invocationResult{}, errClaudeStream
			}
			result.answer = *event.Result
			finished = true
		}
	}
	if !initialized && lines.Err() == nil {
		return invocationResult{}, fmt.Errorf("%w: Claude could not start a solve with scratch-only writes", agentexec.ErrStart)
	}
	if lines.Err() != nil || !finished {
		return invocationResult{}, errClaudeStream
	}
	result.model = models.Single(result.model)
	if result.activationErr != nil {
		result.activated = nil
		return result, nil
	}
	for _, call := range evidence.order {
		if _, ok := evidence.completed[call]; !ok {
			result.activated = nil
			result.activationErr = errClaudeActivation
			return result, nil
		}
		if evidence.completed[call] && !slices.Contains(result.activated, evidence.calls[call]) {
			result.activated = append(result.activated, evidence.calls[call])
		}
	}
	return result, nil
}

type claudeEvent struct {
	Type    string           `json:"type"`
	Subtype string           `json:"subtype"`
	Error   string           `json:"error"`
	Model   string           `json:"model"`
	Tools   []string         `json:"tools"`
	Skills  []string         `json:"skills"`
	MCP     []jsontext.Value `json:"mcp_servers"`
	Result  *string          `json:"result"`
	IsError *bool            `json:"is_error"`
	Message struct {
		Model   string         `json:"model"`
		Content jsontext.Value `json:"content"`
	} `json:"message"`
}

func (e claudeEvent) validInventory(skills skillSet, treatment bool) bool {
	if e.MCP == nil || len(e.MCP) != 0 || e.Tools == nil {
		return false
	}
	for _, tool := range e.Tools {
		if !slices.Contains(solveTools, tool) {
			return false
		}
	}
	if len(skills) > 0 && e.Skills == nil {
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
	order     []string
	calls     map[string]string
	completed map[string]bool
}

func (s *skillEvidence) observe(e claudeEvent, skills skillSet, treatment bool) error {
	if e.Type == "user" && e.Message.Content.Kind() == '"' {
		return nil
	}
	var blocks []claudeBlock
	if e.Message.Content.Kind() != '[' || json.Unmarshal(e.Message.Content, &blocks) != nil {
		return errClaudeStream
	}
	var evidenceErr error
	for _, b := range blocks {
		switch {
		case e.Type == "assistant" && b.Type == "tool_use":
			if !slices.Contains(solveTools, b.Name) {
				return errRunnerPolicy
			}
			if b.Name != "Skill" {
				continue
			}
			if b.ID == "" || b.Input.Skill == "" {
				evidenceErr = errClaudeActivation
				continue
			}
			skill, owned := skills[b.Input.Skill]
			if !owned {
				continue
			}
			if !treatment || !skill.selected {
				return errRunnerPolicy
			}
			if _, dup := s.calls[b.ID]; dup {
				evidenceErr = errClaudeActivation
				continue
			}
			s.calls[b.ID] = skill.id
			s.order = append(s.order, b.ID)
		case e.Type == "user" && b.Type == "tool_result":
			if _, known := s.calls[b.ToolUseID]; !known {
				continue
			}
			if _, duplicate := s.completed[b.ToolUseID]; duplicate {
				evidenceErr = errClaudeActivation
				continue
			}
			s.completed[b.ToolUseID] = !b.IsError
		}
	}
	return evidenceErr
}
