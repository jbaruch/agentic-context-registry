package skillquality

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

var errExecutableUnavailable = errors.New("unavailable")

func absoluteExecutable(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return "", diagnostic.WithAdvice(fmt.Errorf("%s %w", name, errExecutableUnavailable), "install "+name+" and add its directory to PATH using an absolute path")
	}
	return path, nil
}

func runNativeReview(ctx context.Context, input *cli.Invocation, review agentReview, executable string, args []string, prompt []byte, usage *runnerUsage) (response []byte, model string, err error) {
	name := review.runner
	parent := os.TempDir()
	if input != nil {
		parent, err = outsideReviewTemp(parent, *input)
		if err != nil {
			return nil, "", err
		}
	}
	dir, err := os.MkdirTemp(parent, "acr-review-*")
	if err != nil {
		return nil, "", diagnostic.WithAdvice(errors.New("cannot create the temporary review working directory"), "check the temporary directory permissions")
	}
	defer func() {
		if cleanupErr := os.RemoveAll(dir); cleanupErr != nil {
			response, model, err = nil, "", errors.Join(err, diagnostic.WithAdvice(errors.New("cannot remove the temporary review working directory"), "check temporary directory permissions"))
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, executable, args...)
	configureReviewGroup(cmd)
	cmd.Dir = dir
	if name == "cursor" {
		// Scope the trust marker and CLI approval settings to this session.
		cmd.Dir = filepath.Join(dir, "workspace")
		if err := os.Mkdir(cmd.Dir, 0700); err != nil {
			return nil, "", diagnostic.WithAdvice(errors.New("cannot create Cursor workspace"), "check the temporary directory permissions")
		}
		data := filepath.Join(dir, "cursor")
		if err := copyCursorTeam(data); err != nil {
			return nil, "", err
		}
		cmd.Env = append(cmd.Environ(), "CURSOR_DATA_DIR="+data, "CURSOR_CONFIG_DIR="+data)
	}
	// Keep the schema in the prompt so the native session needs no output tool.
	message := "Return one JSON object matching the following schema, without Markdown.\n" + string(reviewSchema) + "\n" + string(prompt)
	if name == "copilot" {
		// Encode file mentions inside JSON strings before Copilot expands @paths.
		message = strings.ReplaceAll(message, "@", `\u0040`)
	}
	if name == "antigravity" {
		payload, err := json.Marshal(map[string]any{"event": "user", "message": map[string]string{"content": message}})
		if err != nil {
			return nil, "", err
		}
		cmd.Stdin = bytes.NewReader(append(payload, '\n'))
	} else {
		cmd.Stdin = strings.NewReader(message)
	}
	if name == "grok" {
		cmd.Env = cmd.Environ()
		for _, host := range []string{"CURSOR", "CLAUDE"} {
			for _, source := range []string{"RULES", "SKILLS", "MCPS", "HOOKS", "AGENTS"} {
				cmd.Env = append(cmd.Env, "GROK_"+host+"_"+source+"_ENABLED=0")
			}
		}
	}
	if name == "copilot" {
		cmd.Env = append(cmd.Environ(), "COPILOT_ALLOW_ALL=false", "COPILOT_ASSISTED_APPROVAL=false", "COPILOT_PLUGIN_DIR_ONLY=true")
		if err := disableCopilotMCP(ctx, cmd); err != nil {
			return nil, "", err
		}
	}
	cmd.WaitDelay = time.Second
	// Own the pipe so cancellation also interrupts reads if a descendant holds stdout.
	stdout, writer, err := os.Pipe()
	if err != nil {
		return nil, "", diagnostic.WithAdvice(errors.New("cannot open review output pipe"), "check available file descriptors")
	}
	defer stdout.Close()
	stop := context.AfterFunc(ctx, func() { stdout.Close() })
	defer stop()
	var stderr reviewStderr
	cmd.Stderr = &stderr
	cmd.Stdout = writer
	err = cmd.Start()
	writer.Close()
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", diagnostic.WithAdvice(errors.New("cannot start "+name), "check the native installation")
	}
	response, model, err = readAgentReview(stdout, review, usage)
	// Stop before Wait, even if the group leader has already exited.
	if errors.Is(err, errStreamLimit) || stopsReview(err) {
		if stopErr := cmd.Cancel(); stopErr != nil && !errors.Is(stopErr, os.ErrProcessDone) {
			err = errors.Join(err, stopErr)
		}
	}
	waitErr := cmd.Wait()
	if stopsReview(err) {
		return nil, "", err
	}
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	// A descendant holding stderr or a stream ACR cut short gives no native exit diagnosis.
	if errors.Is(waitErr, exec.ErrWaitDelay) || errors.Is(err, errStreamLimit) && cmd.ProcessState.ExitCode() < 0 {
		waitErr = nil
	}
	if waitErr != nil || err != nil {
		return nil, "", nativeFailure(name, stderr.failure, err, waitErr)
	}
	return response, model, nil
}

