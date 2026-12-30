package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

type commandLineKey struct{}
type commandLine struct {
	command  Command
	project  string
	cwd      string
	options  [][]string
	operands []string
	wait     func() error
}

// ReportLockWait emits at most one terminal notice during a command.
func ReportLockWait(ctx context.Context) error {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	if line.wait != nil {
		return line.wait()
	}
	return nil
}

// RecoveryCommand carries the caller's arguments to the recovery step. A new
// command inherits only options its own parser accepts. A retry keeps its operands.
func RecoveryCommand(ctx context.Context, command Command, agents []string) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	return line.recoveryCommand(command, agents)
}

// ApplyRecoveryCommand suggests a repair that writes even after a preview.
func ApplyRecoveryCommand(ctx context.Context, project string, command Command, agents []string) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	if line.project == "" {
		line.project = project
	}
	line.options = slices.DeleteFunc(slices.Clone(line.options), func(option []string) bool {
		name, _, _ := strings.Cut(option[0], "=")
		return name == "--dry-run"
	})
	return line.recoveryCommand(command, agents)
}

// RealizeRecoveryCommand retains the effective project and preview mode even
// when realization is invoked by a service or as a step of another command.
func RealizeRecoveryCommand(ctx context.Context, project string, agents []string, dryRun bool) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	if line.project == "" {
		line.project = project
	}
	if dryRun && !slices.ContainsFunc(line.options, func(option []string) bool { return option[0] == "--dry-run" }) {
		line.options = append(slices.Clone(line.options), []string{"--dry-run"})
	}
	return line.recoveryCommand(CommandRealize, agents)
}

// ReviewSelectionCommand keeps the original scope when discovery suggests a runner.
func ReviewSelectionCommand(ctx context.Context, runner string) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	return line.withReviewRunner(runner)
}

func (line commandLine) withReviewRunner(runner string) string {
	if runner != "" {
		line.options = append([][]string{{"--runner", runner}}, line.options...)
	}
	return line.recoveryCommand(CommandReview, nil)
}

func (line commandLine) recoveryCommand(command Command, agents []string) string {
	args := []string{"acr", string(command)}
	for _, agent := range agents {
		args = append(args, "--agent", agent)
	}
	for _, option := range line.options {
		name, _, _ := strings.Cut(option[0], "=")
		if name == "--project" || name == "--agent" && (agents != nil || command != line.command) {
			continue
		}
		if command != line.command {
			if _, _, err := parseFlags(commandSpecs[command], option); err != nil {
				continue
			}
		}
		args = append(args, option...)
	}
	if command == CommandInit && len(agents) > 0 && !slices.Contains(args, "--non-interactive") {
		args = append(args, "--non-interactive")
	}
	if command != line.command {
		line.operands = nil
	}
	return renderProjectCommand(args, line.projectPath(), line.operands)
}

func (line commandLine) projectPath() string {
	if line.cwd == "" {
		return line.project
	}
	if line.project == "." {
		return line.cwd
	}
	// A removed caller can no longer be traversed even to reach its parent.
	if rest, ok := strings.CutPrefix(line.project, "../"); ok {
		if _, err := os.Stat(line.cwd); errors.Is(err, os.ErrNotExist) {
			return strings.TrimSuffix(filepath.Dir(line.cwd), "/") + "/" + rest
		}
	}
	return strings.TrimSuffix(line.cwd, "/") + "/" + line.project
}

// RecoveryProject returns the original project directory for a continuation.
func RecoveryProject(ctx context.Context, fallback string) string {
	if line, ok := ctx.Value(commandLineKey{}).(commandLine); ok && line.project != "" {
		return line.projectPath()
	}
	return fallback
}

// ProjectCommand quotes a command and its project for use from a shell.
func ProjectCommand(root string, words ...string) string {
	return renderProjectCommand(words, root, nil)
}

const noProjectCommand = "restore access to the working directory and retry the original command"

// projectArgument keeps ".." after symlinks meaningful in a copied command.
func projectArgument(root string) ([]string, error) {
	if !filepath.IsAbs(root) {
		var err error
		if filepath.Separator == '/' && root != "" && root != "." {
			var cwd string
			cwd, err = os.Getwd()
			root = strings.TrimSuffix(cwd, "/") + "/" + root
		} else {
			root, err = filepath.Abs(root)
		}
		if err != nil {
			return nil, err
		}
	}
	return []string{"--project", root}, nil
}

