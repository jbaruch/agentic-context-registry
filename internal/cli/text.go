package cli

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// Keep quoted paths, diagnostic values, and commands intact when breaking prose.
var proseBreaks = regexp.MustCompile(`"(?:[^"\\\n]|\\.)*"|\B'[^'\n]*'|` + "`[^`\\n]*`" + `|; +| +`)

func splitHumanLines(message string) string {
	if !strings.Contains(message, "; ") {
		return message
	}
	return proseBreaks.ReplaceAllStringFunc(message, func(token string) string {
		if token[0] == ';' {
			return "\n"
		}
		return token
	})
}

func wrapDiagnostic(message string) string {
	const width = 100
	lines := strings.Split(message, "\n")
	for i, line := range lines {
		if utf8.RuneCountInString(line) <= width {
			continue
		}
		var wrapped strings.Builder
		start, available := 0, width
		var previous [2]int
		breaks := proseBreaks.FindAllStringIndex(line, -1)
		for _, span := range append(breaks, []int{len(line), len(line)}) {
			if span[0] < len(line) && line[span[0]] != ' ' {
				continue
			}
			if previous[0] > start && utf8.RuneCountInString(line[start:span[0]]) > available {
				wrapped.WriteString(line[start:previous[0]])
				wrapped.WriteString("\n  ")
				start, available = previous[1], width-2
			}
			previous = [2]int{span[0], span[1]}
		}
		wrapped.WriteString(line[start:])
		lines[i] = wrapped.String()
	}
	return strings.Join(lines, "\n")
}