func nativeFailure(name string, stderr attemptFailure, streamErr, waitErr error) error {
	cause, _ := errors.AsType[attemptFailure](streamErr)
	if waitErr != nil && (cause == "" || cause == errAgentFailed) {
		cause = stderr
	}
	advice := map[attemptFailure]string{
		errAgentFailed:          "check native login and model availability, including quota",
		"quota exhausted":       "quota is used up. Choose another --runner or wait for the quota to reset",
		"authentication failed": "sign in to the native CLI and try again",
		"unknown model":         "choose an available --model or omit --model to use the default",
	}[cause]
	if advice == "" {
		if waitErr == nil {
			return streamErr
		}
		if detail, ok := errors.AsType[*diagnostic.AdviceError](streamErr); ok {
			streamErr = detail.Diagnosis
		}
		if streamErr != nil {
			// The exit is the failure. Only show what was wrong with the output.
			waitErr = fmt.Errorf("%w\n%v", waitErr, streamErr)
		}
		return diagnostic.WithAdvice(fmt.Errorf("%s exited unsuccessfully: %w", name, waitErr), "check the native account, model and CLI compatibility")
	}
	if waitErr != nil {
		return diagnostic.WithAdvice(fmt.Errorf("%s: %w (%w)", name, cause, waitErr), advice)
	}
	return diagnostic.WithAdvice(fmt.Errorf("%s: %w", name, cause), advice)
}

// Cursor reads cli-config.json from the first configured location. Carry only
// the explicit team selection into the private configuration used for review.
func copyCursorTeam(destination string) error {
	dir := os.Getenv("CURSOR_CONFIG_DIR")
	if strings.TrimSpace(dir) == "" {
		if xdg := os.Getenv("XDG_CONFIG_HOME"); strings.TrimSpace(xdg) != "" {
			dir = filepath.Join(xdg, "cursor")
		} else {
			home, err := os.UserHomeDir()
			if err != nil {
				return diagnostic.WithAdvice(errors.New("cannot locate Cursor cli-config.json"), "set CURSOR_CONFIG_DIR to the Cursor configuration directory")
			}
			dir = filepath.Join(home, ".cursor")
		}
	}
	const filename = "cli-config.json"
	source, err := os.ReadFile(filepath.Join(dir, filename))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return diagnostic.WithAdvice(diagnostic.WithContext("cannot read Cursor cli-config.json", diagnostic.FilesystemCause(err)), "check Cursor configuration permissions")
	}
	var config struct {
		AuthInfo struct {
			ActiveTeamID int64 `json:"activeTeamId"`
		} `json:"authInfo"`
	}
	if err := json.Unmarshal(source, &config); err != nil {
		return diagnostic.WithAdvice(errors.New("cannot read the active team from Cursor cli-config.json"), "check the Cursor CLI configuration and team selection")
	}
	if config.AuthInfo.ActiveTeamID <= 0 {
		return nil
	}
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	if err := os.Mkdir(destination, 0700); err != nil {
		return diagnostic.WithAdvice(diagnostic.WithContext("cannot create the isolated Cursor configuration directory", diagnostic.FilesystemCause(err)), "check temporary directory permissions")
	}
	if err := os.WriteFile(filepath.Join(destination, filename), data, 0600); err != nil {
		return diagnostic.WithAdvice(diagnostic.WithContext("cannot write isolated Cursor cli-config.json", diagnostic.FilesystemCause(err)), "check temporary directory permissions")
	}
	return nil
}

// Keep only the overlap needed to recognize a diagnostic across writes.
type reviewStderr struct {
	tail    string
	failure attemptFailure
}

func (s *reviewStderr) Write(p []byte) (int, error) {
	if s.failure == "quota exhausted" {
		return len(p), nil
	}
	text := s.tail + string(p)
	if cause := classifyNativeFailure(text); cause != errAgentFailed && (s.failure == "" || cause != "authentication failed") {
		s.failure = cause
	}
	const overlap = len("access token could not be refreshed") - 1
	s.tail = strings.Clone(text[max(0, len(text)-overlap):])
	return len(p), nil
}

// Classify native diagnostics only. Assistant answers can quote these messages.
func classifyNativeFailure(text string) attemptFailure {
	text = strings.ToLower(text)
	switch {
	case strings.Contains(text, "quota exceeded"), strings.Contains(text, "quota exhausted"),
		strings.Contains(text, "exceeded your quota"), strings.Contains(text, "exceeded your monthly quota"),
		strings.Contains(text, "insufficient_quota"), strings.Contains(text, "rate limit"), strings.Contains(text, "usage limit"),
		strings.Contains(text, "credits required"), strings.Contains(text, "billing error"):
		return "quota exhausted"
	case strings.Contains(text, "unknown model"), strings.Contains(text, "model not found"), strings.Contains(text, "invalid model selection"),
		strings.Contains(text, "model is not supported"):
		return "unknown model"
	case strings.Contains(text, "not logged in") || strings.Contains(text, "authentication failed") ||
		strings.Contains(text, "authentication failure") || strings.Contains(text, "unauthorized") ||
		strings.Contains(text, "access token could not be refreshed"):
		return "authentication failed"
	}
	return errAgentFailed
}

func outsideReviewTemp(parent string, input cli.Invocation) (string, error) {
	tempError := diagnostic.WithAdvice(errors.New("cannot use the temporary directory for an isolated skill review"), "set TMPDIR (TMP or TEMP on Windows) to an accessible directory outside the project, the skill, and any Git checkout")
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