func renderProjectCommand(words []string, root string, operands []string) string {
	args := make([]string, 0, len(words)+len(operands)+3)
	for _, word := range words {
		args = append(args, recoveryWord(word, false))
	}
	project, err := projectArgument(root)
	if err != nil {
		return noProjectCommand
	}
	args = append(args, project[0], recoveryWord(project[1], true))
	if len(operands) > 0 {
		args = append(args, "--")
		for _, operand := range operands {
			args = append(args, recoveryWord(operand, false))
		}
	}
	return strings.Join(args, " ")
}

// InstallForUninstall rebuilds ownership for the same project without carrying
// over a preview or lock-only flag that would skip realization.
func InstallForUninstall(ctx context.Context, project string, operand string) string {
	if original, ok := ctx.Value(commandLineKey{}).(commandLine); ok {
		project = original.projectPath()
	}
	line := commandLine{command: CommandInstall, project: project}
	if operand != "" {
		line.operands = []string{operand}
	}
	return line.recoveryCommand(CommandInstall, nil)
}

func UninstallRetry(ctx context.Context, project, source string, dryRun, lockOnly bool) string {
	if line, ok := ctx.Value(commandLineKey{}).(commandLine); ok {
		return line.recoveryCommand(CommandUninstall, nil)
	}
	line := commandLine{command: CommandUninstall, project: project, operands: []string{source}}
	if dryRun {
		line.options = append(line.options, []string{"--dry-run"})
	}
	if lockOnly {
		line.options = append(line.options, []string{"--lock-only"})
	}
	return line.recoveryCommand(CommandUninstall, nil)
}

// Encode control bytes in shell syntax so a path cannot insert a terminal
// escape or another line into an otherwise copyable command.
func recoveryWord(word string, quote bool) string {
	if strings.IndexFunc(word, func(r rune) bool { return !unicode.IsPrint(r) }) < 0 {
		if quote {
			return diagnostic.SingleQuote(word)
		}
		return diagnostic.ShellQuote(word)
	}
	var out strings.Builder
	out.WriteString("$'")
	for i := 0; i < len(word); i++ {
		fmt.Fprintf(&out, `\%03o`, word[i])
	}
	out.WriteString("'")
	return out.String()
}

// AgentProjectCommand scopes a suggested command to the selected adapters.
func AgentProjectCommand(project string, agents []string, command string, args ...string) string {
	words := append([]string{"acr", command}, args...)
	for _, agent := range agents {
		words = append(words, "--agent", agent)
	}
	return ProjectCommand(project, words...)
}

// WithCommand attaches a project-wide recovery command to a diagnostic from
// a validator that has no project directory. The CLI supplies the actual root.
func WithCommand(cause error, remedy, command string, args ...string) error {
	return &projectCommandError{cause: diagnostic.WithAdvice(cause, remedy), command: command, args: args}
}

// WithRealizeRetry repeats realization for the invocation's selected agents.
func WithRealizeRetry(cause error, remedy string) error {
	return &projectCommandError{cause: diagnostic.WithAdvice(cause, remedy), command: "realize", useSelection: true}
}

type projectCommandError struct {
	useSelection bool
	cause        error
	command      string
	args         []string
}

func (e *projectCommandError) Error() string       { return e.cause.Error() }
func (e *projectCommandError) Unwrap() error       { return e.cause }
func (e *projectCommandError) TextMessage() string { return diagnostic.AdviceText(e.cause) }

// errorRecoveryCommand renders a validator’s remedy for this invocation.
func errorRecoveryCommand(err error, project string, agents []string) string {
	var e *projectCommandError
	if !errors.As(err, &e) || e.command == "" {
		return ""
	}
	if !e.useSelection {
		agents = nil
	}
	return AgentProjectCommand(project, agents, e.command, e.args...)
}

// BindProject supplies the checkout for a validation error returned by a project API.
func BindProject(err error, project string) error {
	if command := errorRecoveryCommand(err, project, nil); command != "" {
		return &projectCommandError{cause: diagnostic.WithAdvice(err, command)}
	}
	return err
}
