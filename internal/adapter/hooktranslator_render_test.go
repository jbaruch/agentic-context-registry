package adapter

import (
	"os/exec"
	"strings"
	"testing"
)

func TestWindowsTranslatorSyntax(t *testing.T) {
	lf := strings.ReplaceAll(hookTranslator, "\r\n", "\n")
	for _, tc := range []struct {
		name   string
		source string
	}{
		{"LF", lf},
		{"CRLF", strings.ReplaceAll(lf, "\n", "\r\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), "python3", "-I", "-c",
				"import sys; compile(sys.stdin.buffer.read(), 'acr-hook-windows.py', 'exec')")
			cmd.Stdin = strings.NewReader(string(renderTranslator(tc.source, "windows")))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("compile Windows translator from %s source: %v\n%s", tc.name, err, out)
			}
		})
	}
}
