package skillquality

import (
	"bufio"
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
	"regexp"
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// Reported IDs appear verbatim in the terminal, including context suffixes.
var reportedModel = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,99}$`)

type claudeRunner struct {
	executable string
	input      *cli.Invocation
}

type claudeStderr struct {
	tail         []byte
	unknownModel bool
}

func (s *claudeStderr) Write(data []byte) (int, error) {
	const marker = "unknown model"
	if !s.unknownModel {
		// Keep only enough overlap to recognize a marker split across writes.
		chunk := append(s.tail, bytes.ToLower(data)...)
		s.unknownModel = bytes.Contains(chunk, []byte(marker))
		s.tail = bytes.Clone(chunk[max(0, len(chunk)-len(marker)+1):])
	}
	return len(data), nil
}

var errNoResult = errors.New("Claude Code returned no successful result")

// newClaudeRunner discovers the native executable without starting a session.
func newClaudeRunner() (claudeRunner, error) {
	path, err := exec.LookPath("claude")
	if err != nil || !filepath.IsAbs(path) {
		return claudeRunner{}, diagnostic.WithAdvice(errors.New("Claude Code unavailable"), "install claude on an absolute PATH entry")
	}
	return claudeRunner{executable: path}, nil
}

func (r claudeRunner) run(ctx context.Context, prompt []byte) (response []byte, model string, err error) {
	if r.executable == "" {
		discovered, err := newClaudeRunner()
		if err != nil {
			return nil, "", err
		}
		r.executable = discovered.executable
	}
	parent := os.TempDir()
	if r.input != nil {
		parent, err = outsideReviewTemp(parent, *r.input)
		if err != nil {
			return nil, "", err
		}
	}
	dir, err := os.MkdirTemp(parent, "acr-review-*")
	if err != nil {
		return nil, "", diagnostic.WithAdvice(errors.New("cannot create the temporary Claude Code working directory"), "check the temporary directory permissions")
	}
	defer func() {
		if cleanupErr := os.RemoveAll(dir); cleanupErr != nil {
			response, model, err = nil, "", errors.Join(err, diagnostic.WithAdvice(errors.New("cannot remove the temporary Claude Code working directory"), "check temporary directory permissions"))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.executable, "-p", "--restricted", "--tools", "",
		"--strict-mcp-config", "--mcp-config", `{"mcpServers":{}}`, "--setting-sources", "",
		"--no-session-persistence", "--output-format", "stream-json", "--verbose")
	if r.input != nil && r.input.SkillReviewModel != "" {
		cmd.Args = append(cmd.Args, "--model", r.input.SkillReviewModel)
	}
	cmd.Dir = dir
	// Keep the schema in the prompt so the native session needs no output tool.
	cmd.Stdin = io.MultiReader(strings.NewReader("Return one JSON object matching the following schema, without Markdown.\n"),
		bytes.NewReader(reviewSchema), strings.NewReader("\n"), bytes.NewReader(prompt))
	cmd.WaitDelay = time.Second
	var stderr claudeStderr
	cmd.Stderr = &stderr
	// Own the pipe so cancellation also interrupts reads if a descendant holds stdout.
	stdout, writer, err := os.Pipe()
	if err != nil {
		return nil, "", diagnostic.WithAdvice(errors.New("cannot open Claude Code output pipe"), "check available file descriptors")
	}
	defer stdout.Close()
	stop := context.AfterFunc(ctx, func() { stdout.Close() })
	defer stop()
	cmd.Stdout = writer
	err = cmd.Start()
	writer.Close()
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", diagnostic.WithAdvice(errors.New("cannot start Claude Code"), "check the native installation")
	}
	response, model, err = readClaudeReview(stdout)
	if err != nil && !errors.Is(err, errNoResult) {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		cancel()
	}
	waitErr := cmd.Wait()
	if errors.Is(err, errNoResult) {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		if stderr.unknownModel {
			return nil, "", diagnostic.WithAdvice(errors.New("Claude Code reported an unknown model"), "choose an available --model or omit --model to use the default")
		}
		if waitErr != nil {
			err = errors.New("Claude Code exited unsuccessfully")
		}
		return nil, "", diagnostic.WithAdvice(err, "check the runner configuration and CLI compatibility")
	}
	if err != nil {
		return nil, "", err
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	// ErrWaitDelay means the runner exited successfully but a pipe stayed open.
	if waitErr != nil && !errors.Is(waitErr, exec.ErrWaitDelay) {
		return nil, "", diagnostic.WithAdvice(errors.New("Claude Code exited unsuccessfully"), "check the native login, restricted mode support and model availability")
	}
	return response, model, nil
}

func outsideReviewTemp(parent string, input cli.Invocation) (string, error) {
	tempError := diagnostic.WithAdvice(errors.New("cannot use the temporary directory for an isolated Claude Code review"), "set TMPDIR (TMP or TEMP on Windows) to an accessible directory outside the project, the skill, and any Git checkout")
	parent, err := filepath.Abs(parent)
	if err != nil {
		return "", tempError
	}
	parent, err = filepath.EvalSymlinks(parent)
	if err != nil {
		return "", tempError
	}
	projectDir, err := filepath.Abs(projectPath(".", input.ProjectDirectory))
	if err != nil {
		return "", tempError
	}
	projectDir, err = filepath.EvalSymlinks(projectDir)
	if err != nil {
		return "", tempError
	}
	project, err := os.Stat(projectDir)
	if err != nil {
		return "", tempError
	}
	skill, err := skillFile(input.ProjectDirectory, input.SkillPath)
	if err != nil {
		return "", tempError
	}
	skillDir, err := os.Stat(filepath.Dir(skill))
	if err != nil {
		return "", tempError
	}
	// Compare filesystem identities so aliases and case-insensitive paths
	// cannot hide an input directory in the temp ancestry.
	for dir := parent; ; dir = filepath.Dir(dir) {
		info, err := os.Stat(dir)
		if err != nil || os.SameFile(info, project) || os.SameFile(info, skillDir) {
			return "", tempError
		}
		// Refuse any marker, including a linked worktree's .git file,
		// without opening Git metadata.
		if _, err := os.Lstat(filepath.Join(dir, ".git")); !errors.Is(err, os.ErrNotExist) {
			return "", tempError
		}
		if dir == filepath.Dir(dir) {
			return parent, nil
		}
	}
}

func readClaudeReview(stdout io.Reader) ([]byte, string, error) {
	const maxStreamBytes = 2 << 20
	input := &io.LimitedReader{R: stdout, N: maxStreamBytes + 1}
	lines := bufio.NewScanner(input)
	lines.Buffer(nil, maxStreamBytes)
	var model string
	var response []byte
	for lines.Scan() {
		var event struct {
			Type    string           `json:"type"`
			Subtype string           `json:"subtype"`
			Model   string           `json:"model"`
			Tools   []jsontext.Value `json:"tools"`
			MCP     []jsontext.Value `json:"mcp_servers"`
			IsError *bool            `json:"is_error"`
			Result  string           `json:"result"`
		}
		if input.N == 0 || response != nil || json.Unmarshal(lines.Bytes(), &event) != nil || event.Type == "" {
			return nil, "", fmt.Errorf("%w: malformed or oversized Claude Code event stream", errInvalidResponse)
		}
		switch {
		case event.Type == "system" && event.Subtype == "init":
			if model != "" || !reportedModel.MatchString(event.Model) || event.Tools == nil || len(event.Tools) != 0 || event.MCP == nil || len(event.MCP) != 0 {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code did not confirm a single tool-less session with empty MCP inventory"), "check restricted mode support")
			}
			model = event.Model
		case event.Type == "result":
			if model == "" {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code omitted its restricted session inventory"), "check CLI compatibility")
			}
			if event.Subtype != "success" || event.IsError == nil || *event.IsError {
				return nil, "", diagnostic.WithAdvice(errors.New("Claude Code reported an unsuccessful review"), "check native login and model availability")
			}
			response = []byte(event.Result)
			if len(response) > maxResponseBytes || !jsontext.Value(response).IsValid() || jsontext.Value(response).Kind() != '{' {
				return nil, "", fmt.Errorf("%w: expected a bounded JSON review object", errInvalidResponse)
			}
		}
	}
	if lines.Err() != nil || input.N == 0 {
		return nil, "", fmt.Errorf("%w: incomplete or oversized Claude Code stream", errInvalidResponse)
	}
	if response == nil {
		return nil, "", errNoResult
	}
	return response, model, nil
}
