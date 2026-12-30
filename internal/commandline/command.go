// Package commandline renders operator commands with their project scope.
package commandline

import (
	"fmt"
	"strings"
	"unicode"
)

// Project renders an executable ACR suggestion. Agents is the selection the
// proposed command needs; a nil selection uses the project's configured agents.
func Project(project string, agents []string, command string, args ...string) string {
	return Executable("acr", project, agents, command, args...)
}

// Executable renders a project command for a configured ACR binary.
func Executable(executable, project string, agents []string, command string, args ...string) string {
	words := append([]string{executable, command}, args...)
	for _, agent := range agents {
		words = append(words, "--agent", agent)
	}
	return render(project, words, nil)
}

// Retry renders a parsed invocation, keeping positional operands after the option terminator.
func Retry(project, command string, options, operands []string) string {
	return render(project, append([]string{"acr", command}, options...), operands)
}

func render(project string, words, operands []string) string {
	if project == "" {
		project = "."
	}
	if strings.HasPrefix(project, "-") {
		words = append(words, "--project="+project)
	} else {
		words = append(words, "--project", project)
	}
	if len(operands) > 0 {
		words = append(words, "--")
		words = append(words, operands...)
	}
	for i, word := range words {
		words[i] = displayWord(word)
	}
	return strings.Join(words, " ")
}

// Keep terminal control bytes out of displayed retry commands.
func displayWord(value string) string {
	if strings.IndexFunc(value, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		var out strings.Builder
		out.WriteString("$'")
		for i := 0; i < len(value); i++ {
			fmt.Fprintf(&out, `\%03o`, value[i])
		}
		out.WriteByte('\'')
		return out.String()
	}
	return ShellQuote(value)
}

// ShellQuote quotes an argument for a generated POSIX shell script.
func ShellQuote(value string) string {
	if value != "" && !strings.ContainsRune("~#=", rune(value[0])) && !strings.ContainsAny(value, " \t\r\n'\"\\$`;&|<>()*?[]{}!") {
		return value
	}
	return SingleQuote(value)
}

// SingleQuote renders a literal shell word, including in command position.
func SingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
