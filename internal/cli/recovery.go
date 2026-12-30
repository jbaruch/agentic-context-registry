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

// InstallForUninstall rebuilds ownership for the same project without carrying
// over a preview or lock-only flag that would skip realization.
func InstallForUninstall(ctx context.Context, project string, operand string) string {
	if original, ok := ctx.Value(commandLineKey{}).(commandLine); ok {
		project = original.project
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
