// Package skillquality implements the read-only skill authoring commands.
package skillquality

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/commandline"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/setup"
)

const maxSkillBytes = 256 << 10

// NewApplication adds skill authoring commands without changing project commands.
func NewApplication(next cli.Application) cli.Application {
	return application{next: next}
}

type application struct {
	next   cli.Application
	runner reviewRunner
}

func (app application) Execute(ctx context.Context, invocation cli.Invocation) (cli.Result, error) {
	switch invocation.Command {
	case cli.CommandReview:
		switch invocation.SkillReviewRunner {
		case "":
			return listReviewRunners(invocation), nil
		case "claude", "claude-code", "codex", "cursor", "antigravity", "grok", "copilot":
		default:
			return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("unsupported review runner\nchoose a runner listed by acr review")
		}
	case cli.CommandLint:
	default:
		return app.next.Execute(ctx, invocation)
	}
	if invocation.SkillPath == "" {
		return app.executeProject(ctx, invocation)
	}
	result, err := app.executeSkill(ctx, invocation, nil)
	if failure, ok := err.(*cli.Error); ok && invocation.Command == cli.CommandReview && !errors.Is(err, context.Canceled) {
		retry := "after resolving the error, retry: " + cli.RecoveryCommand(ctx, cli.CommandReview, nil)
		if failure.TextMessage == "" {
			failure.TextMessage = diagnostic.AdviceText(failure.Cause)
		}
		if failure.TextMessage == "" {
			failure.TextMessage = diagnostic.Escape(failure.Message)
		}
		failure.TextMessage += "\n" + retry
		failure.Message += "; " + retry
	}
	if result.Value != nil {
		result.Message = renderSkillRows([]skillRow{newSkillRow(invocation.SkillPath, result, err)})
	}
	return result, err
}

func (app application) executeSkill(ctx context.Context, invocation cli.Invocation, project *os.Root) (cli.Result, error) {
	var scoped *os.Root
	if project != nil {
		var err error
		scoped, err = openProjectSkill(project, invocation.SkillPath)
		if err != nil {
			return cli.Result{}, skillReadError(invocation.SkillPath, err)
		}
		defer scoped.Close()
	}
	if invocation.Command == cli.CommandLint {
		return lintSkill(invocation, scoped, project)
	}
	runner := app.runner
	if runner == nil {
		switch invocation.SkillReviewRunner {
		case "codex":
			runner = codexRunner{input: &invocation}
		case "claude", "claude-code":
			runner = claudeRunner{input: &invocation}
		default:
			runner = agentRunner{input: &invocation}
		}
	}
	return reviewOne(ctx, invocation, runner, scoped)
}

func listReviewRunners(invocation cli.Invocation) cli.Result {
	runners := []string{}
	for _, agent := range setup.SupportedAgents() {
		if _, err := lookupReviewExecutable(agent); err == nil {
			runners = append(runners, agent)
		}
	}
	example := "AGENT"
	if len(runners) > 0 {
		example = runners[0]
	}
	var operands []string
	if invocation.SkillPath != "" {
		operands = []string{invocation.SkillPath}
	}
	selection := "Run " + commandline.Retry(invocation.ProjectDirectory, "review", []string{"--runner", example}, operands) + "."
	instructions := selection
	message := "Detected review runners: " + strings.Join(runners, ", ") + "\n" + selection
	if len(runners) == 0 {
		instructions = "Install a native agent CLI on an absolute PATH entry. " + selection
		message = "No supported runners detected. " + instructions
	}
	if !slices.Contains(runners, "cursor") {
		if _, err := absoluteExecutable("agent"); err == nil {
			const hint = " If agent is your Cursor CLI, select --runner cursor."
			message += hint
			instructions += hint
		}
	}
	return cli.Result{Message: message, Value: struct {
		Runners      []string `json:"runners"`
		Instructions string   `json:"instructions"`
	}{runners, instructions}}
}

func refusal(exit int, code, message string, cause error) error {
	return cli.NewActionableError(cli.Error{ExitCode: exit, Code: code, Message: message, Cause: cause})
}

// adviceRefusal puts the remedy on its own text line and joins it with "; " in Message.
func adviceRefusal(exit int, code, message, advice string, cause error) error {
	return cli.NewActionableError(cli.Error{ExitCode: exit, Code: code, Message: message + "; " + advice, TextMessage: diagnostic.Escape(message) + "\n" + diagnostic.Escape(advice), Cause: cause})
}

func projectPath(project, path string) string {
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(project, path)
}

func skillFile(project, path string) (string, error) {
	path, err := filepath.Abs(projectPath(project, path))
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		path = filepath.Join(path, "SKILL.md")
	}
	if filepath.Base(path) != "SKILL.md" {
		return "", errors.New("expected a file named SKILL.md or its directory")
	}
	// Canonicalize the directory, but do not allow a symlink to substitute
	// the entry point or change the base used for its relative references.
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, "SKILL.md"), nil
}

func openProjectSkill(project *os.Root, path string) (*os.Root, error) {
	dir := filepath.Dir(filepath.FromSlash(path))
	// Manifest skill directories cannot be symlinks. Check each component
	// inside the project root, which also confines opens if the tree changes.
	prefix := "."
	for _, component := range strings.Split(filepath.ToSlash(dir), "/") {
		prefix = filepath.Join(prefix, component)
		info, err := project.Lstat(prefix)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			return nil, errors.New("expected a skill directory without symbolic links")
		}
	}
	return project.OpenRoot(dir)
}

func readSkill(root *os.Root, path string) ([]byte, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("SKILL.md must be a regular file, not a symlink or special file")
	}
	file, err := openSkill(root, path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return nil, diagnostic.WithAdvice(errors.New("SKILL.md changed while opening"), "retry with a stable input file")
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSkillBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSkillBytes {
		return nil, fmt.Errorf("SKILL.md exceeds %d bytes", maxSkillBytes)
	}
	if !utf8.Valid(data) {
		return nil, errors.New("SKILL.md must be UTF-8")
	}
	return data, nil
}

func skillReadError(path string, err error) error {
	// Do not render untrusted filenames, filesystem paths or parser buffers raw.
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return adviceRefusal(cli.ExitOperational, "skill_read_failed",
		fmt.Sprintf("cannot read skill %s (%s)", cli.DiagnosticToken(path), cli.DiagnosticToken(err.Error())),
		"supply an accessible UTF-8 SKILL.md or its directory", err)
}
