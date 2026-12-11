package setup

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// hostWith builds a machine that has exactly the named commands on PATH and
// the named directories below a fresh home, so no test reads the real one.
func hostWith(t *testing.T, commands []string, homeDirs ...string) Host {
	t.Helper()
	home := t.TempDir()
	for _, name := range homeDirs {
		if err := os.MkdirAll(filepath.Join(home, filepath.FromSlash(name)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return Host{Home: home, LookPath: func(name string) (string, error) {
		for _, command := range commands {
			if command == name {
				return "/fake/bin/" + name, nil
			}
		}
		return "", errors.New("not found")
	}}
}

func TestInstalledCountsACommandOrAHomeDirectory(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		commands []string
		homeDirs []string
		want     []string
	}{
		"nothing installed":         {want: []string{}},
		"claude command":            {commands: []string{"claude"}, want: []string{"claude-code"}},
		"claude home":               {homeDirs: []string{".claude"}, want: []string{"claude-code"}},
		"codex command":             {commands: []string{"codex"}, want: []string{"codex"}},
		"codex home":                {homeDirs: []string{".codex"}, want: []string{"codex"}},
		"cursor agent command":      {commands: []string{"cursor-agent"}, want: []string{"cursor"}},
		"cursor editor command":     {commands: []string{"cursor"}, want: []string{"cursor"}},
		"cursor home":               {homeDirs: []string{".cursor"}, want: []string{"cursor"}},
		"antigravity agy command":   {commands: []string{"agy"}, want: []string{"antigravity"}},
		"antigravity command":       {commands: []string{"antigravity"}, want: []string{"antigravity"}},
		"antigravity home":          {homeDirs: []string{".gemini/antigravity"}, want: []string{"antigravity"}},
		"gemini home alone":         {homeDirs: []string{".gemini"}, want: []string{}},
		"grok command":              {commands: []string{"grok"}, want: []string{"grok"}},
		"grok home":                 {homeDirs: []string{".grok"}, want: []string{"grok"}},
		"unrelated command":         {commands: []string{"git"}, want: []string{}},
		"command and home together": {commands: []string{"claude"}, homeDirs: []string{".claude"}, want: []string{"claude-code"}},
		"every agent in supported order": {
			commands: []string{"grok", "agy", "cursor-agent", "codex", "claude"},
			want:     SupportedAgents(),
		},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := Installed(hostWith(t, test.commands, test.homeDirs...)); !reflect.DeepEqual(got, test.want) {
				t.Fatalf("Installed = %#v, want %#v", got, test.want)
			}
		})
	}
}

func TestInstalledFindsNothingOnTheZeroHost(t *testing.T) {
	t.Parallel()

	if got := Installed(Host{}); len(got) != 0 {
		t.Fatalf("Installed(Host{}) = %#v, want nothing without a home or a PATH lookup", got)
	}
}

func TestInstalledIgnoresAHomeEntryThatIsNotADirectory(t *testing.T) {
	t.Parallel()

	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, ".claude"), []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Installed(Host{Home: home}); len(got) != 0 {
		t.Fatalf("Installed = %#v, want a regular file named .claude to be no evidence", got)
	}
}

func TestInstalledTreatsAnUnreadableHomeAsNoEvidence(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}
	parent := t.TempDir()
	home := filepath.Join(parent, "home")
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(home, 0o755); err != nil {
			t.Error(err)
		}
	})
	if got := Installed(Host{Home: home}); len(got) != 0 {
		t.Fatalf("Installed = %#v, want an unreadable home to detect nothing", got)
	}
}

func TestInstalledWritesNothing(t *testing.T) {
	t.Parallel()

	host := hostWith(t, []string{"claude"}, ".codex")
	Installed(host)
	entries, err := os.ReadDir(host.Home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != ".codex" {
		t.Fatalf("home after Installed = %v, want only the .codex the test created", entries)
	}
}

func TestCompatibleDefaultWithholdsWhatSetupCannotMakeWork(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		project      []string
		installed    []string
		wantSelected []string
		wantWithheld []string
	}{
		"nothing detected":        {},
		"grok alone":              {installed: []string{"grok"}, wantSelected: []string{"grok"}},
		"grok with codex":         {installed: []string{"codex", "grok"}, wantSelected: []string{"codex", "grok"}},
		"grok with claude-code":   {installed: []string{"claude-code", "grok"}, wantSelected: []string{"claude-code"}, wantWithheld: []string{"grok"}},
		"grok with cursor":        {project: []string{"grok"}, installed: []string{"cursor"}, wantSelected: []string{"cursor"}, wantWithheld: []string{"grok"}},
		"companions without grok": {installed: []string{"claude-code", "cursor"}, wantSelected: []string{"claude-code", "cursor"}},
		// Installed antigravity has no sharedSkills layout; project files are
		// the operator's own evidence that the layout is theirs to manage.
		"installed antigravity":          {project: []string{"codex"}, installed: []string{"antigravity"}, wantSelected: []string{"codex"}, wantWithheld: []string{"antigravity"}},
		"installed antigravity alone":    {installed: []string{"antigravity"}, wantWithheld: []string{"antigravity"}},
		"project antigravity":            {project: []string{"antigravity", "codex"}, installed: []string{"antigravity"}, wantSelected: []string{"antigravity", "codex"}},
		"project antigravity with grok":  {project: []string{"antigravity"}, installed: []string{"grok"}, wantSelected: []string{"antigravity", "grok"}},
		"every agent installed":          {installed: []string{"antigravity", "claude-code", "codex", "cursor", "grok"}, wantSelected: []string{"claude-code", "codex", "cursor"}, wantWithheld: []string{"antigravity", "grok"}},
		"every agent in the project too": {project: []string{"antigravity", "claude-code", "codex", "cursor", "grok"}, wantSelected: []string{"antigravity", "claude-code", "codex", "cursor"}, wantWithheld: []string{"grok"}},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			selected, withheld := CompatibleDefault(test.project, test.installed)
			if !reflect.DeepEqual(selected, test.wantSelected) || !reflect.DeepEqual(withheld, test.wantWithheld) {
				t.Fatalf("CompatibleDefault(%v, %v) = %#v, %#v; want %#v, %#v", test.project, test.installed, selected, withheld, test.wantSelected, test.wantWithheld)
			}
		})
	}
}

func TestConflictsIsSymmetric(t *testing.T) {
	t.Parallel()

	tests := []struct {
		agent    string
		selected []string
		want     bool
	}{
		{agent: "grok", selected: []string{"claude-code"}, want: true},
		{agent: "grok", selected: []string{"codex", "cursor"}, want: true},
		{agent: "claude-code", selected: []string{"grok"}, want: true},
		{agent: "cursor", selected: []string{"codex", "grok"}, want: true},
		{agent: "grok", selected: []string{"codex", "antigravity"}},
		{agent: "codex", selected: []string{"grok"}},
		{agent: "claude-code", selected: []string{"cursor"}},
		{agent: "grok"},
	}
	for _, test := range tests {
		if got := Conflicts(test.agent, test.selected); got != test.want {
			t.Errorf("Conflicts(%q, %v) = %t, want %t", test.agent, test.selected, got, test.want)
		}
	}
}

func TestUnionSortsAndDropsDuplicates(t *testing.T) {
	t.Parallel()

	got := Union([]string{"codex", "claude-code"}, nil, []string{"grok", "codex"})
	if want := []string{"claude-code", "codex", "grok"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Union = %#v, want %#v", got, want)
	}
	if empty := Union(); empty == nil || len(empty) != 0 {
		t.Fatalf("Union() = %#v, want an empty, non-nil list", empty)
	}
}
