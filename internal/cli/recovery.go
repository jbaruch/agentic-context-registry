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
	var operands []string
	if command == line.command && len(line.operands) > 0 {
		operands = append([]string{"--"}, line.operands...)
	}
	return formatRecovery(args, line.project, operands)
}

// RecoveryProject returns the project resolved by the runner before dispatch.
// Direct application callers supply their own project directory.
func RecoveryProject(ctx context.Context, project string) string {
	if line, ok := ctx.Value(commandLineKey{}).(commandLine); ok && line.project != "" {
		return line.project
	}
	return project
}

// ProjectCommand formats a suggested operation for one selected project.
func ProjectCommand(project string, command Command, operands ...string) string {
	return formatRecovery(append([]string{"acr", string(command)}, operands...), project, nil)
}

func formatRecovery(args []string, project string, trailing []string) string {
	for i, word := range args {
		args[i] = recoveryWord(word, false)
	}
	if strings.HasPrefix(project, "-") {
		args = append(args, "--project="+recoveryWord(project, false))
	} else if project != "" {
		args = append(args, "--project", recoveryWord(project, true))
	}
	for _, word := range trailing {
		args = append(args, recoveryWord(word, false))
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
