package setup

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

func projectWith(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		filename := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(filename), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filename, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func detectIn(t *testing.T, root string) []string {
	t.Helper()
	snapshot, err := adapter.NewRootSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := snapshot.Close(); err != nil {
			t.Fatal(err)
		}
	}()
	detected, err := Detect(context.Background(), snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return detected
}

func TestDetectReportsEveryAgentInUse(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		files map[string]string
		links map[string]string
		want  []string
	}{
		"generic shared skills":           {files: map[string]string{".agents/skills/example/SKILL.md": "# shared"}},
		"empty project":                   {files: map[string]string{}},
		"codex only":                      {files: map[string]string{"AGENTS.md": "# Agents\n"}, want: []string{"codex"}},
		"claude only":                     {files: map[string]string{"CLAUDE.md": "# Claude\n"}, want: []string{"claude-code"}},
		"cursor rules":                    {files: map[string]string{".cursor/rules/user.mdc": "---\n---\n"}, want: []string{"cursor"}},
		"claude local settings":           {files: map[string]string{".claude/settings.local.json": "{}\n"}, want: []string{"claude-code"}},
		"copilot settings":                {files: map[string]string{".github/copilot/settings.json": "{}"}, want: []string{"copilot"}},
		"copilot local settings":          {files: map[string]string{".github/copilot/settings.local.json": "{}"}, want: []string{"copilot"}},
		"copilot outputs are not markers": {files: map[string]string{".github/hooks/acr.json": "{}"}},
		"grok config":                     {files: map[string]string{".grok/config.toml": "model = \"grok\"\n"}, want: []string{"grok"}},
		"grok rules are not a marker":     {files: map[string]string{".grok/rules/always.md": "# rule\n"}},
		"all six": {files: map[string]string{
			"AGENTS.md": "# Agents\n", ".claude/settings.json": "{}\n", ".cursor/hooks.json": "{}\n",
			".agent/hooks.json": "{}", ".grok/config.toml": "model = \"grok\"\n", ".github/copilot/settings.json": "{}",
		}, want: []string{"antigravity", "claude-code", "codex", "copilot", "cursor", "grok"}},
		"claude symlink to agents": {files: map[string]string{"AGENTS.md": "# Agents\n"}, links: map[string]string{"CLAUDE.md": "AGENTS.md"}, want: []string{"claude-code", "codex"}},
	}
	for name, test := range tests {
		name, test := name, test
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := projectWith(t, test.files)
			for name, target := range test.links {
				if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
					t.Fatal(err)
				}
			}
			before := treeNames(t, root)

			got := detectIn(t, root)

			if len(got) != len(test.want) || (len(got) != 0 && !reflect.DeepEqual(got, test.want)) {
				t.Fatalf("Detect() = %#v, want %#v", got, test.want)
			}
			if after := treeNames(t, root); !reflect.DeepEqual(before, after) {
				t.Fatalf("Detect() changed the project tree:\n before %#v\n after  %#v", before, after)
			}
		})
	}
}

func TestDetectAcceptsSymlinkedClaudeLocalSettings(t *testing.T) {
	t.Parallel()

	root := projectWith(t, map[string]string{"elsewhere.json": "{}\n"})
	if err := os.MkdirAll(filepath.Join(root, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../elsewhere.json", filepath.Join(root, ".claude", "settings.local.json")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if got, want := detectIn(t, root), []string{"claude-code"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Detect(symlinked settings.local.json) = %#v, want %#v", got, want)
	}
}

func treeNames(t *testing.T, root string) []string {
	t.Helper()
	var names []string
	if err := filepath.Walk(root, func(name string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relative, relErr := filepath.Rel(root, name)
		if relErr != nil {
			return relErr
		}
		names = append(names, filepath.ToSlash(relative))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return names
}

// The proposal's bytes and the compare-and-set bytes come from one read.
func TestStoredSnapshotReturnsTheDecodedBytes(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	const body = "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n"
	if err := os.WriteFile(filepath.Join(root, dependency.ProjectFilename), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	stored, snapshot, err := StoredSnapshot(root)
	if err != nil || string(snapshot.Content) != body || !snapshot.Exists || !reflect.DeepEqual(stored.Agents, []string{"codex"}) {
		t.Fatalf("stored = %#v, snapshot = %q, err = %v", stored, snapshot.Content, err)
	}
}

// A layout that refuses the selection under the claim writes nothing.
func TestSelectAgentsWritesNothingWhenTheLayoutRefuses(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	const body = "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n"
	if err := os.WriteFile(filepath.Join(root, dependency.ProjectFilename), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	refusal := adapter.SelectionConflict{Kind: adapter.ConflictAntigravityRuleContent, Agents: []string{"antigravity"}}
	layout := Layout{ProjectConflicts: func([]string) []adapter.SelectionConflict { return []adapter.SelectionConflict{refusal} }}

	selected, err := SelectAgents(t.Context(), root, Snapshot{Exists: true, Content: []byte(body)}, []string{"claude-code", "codex"}, layout, false)

	if err != nil || selected.Written || !reflect.DeepEqual(selected.Conflicts, []adapter.SelectionConflict{refusal}) {
		t.Fatalf("selected = %#v, err = %v, want the refusal and no write", selected, err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, dependency.ProjectFilename)); string(got) != body {
		t.Fatalf("agents.yaml = %q, want it untouched", got)
	}
	selected, err = SelectAgents(t.Context(), root, Snapshot{Exists: true, Content: []byte(body)}, []string{"claude-code", "codex"}, Layout{}, false)
	if err != nil || !selected.Written {
		t.Fatalf("selected = %#v, err = %v, want the write once the layout accepts", selected, err)
	}
}

// A deleted agents.yaml voids the yes cleanly instead of failing on the read.
func TestSelectAgentsVoidsTheYesWhenAgentsYAMLWasDeleted(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	const body = "schemaVersion: 2\nagents:\n  - codex\nfreshness: outdated\n"
	path := filepath.Join(root, dependency.ProjectFilename)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	_, snapshot, err := StoredSnapshot(root)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	selected, err := SelectAgents(t.Context(), root, snapshot, []string{"claude-code", "codex"}, Layout{}, false)

	if err != nil || selected.Written || len(selected.Stored) != 0 {
		t.Fatalf("selected = %#v, err = %v, want no write and no error", selected, err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("agents.yaml was recreated: %v", statErr)
	}
}

func TestSetupRefusesCommentChangeDuringCapabilityPrompt(t *testing.T) {
	const original = "# Team policy\nschemaVersion: 6\nagents: [antigravity]\nsharedSkills: false\nfreshness: none\n"
	root := projectWith(t, map[string]string{dependency.ProjectFilename: original})
	const edited = original + "# Concurrent edit\n"
	_, err := Initialize(t.Context(), root, Selection{Agents: []string{"antigravity"}, Freshness: "none"}, false, func(_ context.Context, dir *os.Root, state *dependency.State, _ []byte, _ []string) error {
		state.Project.SharedSkills = true
		return dir.WriteFile(dependency.ProjectFilename, []byte(edited), 0644)
	})
	if err == nil || !strings.Contains(err.Error(), "changed during setup preflight") {
		t.Fatal(err)
	}
	actual, err := os.ReadFile(filepath.Join(root, dependency.ProjectFilename))
	if err != nil || string(actual) != edited {
		t.Fatalf("project after refusal: %s, %v", actual, err)
	}
}
