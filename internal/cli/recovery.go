package cli

import (
	"context"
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
	options  [][]string
	operands []string
}

// RecoveryCommand carries the caller's arguments to the recovery step. A new
// command inherits only options its own parser accepts. A retry keeps its operands.
func RecoveryCommand(ctx context.Context, command Command, agents []string) string {
	line, _ := ctx.Value(commandLineKey{}).(commandLine)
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
	if line.project != "" {
		path := line.project
		if !filepath.IsAbs(path) {
			if cwd, err := os.Getwd(); err == nil {
				// Keep symlink/.. traversal as supplied by the caller.
				if path == "." {
					path = cwd
				} else {
					path = cwd + string(os.PathSeparator) + path
				}
			}
		}
		args = append(args, "--project", path)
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
