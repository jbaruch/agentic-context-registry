package skillquality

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
	"strings"
	"time"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

func absoluteExecutable(name string) (string, error) {
	path, err := exec.LookPath(name)
	if err != nil || !filepath.IsAbs(path) {
		return "", diagnostic.WithAdvice(errors.New(name+" unavailable"), "install "+name+" on an absolute PATH entry")
	}
	return path, nil
}

func runNativeReview(ctx context.Context, input *cli.Invocation, name, executable string, args []string, prompt []byte, read func(io.Reader) ([]byte, string, error)) (response []byte, model string, err error) {
	if executable == "" {
		executable, err = absoluteExecutable(name)
		if err != nil {
			return nil, "", err
		}
	}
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
	cmd.Dir = dir
	if name == "cursor" || name == "codex" {
		cmd.Dir = filepath.Join(dir, "workspace")
		if err := os.Mkdir(cmd.Dir, 0700); err != nil {
			return nil, "", diagnostic.WithAdvice(errors.New("cannot create review workspace"), "check the temporary directory permissions")
		}
	}
	if name == "cursor" {
		data := filepath.Join(dir, "cursor")
		if err := copyCursorTeam(data); err != nil {
			return nil, "", err
		}
		cmd.Env = append(cmd.Environ(), "CURSOR_DATA_DIR="+data, "CURSOR_CONFIG_DIR="+data)
	}
	message := string(prompt)
	switch name {
	case "claude":
		cmd.Env = append(cmd.Environ(), "MAX_STRUCTURED_OUTPUT_RETRIES=1")
	case "cursor", "copilot":
		message = "Return one JSON object matching the following schema, without Markdown.\n" + string(reviewSchema) + "\n" + message
	case "codex":
		path := filepath.Join(dir, "schema.json")
		schema, err := codexOutputSchema()
		if err != nil {
			return nil, "", fmt.Errorf("prepare Codex review schema: %w", err)
		}
		if err := os.WriteFile(path, schema, 0600); err != nil {
			return nil, "", diagnostic.WithAdvice(errors.New("cannot write Codex review schema"), "check temporary directory permissions")
		}
		cmd.Args = append(cmd.Args, "--output-schema", path)
	}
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
	response, model, err = read(stdout)
	// A parser rejecting activity must stop the process immediately. At clean
	// EOF, let Wait report the native exit status before classifying the stream.
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		ctxErr := ctx.Err()
		cancel()
		_ = cmd.Wait()
		if ctxErr != nil {
			return nil, "", ctxErr
		}
		return nil, "", nativeFailure(name, stderr.failure, err, nil)
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return nil, "", ctx.Err()
	}
	if err == nil && errors.Is(waitErr, exec.ErrWaitDelay) {
		// A successful runner can leave stderr open in a descendant.
		waitErr = nil
	}
	if waitErr != nil || err != nil {
		return nil, "", nativeFailure(name, stderr.failure, err, waitErr)
	}
	return response, model, nil
}

func nativeFailure(name, cause string, streamErr, waitErr error) error {
	if waitErr == nil && (errors.Is(streamErr, errInvalidResponse) || errors.Is(streamErr, errCodexActivity)) {
		return streamErr
	}
	if errors.Is(streamErr, errQuota) {
		cause = "quota exhausted"
	}
	var advice string
	switch cause {
	case "quota exhausted":
		advice = "quota is used up. Choose another --runner or wait for the quota to reset"
	case "authentication failed":
		advice = "sign in to the native CLI and try again"
	case "unknown model":
		advice = "choose an available --model or omit --model to use the default"
	default:
		if waitErr == nil {
			return streamErr
		}
		cause = "exited unsuccessfully"
		advice = "check the native account, model and CLI compatibility"
	}
	if waitErr != nil {
		return diagnostic.WithAdvice(fmt.Errorf("%s: %s (%w)", name, cause, waitErr), advice)
	}
	return diagnostic.WithAdvice(errors.New(name+": "+cause), advice)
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
	failure string
}

func (s *reviewStderr) Write(p []byte) (int, error) {
	if s.failure == "quota exhausted" {
		return len(p), nil
	}
	text := s.tail + strings.ToLower(string(p))
	switch {
	case strings.Contains(text, "quota exceeded"), strings.Contains(text, "quota exhausted"),
		strings.Contains(text, "exceeded your quota"), strings.Contains(text, "exceeded your monthly quota"),
		strings.Contains(text, "insufficient_quota"):
		s.failure = "quota exhausted"
	case strings.Contains(text, "unknown model"), strings.Contains(text, "model not found"):
		s.failure = "unknown model"
	case s.failure == "" && (strings.Contains(text, "not logged in") || strings.Contains(text, "authentication failed") ||
		strings.Contains(text, "authentication failure") || strings.Contains(text, "unauthorized")):
		s.failure = "authentication failed"
	}
	const overlap = len("exceeded your monthly quota") - 1
	s.tail = strings.Clone(text[max(0, len(text)-overlap):])
	return len(p), nil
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
