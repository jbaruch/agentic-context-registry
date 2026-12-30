package cli

import (
	"context"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/commandline"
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

func (line commandLine) recoveryCommand(command Command, agents []string) string {
	var args []string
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
	if command == line.command {
		operands = line.operands
	}
	return commandline.Retry(line.project, string(command), args, operands)
}
