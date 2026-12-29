package diagnostic

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ShellCommand renders POSIX shell words without changing their bytes.
func ShellCommand(argv ...string) string {
	words := make([]string, len(argv))
	for i, arg := range argv {
		if arg != "" && strings.Trim(arg, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._/=") == "" {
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
			case r == '\n' || unicode.IsPrint(r) && !(r == utf8.RuneError && n == 1):
				word.WriteString(arg[:n])
			default:
				// Keep control bytes off the terminal.
				for _, b := range []byte(arg[:n]) {
					fmt.Fprintf(&word, `'"$(printf '\%03o')"'`, b)
				}
			}
			arg = arg[n:]
		}
		word.WriteByte('\'')
		words[i] = word.String()
	}
	return strings.Join(words, " ")
}
