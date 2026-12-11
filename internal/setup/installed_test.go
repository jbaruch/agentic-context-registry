package setup

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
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

	if runtime.GOOS == "windows" {
		t.Skip("os.Chmod sets only the read-only attribute on Windows, so mode 0 does not make a directory unreadable")
	}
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

// The rules are adapter.Selection's, pinned against realization in
// internal/realizeapp. These cases pin what Compatible does with them: which
// agent it withholds, and that it never shrinks the kept selection.
func TestCompatibleWithholdsWhatRealizationWouldRefuse(t *testing.T) {
	t.Parallel()

	all := []string{"antigravity", "claude-code", "codex", "cursor", "grok"}
	override := func(agents []string) []adapter.SelectionConflict {
		if slices.Contains(agents, "grok") {
			return []adapter.SelectionConflict{{Kind: adapter.ConflictGrokRuleHost, Agents: []string{"grok"}}}
		}
		return nil
	}
	tests := map[string]struct {
		kept, candidates []string
		layout           Layout
		wantSelected     []string
		wantWithheld     map[string]adapter.ConflictKind
	}{
		"nothing detected":        {},
		"grok alone":              {candidates: []string{"grok"}, wantSelected: []string{"grok"}},
		"grok with codex":         {candidates: []string{"codex", "grok"}, wantSelected: []string{"codex", "grok"}},
		"grok with claude-code":   {candidates: []string{"claude-code", "grok"}, wantSelected: []string{"claude-code"}, wantWithheld: map[string]adapter.ConflictKind{"grok": adapter.ConflictGrokHooks}},
		"grok with cursor":        {candidates: []string{"cursor", "grok"}, wantSelected: []string{"cursor"}, wantWithheld: map[string]adapter.ConflictKind{"grok": adapter.ConflictGrokHooks}},
		"companions without grok": {candidates: []string{"claude-code", "cursor"}, wantSelected: []string{"claude-code", "cursor"}},
		"grok where codex rules land in a file it does not load": {
			candidates: []string{"codex", "grok"}, layout: Layout{RuleHosts: override},
			wantSelected: []string{"codex"}, wantWithheld: map[string]adapter.ConflictKind{"grok": adapter.ConflictGrokRuleHost},
		},
		"antigravity without sharedSkills": {candidates: []string{"antigravity", "codex"}, wantSelected: []string{"codex"}, wantWithheld: map[string]adapter.ConflictKind{"antigravity": adapter.ConflictAntigravitySkills}},
		"antigravity alone":                {candidates: []string{"antigravity"}, wantWithheld: map[string]adapter.ConflictKind{"antigravity": adapter.ConflictAntigravitySkills}},
		"antigravity with sharedSkills":    {candidates: []string{"antigravity", "codex"}, layout: Layout{SharedSkills: true}, wantSelected: []string{"antigravity", "codex"}},
		"antigravity without a rule host":  {candidates: []string{"antigravity", "grok"}, layout: Layout{SharedSkills: true}, wantSelected: []string{"grok"}, wantWithheld: map[string]adapter.ConflictKind{"antigravity": adapter.ConflictAntigravityRules}},
		"cursor beside antigravity and codex": {
			candidates: []string{"antigravity", "codex", "cursor"}, layout: Layout{SharedSkills: true},
			wantSelected: []string{"antigravity", "codex"}, wantWithheld: map[string]adapter.ConflictKind{"cursor": adapter.ConflictCursorRules},
		},
		"every agent": {candidates: all, wantSelected: []string{"claude-code", "codex", "cursor"}, wantWithheld: map[string]adapter.ConflictKind{
			"antigravity": adapter.ConflictAntigravitySkills, "grok": adapter.ConflictGrokHooks,
		}},
		"every agent with sharedSkills": {candidates: all, layout: Layout{SharedSkills: true}, wantSelected: []string{"antigravity", "claude-code", "codex"}, wantWithheld: map[string]adapter.ConflictKind{
			"cursor": adapter.ConflictCursorRules, "grok": adapter.ConflictGrokHooks,
		}},
		// A kept selection is never shrunk, and a refusal it already causes
		// withholds nobody.
		"kept grok withholds the companion": {kept: []string{"codex", "grok"}, candidates: []string{"claude-code"}, wantSelected: []string{"codex", "grok"}, wantWithheld: map[string]adapter.ConflictKind{"claude-code": adapter.ConflictGrokHooks}},
		"kept conflict stays":               {kept: []string{"claude-code", "grok"}, candidates: []string{"codex"}, wantSelected: []string{"claude-code", "codex", "grok"}},
		"kept conflict does not admit a second companion": {
			kept: []string{"claude-code", "grok"}, candidates: []string{"cursor"},
			wantSelected: []string{"claude-code", "grok"}, wantWithheld: map[string]adapter.ConflictKind{"cursor": adapter.ConflictGrokHooks},
		},
		"kept antigravity withholds cursor": {
			kept: []string{"antigravity", "codex"}, candidates: []string{"cursor"}, layout: Layout{SharedSkills: true},
			wantSelected: []string{"antigravity", "codex"}, wantWithheld: map[string]adapter.ConflictKind{"cursor": adapter.ConflictCursorRules},
		},
		"kept antigravity without sharedSkills still withholds cursor": {
			kept: []string{"antigravity", "codex"}, candidates: []string{"cursor"},
			wantSelected: []string{"antigravity", "codex"}, wantWithheld: map[string]adapter.ConflictKind{"cursor": adapter.ConflictCursorRules},
		},
		"kept cursor withholds antigravity": {
			kept: []string{"codex", "cursor"}, candidates: []string{"antigravity"}, layout: Layout{SharedSkills: true},
			wantSelected: []string{"codex", "cursor"}, wantWithheld: map[string]adapter.ConflictKind{"antigravity": adapter.ConflictCursorRules},
		},
		"kept antigravity gains its rule host": {
			kept: []string{"antigravity"}, candidates: []string{"codex"}, layout: Layout{SharedSkills: true},
			wantSelected: []string{"antigravity", "codex"},
		},
	}
	for name, test := range tests {
		test := test
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			selected, withheld := Compatible(test.kept, test.candidates, test.layout)
			got := map[string]adapter.ConflictKind{}
			for _, entry := range withheld {
				got[entry.Agent] = entry.Conflict.Kind
			}
			if !slices.Equal(selected, test.wantSelected) || len(got) != len(test.wantWithheld) || len(got) != 0 && !reflect.DeepEqual(got, test.wantWithheld) {
				t.Fatalf("Compatible(%v, %v) = %#v, %v; want %#v, %v", test.kept, test.candidates, selected, got, test.wantSelected, test.wantWithheld)
			}
		})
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
