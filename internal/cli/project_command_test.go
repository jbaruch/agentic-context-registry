package cli

import (
	"path/filepath"
	"testing"
)

func TestProjectCommandPreservesArguments(t *testing.T) {
	cwd := t.TempDir()
	t.Chdir(cwd)
	for _, test := range []struct {
		project string
		want    string
	}{
		{"work tree's 50%", `acr realize --dry-run --agent grok --agent codex --project '` + cwd + string(filepath.Separator) + `work tree'"'"'s 50%'`},
		{"-other", "acr realize --dry-run --agent grok --agent codex --project '" + filepath.Join(cwd, "-other") + "'"},
		{"", "acr realize --dry-run --agent grok --agent codex --project '" + cwd + "'"},
	} {
		if got := AgentProjectCommand(test.project, []string{"grok", "codex"}, "realize", "--dry-run"); got != test.want {
			t.Errorf("Project(%q) = %q, want %q", test.project, got, test.want)
		}
	}
}
