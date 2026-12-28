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
	"strings"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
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
		case "claude":
		default:
			return cli.Result{}, cli.Error{ExitCode: cli.ExitUsage, Code: "usage", Actionable: true}.WithMessage("unsupported review runner\nuse --runner claude")
		}
	case cli.CommandLint:
	default:
		return app.next.Execute(ctx, invocation)
	}
	if invocation.SkillPath == "" {
		return app.executeProject(ctx, invocation)
	}
	result, err := app.executeSkill(ctx, invocation, nil, 1, 1)
	if result.Value != nil {
		result.Message = renderSkillRows([]skillRow{newSkillRow(invocation.SkillPath, result, err)})
	}
	return result, err
}

func (app application) executeSkill(ctx context.Context, invocation cli.Invocation, project *os.Root, index, total int) (cli.Result, error) {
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
		if scoped == nil {
			return executeLint(invocation)
		}
		return lintSkill(invocation, scoped)
	}
	return reviewOne(ctx, invocation, app.runner, scoped, index, total)
}

func skillCommand(input cli.Invocation) string {
	cmd := "acr " + string(input.Command)
	if input.SkillPath != "" {
		cmd += " " + cli.PathArgument(input.SkillPath)
	}
	if input.Command == cli.CommandReview {
		cmd += " --runner claude"
	}
	if input.ProjectDirectory != "" && input.ProjectDirectory != "." {
		cmd += " --project " + cli.PathArgument(input.ProjectDirectory)
	}
	if input.SkillPackageRoot != "" {
		cmd += " --root " + cli.PathArgument(input.SkillPackageRoot)
	}
	if input.SkillMaxLines > 0 {
		cmd += fmt.Sprintf(" --max-lines %d", input.SkillMaxLines)
	}
	if input.Output == cli.OutputJSON {
		cmd += " --json"
	}
	return cmd
}

func listReviewRunners(input cli.Invocation) cli.Result {
	selection := "No review ran. To review all project skills, run " + skillCommand(input)
	if input.SkillPath != "" {
		selection = "No review ran. To review only " + cli.DiagnosticToken(input.SkillPath) + ", run " + skillCommand(input)
	}
	instructions := "Install Claude Code and make claude available on PATH. " + selection
	runners := []string{}
	message := instructions
	if _, err := newClaudeRunner(); err == nil {
		runners = append(runners, "claude")
		instructions = selection
		message = "Detected review runners: claude\n" + selection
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
