package commandline

import "testing"

func TestProjectCommandPreservesArguments(t *testing.T) {
	for _, test := range []struct {
		project string
		want    string
	}{
		{"work tree's 50%", `acr realize --dry-run --agent grok --agent codex --project 'work tree'"'"'s 50%'`},
		{"-other", "acr realize --dry-run --agent grok --agent codex --project=-other"},
		{"", "acr realize --dry-run --agent grok --agent codex --project ."},
	} {
		if got := Project(test.project, []string{"grok", "codex"}, "realize", "--dry-run"); got != test.want {
			t.Errorf("Project(%q) = %q, want %q", test.project, got, test.want)
		}
	}
}

func TestShellQuoteLeadingEquals(t *testing.T) {
	if got := ShellQuote("=draft"); got != "'=draft'" {
		t.Fatalf("zsh expands a leading equals sign in %q", got)
	}
}
