// Package commandline renders operator commands with their project scope.
package commandline

import "strings"

// Project renders an executable ACR suggestion. Agents is the selection the
// proposed command needs; a nil selection uses the project's configured agents.
func Project(project string, agents []string, command string, args ...string) string {
	return Executable("acr", project, agents, command, args...)
}

// Executable renders a project command for a configured ACR binary.
func Executable(executable, project string, agents []string, command string, args ...string) string {
	var words strings.Builder
	words.WriteString(ShellQuote(executable))
	words.WriteByte(' ')
	words.WriteString(ShellQuote(command))
	add := func(word string) {
		words.WriteByte(' ')
		words.WriteString(ShellQuote(word))
	}
	for _, arg := range args {
		add(arg)
	}
	for _, agent := range agents {
		add("--agent")
		add(agent)
	}
	if project == "" {
		project = "."
	}
	if strings.HasPrefix(project, "-") {
		add("--project=" + project)
	} else {
		add("--project")
		add(project)
	}
	return words.String()
}

// ShellQuote quotes one argument for a POSIX shell command string.
func ShellQuote(value string) string {
	if value != "" && value[0] != '~' && value[0] != '#' && !strings.ContainsAny(value, " \t\r\n'\"\\$`;&|<>()*?[]{}!") {
		return value
	}
	return SingleQuote(value)
}

// SingleQuote renders a literal shell word, including in command position.
func SingleQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
