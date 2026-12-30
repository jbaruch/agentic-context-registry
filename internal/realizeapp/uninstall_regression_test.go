package realizeapp

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

func TestUninstallAbsentTrackedConfig(t *testing.T) {
	configs := map[string]string{
		"claude-code": ".claude/settings.json", "codex": ".codex/config.toml",
		"cursor": ".cursor/hooks.json", "antigravity": ".agent/hooks.json",
		"grok": ".grok/hooks/acr.json", "copilot": ".github/hooks/acr.json",
	}
	for agent, config := range configs {
		t.Run(agent, func(t *testing.T) {
			project, loader, app := uninstallFixtureWithHooks(t, []string{agent}, firstSource)
			pkg := loader.packages[firstSource]
			pkg.manifest.Artifacts.Rules = nil
			loader.packages[firstSource] = pkg
			state := loadStateForRecovery(t, project)
			state.Project.Freshness = "none"
			if err := dependency.WriteState(project, state); err != nil {
				t.Fatal(err)
			}
			initRepository(t, project)
			realizeProject(t, app, project)
			gitFixtureCommand(t, project, "add", "-f", "--", config)
			if err := os.Remove(filepath.Join(project, config)); err != nil {
				t.Fatal(err)
			}
			if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
				t.Fatal(err)
			}
			requireExists(t, project, false, config)
		})
	}
}

func TestUninstallDistinctSourceWithDoubleUnderscore(t *testing.T) {
	const survivor = firstSource + "__second"
	project, _, app := uninstallFixtureWithHooks(t, []string{"cursor"}, firstSource, survivor)
	initRepository(t, project)
	realizeProject(t, app, project)
	if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	config := readProjectFile(t, project, ".cursor/hooks.json")
	if !bytes.Contains(config, []byte("acr__example__first__second__session")) || bytes.Contains(config, []byte("acr__example__first__session")) {
		t.Fatal("wrong package hooks survived")
	}
}

func TestUninstallWithLinkedClaudeDirectory(t *testing.T) {
	project, _, app := uninstallFixture(t, []string{"cursor"}, firstSource)
	initRepository(t, project)
	realizeProject(t, app, project)
	if err := os.Mkdir(filepath.Join(project, "custom-claude"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("custom-claude", filepath.Join(project, ".claude")); err != nil {
		t.Fatal(err)
	}
	if _, err := app.service.Uninstall(t.Context(), project, firstSource, false); err != nil {
		t.Fatal(err)
	}
	if dest, err := os.Readlink(filepath.Join(project, ".claude")); err != nil || dest != "custom-claude" {
		t.Fatalf("linked .claude after uninstall = %q, %v", dest, err)
	}
}
