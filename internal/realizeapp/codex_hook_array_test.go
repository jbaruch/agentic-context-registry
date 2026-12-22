package realizeapp

import (
	"path/filepath"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// A user-owned inline hook array carries its own conversion advice, so the
// generic conflict recovery line would only repeat it less precisely.
func TestCodexInlineHookArrayRefusalPrintsOnlyItsAdvice(t *testing.T) {
	t.Parallel()
	project, _, application := hookCheckout(t)
	writeFixture(t, filepath.Join(project, ".codex", "config.toml"), []byte("[hooks]\nSessionStart = [{ hooks = [] }]\n"), 0o644)
	stdout, stderr, code := runCLI(t, application, "realize", "--project", project)
	const want = "acr realize: compile config target \".codex/config.toml\": config_conflict: .codex/config.toml: " +
		"TOML key \"hooks.SessionStart\" already holds a value that cannot coexist with a managed hook group\n" +
		"convert the existing handlers to [[hooks.SessionStart]] array-of-tables form, preserve any comments, and retry\n"
	if code != cli.ExitConflict || stdout != "" || stderr != want {
		t.Fatalf("exit = %d, stdout = %q, stderr = %q\nwant stderr %q", code, stdout, stderr, want)
	}
}
