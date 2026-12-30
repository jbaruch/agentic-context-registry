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

// ReviewSelectionCommand keeps the original scope when discovery suggests a runner.
func ReviewSelectionCommand(ctx context.Context, runner string) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
	return line.withReviewRunner(runner)
}

func (line commandLine) withReviewRunner(runner string) string {
	line.options = append([][]string{{"--runner", runner}}, line.options...)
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
	projectArg := -1
	if strings.HasPrefix(line.project, "-") {
		args = append(args, "--project="+line.project)
	} else if line.project != "" {
		args = append(args, "--project", line.project)
		projectArg = len(args) - 1
	}
	if command == line.command && len(line.operands) > 0 {
		args = append(args, "--")
		args = append(args, line.operands...)
	}
	for i, word := range args {
		args[i] = recoveryWord(word, i == projectArg)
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
