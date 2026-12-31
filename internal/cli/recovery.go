package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

type commandLineKey struct{}
type commandLine struct {
	firstInstall bool
	command      Command
	project      string
	options      [][]string
	operands     []string
	wait         func() error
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

// InitAgentFlags carries the complete agent selection.
func InitAgentFlags(agents []string) []string {
	var args []string
	for _, agent := range agents {
		args = append(args, "--agent", agent)
	}
	return args
}

// WithSetupPolicy keeps the chosen policy when a setup retry bypasses the picker.
func WithSetupPolicy(ctx context.Context, command Command, policy string) context.Context {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	line.firstInstall = command == CommandInstall
	if policy != "" && !slices.ContainsFunc(line.options, func(option []string) bool {
		return option[0] == "--freshness" || strings.HasPrefix(option[0], "--freshness=")
	}) {
		line.options = append(slices.Clone(line.options), []string{"--freshness", policy})
	}
	return context.WithValue(ctx, commandLineKey{}, line)
}

// IsFirstInstall reports whether the install command can save setup and package together.
func IsFirstInstall(ctx context.Context) bool {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	return line.firstInstall
}

// IsInit reports whether the operator ran acr init, including the
// realization init runs after saving a changed selection.
func IsInit(ctx context.Context) bool {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	return line.command == CommandInit
}

// AfterSetupCommand finishes the original operation after applying a setup choice.
// First-install choices already include their own install command.
func AfterSetupCommand(ctx context.Context, command Command) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	switch {
	case line.command == CommandInstall || command == CommandInit:
		return ""
	default:
		return line.recoveryCommand(command, []string{})
	}
}

// SetupRecoveryCommand carries a verified selection through setup and the original install.
func SetupRecoveryCommand(ctx context.Context, agents []string) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	if line.firstInstall {
		return line.recoveryCommand(CommandInstall, agents)
	}
	setup := line.recoveryCommand(CommandInit, agents)
	if line.command != CommandInit {
		apply := line
		apply.options = slices.DeleteFunc(slices.Clone(line.options), func(option []string) bool { return option[0] == "--dry-run" })
		if len(apply.options) != len(line.options) {
			setup += "\nWhen ready to save this selection, run " + apply.recoveryCommand(CommandInit, agents)
		}
	}
	if line.command == CommandInstall {
		setup += "\nThen retry: " + line.recoveryCommand(CommandInstall, agents)
	}
	return setup
}

// InstallAfterSetupCommand retries the original install with the saved setup.
func InstallAfterSetupCommand(ctx context.Context) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	line.options = slices.DeleteFunc(slices.Clone(line.options), func(option []string) bool {
		name, _, _ := strings.Cut(option[0], "=")
		return name == "--freshness"
	})
	return line.recoveryCommand(CommandInstall, []string{})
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
	args = append(args, InitAgentFlags(agents)...)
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
	if (command == CommandInit || command == CommandInstall) && len(agents) > 0 && !slices.Contains(args, "--non-interactive") {
		args = append(args, "--non-interactive")
	}
	if command != line.command {
		line.operands = nil
	}
	return renderProjectCommand(args, line.project, line.operands)
}

// RecoveryProject returns the original project directory for a continuation:
// an absolute path to the same directory that joins relative local paths the
// same way, so it serves both file access and printed commands.
func RecoveryProject(ctx context.Context, fallback string) string {
	if line, ok := ctx.Value(commandLineKey{}).(commandLine); ok && line.project != "" {
		return line.project
	}
	return fallback
}

// GitCommand directs Git to the selected checkout using its own directory option.
func GitCommand(project string, args ...string) string {
	return ProjectCommand("", append([]string{"git", "-C", project}, args...)...)
}

// RealizeCommand selects the recorded owners of native outputs when a project has no configured agents.
func RealizeCommand(project string, agents []string) string {
	words := []string{"acr", "realize"}
	for _, agent := range agents {
		words = append(words, "--agent", agent)
	}
	return ProjectCommand(project, words...)
}

// ProjectCommand quotes a command and its project for use from a shell.
func ProjectCommand(root string, words ...string) string {
	return renderProjectCommand(words, root, nil)
}

func renderProjectCommand(words []string, root string, operands []string) string {
	args := make([]string, 0, len(words)+len(operands)+3)
	for _, word := range words {
		args = append(args, recoveryWord(word, false))
	}
	if strings.HasPrefix(root, "-") {
		args = append(args, recoveryWord("--project="+root, false))
	} else if root != "" {
		args = append(args, "--project", recoveryWord(root, true))
	}
	if len(operands) > 0 {
		args = append(args, "--")
		for _, operand := range operands {
			args = append(args, recoveryWord(operand, false))
		}
	}
	return strings.Join(args, " ")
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
