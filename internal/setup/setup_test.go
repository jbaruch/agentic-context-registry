package setup

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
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
