package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

type commandLineKey struct{}
type commandLine struct {
	command  Command
	project  string
	options  [][]string
	operands []string
}

// RecoveryCommand carries the caller's arguments to the recovery step. A new
// command inherits only options its own parser accepts. A retry keeps its operands.
func RecoveryCommand(ctx context.Context, command Command, agents []string) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	return line.recoveryCommand(command, agents)
}

// InstallSetupCommand applies the proposed settings even when install was a preview.
func InstallSetupCommand(ctx context.Context, agents []string, sharing bool) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	line.options = slices.DeleteFunc(slices.Clone(line.options), func(option []string) bool {
		return option[0] == "--dry-run"
	})
	if !slices.ContainsFunc(line.options, func(option []string) bool { return option[0] == "--non-interactive" }) {
		line.options = append(line.options, []string{"--non-interactive"})
	}
	if sharing {
		line.options = append([][]string{{"--shared-skills"}}, line.options...)
	}
	return line.recoveryCommand(CommandInit, agents)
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
	return renderProjectCommand(args, line.project, line.operands)
}

// RecoveryProject returns the original project directory for a continuation.
func RecoveryProject(ctx context.Context, fallback string) string {
	if line, ok := ctx.Value(commandLineKey{}).(commandLine); ok && line.project != "" {
		return line.project
	}
	return fallback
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
