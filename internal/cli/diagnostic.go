package cli

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
)

// DiagnosticToken renders untrusted data as a bounded, quoted display token.
// Its output must never be advertised as an argument or replacement value to copy.
func DiagnosticToken(value string) string {
	return diagnostic.Token(value)
}

// PathArgument formats a user-supplied path for a suggested shell command.
// Never present a shortened or control-bearing path as a command argument.
func PathArgument(path string) string {
	if path == "" {
		return "."
	}
	if len(path) > 1024 || !utf8.ValidString(path) || strings.IndexFunc(path, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return "PACKAGE_DIR"
	}
	if strings.HasPrefix(path, "-") {
		path = "./" + path
	}
	if strings.IndexFunc(path, func(r rune) bool {
		return !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._/", r)
	}) < 0 {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", "'\\''") + "'"
}
