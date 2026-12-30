package diagnostic

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// CommandLine contains shell syntax produced by ShellCommand.
type CommandLine string

// ShellCommand renders POSIX shell words without changing their bytes.
func ShellCommand(argv ...string) CommandLine {
	words := make([]string, len(argv))
	for i, arg := range argv {
		if arg != "" && arg[0] != '=' && strings.Trim(arg, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._/=") == "" {
			words[i] = arg
			continue
		}
		var word strings.Builder
		word.WriteByte('\'')
		for len(arg) > 0 {
			r, n := utf8.DecodeRuneInString(arg)
			switch {
			case r == '\'':
				word.WriteString(`'\''`)
			case unicode.IsPrint(r) && !(r == utf8.RuneError && n == 1) || r == '\n' || r == '\t':
				word.WriteString(arg[:n])
			default:
				// Keep terminal control bytes off screen. Quoted command substitution
				// preserves these bytes (newlines are already handled above).
				word.WriteString(`'"$(printf '`)
				for _, b := range []byte(arg[:n]) {
					fmt.Fprintf(&word, `\%03o`, b)
				}
				word.WriteString(`')"'`)
			}
			arg = arg[n:]
		}
		word.WriteByte('\'')
		words[i] = word.String()
	}
	return CommandLine(strings.Join(words, " "))
}
