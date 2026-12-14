package cli

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The README command fence is tagged non-executable, so the command harness
// never reads it and a shipped command can go unlisted. Bind it to the same
// usage lines the safety matrix derives its rows from.
func TestReadmeCommandFenceMatchesCommandSurface(t *testing.T) {
	t.Parallel()

	root := docsRepositoryRoot(t)
	bases := map[string]bool{}
	for _, command := range commandOrder {
		for _, usage := range strings.Split(commandSpecs[command].usage, "\n") {
			base := commandWords(usage)
			if base == "" {
				t.Fatalf("command %q usage %q has no command words", command, usage)
			}
			bases[base] = true
		}
	}

	commands, err := readmeCommandFence(readDocsFile(t, filepath.Join(root, "README.md")))
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, line := range commands {
		base := longestCommandBase(bases, line)
		if base == "" {
			t.Errorf("README command fence lists unknown command %q", line)
			continue
		}
		listed[base] = true
	}
	assertStringSet(t, "README command fence commands", listed, bases)
}

func readmeCommandFence(readme string) ([]string, error) {
	lines := strings.Split(readme, "\n")
	index := 0
	for ; index < len(lines) && lines[index] != "## CLI"; index++ {
	}
	if index == len(lines) {
		return nil, errors.New("README.md lacks a ## CLI section")
	}
	width := 0
	for index++; index < len(lines); index++ {
		line := lines[index]
		opening := strings.TrimLeft(line, " ")
		if len(line)-len(opening) > 3 {
			continue
		}
		info := strings.TrimLeft(opening, "`")
		width = len(opening) - len(info)
		if width >= 3 && !strings.ContainsRune(info, '`') {
			break
		}
	}
	if index == len(lines) {
		return nil, errors.New("README.md ## CLI section has no command fence")
	}
	var commands []string
	for index++; index < len(lines); index++ {
		line := lines[index]
		closing := strings.TrimLeft(line, " ")
		rest := strings.TrimLeft(closing, "`")
		if len(line)-len(closing) <= 3 && len(closing)-len(rest) >= width && strings.Trim(rest, " \t") == "" {
			break
		}
		if command := strings.TrimSpace(line); command != "" {
			commands = append(commands, command)
		}
	}
	if index == len(lines) {
		return nil, errors.New("README.md ## CLI command fence is unterminated")
	}
	if len(commands) == 0 {
		return nil, errors.New("README.md ## CLI command fence is empty")
	}
	return commands, nil
}

// commandWords keeps a usage line's leading literal command words, dropping the
// first placeholder or flag, so "acr resume SOURCE [--dry-run]" becomes
// "acr resume" and "acr migrate tessl-plugin [PATH]" keeps both words.
func commandWords(usage string) string {
	word := regexp.MustCompile(`^[a-z][a-z-]*$`)
	var words []string
	for _, field := range strings.Fields(usage) {
		if !word.MatchString(field) {
			break
		}
		words = append(words, field)
	}
	return strings.Join(words, " ")
}

// longestCommandBase resolves a fence line to its usage base, preferring the
// longest match so "acr migrate tessl" cannot claim "acr migrate tessl-plugin".
func longestCommandBase(bases map[string]bool, line string) string {
	longest := ""
	for base := range bases {
		if line != base && !strings.HasPrefix(line, base+" ") {
			continue
		}
		if len(base) > len(longest) {
			longest = base
		}
	}
	return longest
}
