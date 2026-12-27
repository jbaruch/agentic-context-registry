//go:build darwin || linux

package eval

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/agentexec"
)

var errClaudeStream = errors.New("invalid Claude event stream; check CLI compatibility")
var errClaudeActivation = errors.New("Claude skill evidence is incomplete; check CLI compatibility")
var errClaudePolicy = errors.New("Claude did not confirm the required tool inventory; check the installed CLI and project settings")

var claudeModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

var solveTools = []string{"Read", "Glob", "Grep", "Skill", "Write", "Edit"}

func runClaude(ctx context.Context, executable string, in invocation) (invocationResult, error) {
	args := []string{"-p", "--verbose", "--output-format", "stream-json", "--no-session-persistence", "--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--effort", "low"}
	var timeout time.Duration
	var limit int
	switch in.role {
	case solve:
		timeout, limit = 10*time.Minute, maxFileBytes
		args = append(args, "--max-turns", "10", "--permission-mode", "acceptEdits", "--setting-sources", "project", "--tools", strings.Join(solveTools, ","), "--settings", `{"permissions":{"blockReadsOutsideWorkingDirectories":true,"blockWritesOutsideWorkingDirectories":true}}`, "--disallowedTools", "Bash", "PowerShell", "mcp__*")
		for _, path := range strings.Fields(".claude .codex .cursor .agents .agent _agent _agents .grok .github .copilot .gemini .git .mcp.json CLAUDE.md GEMINI.md AGENTS.md") {
			args = append(args, "Edit(/"+path+")", "Edit(/"+path+"/**)")
		}
	case judge:
		timeout, limit = 5*time.Minute, 2<<20
		args = append(args, "--max-turns", "1", "--restricted", "--tools", "", "--setting-sources", "")
	default:
		return invocationResult{}, errors.New("select a solve or judge invocation")
	}
	if !filepath.IsAbs(executable) || !filepath.IsAbs(in.dir) || len(in.prompt) == 0 || len(in.prompt) > limit {
		return invocationResult{}, errors.New("supply an absolute CLI and working directory and a bounded nonempty prompt")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	cmd.Dir = in.dir
	cmd.Stdin = bytes.NewReader(in.prompt)
	var result invocationResult
	err := agentexec.Run(ctx, cmd, func(r io.Reader) error {
		var err error
		result, err = readClaude(r, in)
		return err
	}, agentexec.OwnGroup)
	switch {
	case errors.Is(err, agentexec.ErrCleanup):
		return invocationResult{}, fmt.Errorf("%w; inspect the invocation directory before starting another run", err)
	case errors.Is(err, agentexec.ErrStart):
		return invocationResult{}, fmt.Errorf("%w; check the Claude installation and working directory", err)
	case errors.Is(err, agentexec.ErrExit):
		return invocationResult{}, fmt.Errorf("%w; check native login and CLI compatibility", err)
	case errors.Is(err, agentexec.ErrPipe):
		return invocationResult{}, fmt.Errorf("%w; check available file descriptors", err)
	case err != nil:
		return invocationResult{}, err
	}
	return result, nil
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

func readClaude(r io.Reader, in invocation) (invocationResult, error) {
	const maxStream = 2 << 20
	input := &io.LimitedReader{R: r, N: maxStream + 1}
	lines := bufio.NewScanner(input)
	lines.Buffer(nil, maxStream)
	var initialized, finished bool
	result := invocationResult{scenarioID: in.scenarioID, activated: []string{}}
	evidence := skillEvidence{calls: map[string]string{}, completed: map[string]bool{}}
	for lines.Scan() {
		var event claudeEvent
		if finished || input.N == 0 || json.Unmarshal(lines.Bytes(), &event) != nil || event.Type == "" {
			return invocationResult{}, errClaudeStream
		}
		switch {
		case event.Type == "system" && event.Subtype == "init":
			if initialized || !event.validInventory(in) {
				return invocationResult{}, errClaudePolicy
			}
			initialized = true
			if event.Model != "" && !claudeModelName.MatchString(event.Model) {
				return invocationResult{}, errClaudeStream
			}
			result.model = event.Model
		case event.Type == "assistant" || event.Type == "user":
			if !initialized {
				return invocationResult{}, errClaudeStream
			}
			if err := evidence.observe(event, in); errors.Is(err, errClaudeActivation) {
				result.activationErr = err
			} else if err != nil {
				return invocationResult{}, err
			}
		case event.Type == "result":
			if !initialized || event.IsError == nil || *event.IsError || event.Subtype != "success" || event.Result == nil {
				return invocationResult{}, errClaudeStream
			}
			if len(*event.Result) > maxFileBytes || (in.role == judge && len(*event.Result) > 64<<10) {
				return invocationResult{}, errClaudeStream
			}
			result.answer = *event.Result
			finished = true
		}
	}
	if lines.Err() != nil || input.N == 0 || !finished {
		return invocationResult{}, errClaudeStream
	}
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
	Model   string           `json:"model"`
	Tools   []string         `json:"tools"`
	Skills  []string         `json:"skills"`
	MCP     []jsontext.Value `json:"mcp_servers"`
	Result  *string          `json:"result"`
	IsError *bool            `json:"is_error"`
	Message struct {
		Content jsontext.Value `json:"content"`
	} `json:"message"`
}

func (e claudeEvent) validInventory(in invocation) bool {
	if e.MCP == nil || len(e.MCP) != 0 || e.Tools == nil {
		return false
	}
	if in.role == judge {
		return len(e.Tools) == 0
	}
	for _, tool := range e.Tools {
		if !slices.Contains(solveTools, tool) {
			return false
		}
	}
	for name := range in.skills {
		if !slices.Contains(e.Skills, name) {
			return false
		}
	}
	return len(in.skills) == 0 || slices.Contains(e.Tools, "Skill")
}

// A tool request and its result can arrive in separate events. Keep request
// order even if the client returns several results out of order.
type skillEvidence struct {
	order     []string
	calls     map[string]string
	completed map[string]bool
}

func (s *skillEvidence) observe(e claudeEvent, in invocation) error {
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
			if in.role == judge || !slices.Contains(solveTools, b.Name) {
				return errClaudePolicy
			}
			if b.Name != "Skill" {
				continue
			}
			if b.ID == "" || b.Input.Skill == "" {
				evidenceErr = errClaudeActivation
				continue
			}
			id, owned := in.skills[b.Input.Skill]
			if !owned {
				continue
			}
			if _, dup := s.calls[b.ID]; dup {
				evidenceErr = errClaudeActivation
				continue
			}
			s.calls[b.ID] = id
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
