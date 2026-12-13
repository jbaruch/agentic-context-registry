package migrate

import (
	"strings"
	"testing"
)

func TestHostileRulesIndexParentTraversalFailsInventory(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, identity, declared, index string
	}{
		{name: "rules index include", identity: "example/alpha", index: "@plugins/example/alpha/rules/../../../../README.md"},
		{name: "Tessl dependency identity", identity: "../other/pkg"},
		{name: "plugin rule declaration", identity: "example/alpha", declared: "../../other/rules/x.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			writeTesslJSON(t, root, map[string]string{tc.identity: "1.0.0"})
			if tc.identity == "example/alpha" {
				plugin := alphaPlugin(false, []string{"skills/review-change"}, "")
				if tc.declared != "" {
					plugin["rules"] = []string{tc.declared}
				}
				seedAlpha(t, root, plugin)
			}
			if tc.index != "" {
				writeFile(t, root, "README.md", []byte("# outside\n"), 0o644)
				writeFile(t, root, rulesIndexPath, []byte("# Agent Rules\n\n"+tc.index+"\n"), 0o644)
			}
			report, err := Inventory(openSnapshot(t, root))
			if err == nil || len(report.Packages) != 0 {
				t.Fatalf("escaping path returned inventory %+v, error=%v", report, err)
			}
		})
	}
}

func TestHostileDuplicatePluginRuleIDIsAmbiguous(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
	plugin := alphaPlugin(false, []string{"skills/review-change"}, "")
	plugin["rules"] = []string{"rules/always-rule.md", "other/always-rule.md"}
	seedAlpha(t, root, plugin)
	writeFile(t, root, pluginPath("example/alpha", "other/always-rule.md"), []byte("---\nalwaysApply: true\n---\n# Other always\n"), 0o644)

	report := inventoryProject(t, root)
	if class := artifactClass(t, report, "example/alpha", kindRule, "always-rule"); class != classAmbiguous {
		t.Fatalf("duplicate plugin rule id = %s, want ambiguous", class)
	}
}

func TestHostileMalformedNativeJSONFailsInventory(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
	seedAlpha(t, root, alphaPlugin(false, []string{"skills/review-change"}, ""))
	writeFile(t, root, ".claude/settings.json", []byte("{not json"), 0o644)

	report, err := Inventory(openSnapshot(t, root))
	if err == nil {
		t.Fatalf("malformed native JSON succeeded with report %#v, want a decode error", report)
	}
}

// TestHostileMalformedCodexTOMLIsClassifiedNotFatal covers R5. .codex/config.toml
// is both a hook host and a supported MCP retirement target. Failing the whole
// inventory on it left finalization with no report and no blocker, and the
// decoder's message echoed the offending source byte. It is now classified,
// with a sanitized parse coordinate, so the refusal reaches the operator as a
// blocker with a remedy.
func TestHostileMalformedCodexTOMLIsClassifiedNotFatal(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
	seedAlpha(t, root, alphaPlugin(false, []string{"skills/review-change"}, ""))
	writeFile(t, root, ".codex/config.toml", []byte("command = \"SENTINEL-SECRET\" BROKEN"), 0o644)

	report, err := Inventory(openSnapshot(t, root))
	if err != nil {
		t.Fatalf("Inventory() = %v, want the malformed config classified", err)
	}
	if !hasMCPEntry(report.MCP, ".codex/config.toml", MCPAmbiguous, reasonMCPMalformed) {
		t.Fatalf("mcp = %#v", report.MCP)
	}
	for _, entry := range report.MCP {
		if entry.Path != ".codex/config.toml" {
			continue
		}
		if !strings.Contains(entry.Detail, "line") || !strings.Contains(entry.Detail, "column") {
			t.Fatalf("detail = %q, want a sanitized parse coordinate", entry.Detail)
		}
		if strings.Contains(entry.Detail, "SENTINEL-SECRET") {
			t.Fatalf("detail echoes source content: %q", entry.Detail)
		}
	}
	if strings.Contains(FormatText(report), "SENTINEL-SECRET") {
		t.Fatal("inventory text echoes the malformed config's content")
	}
}

// TestHostileTwoPackagesClaimOneRuleID checks the negative half of the duplicate
// rule: Cursor rule natives carry the workspace and package, so two packages
// declaring the same rule id do not collide and neither goes ambiguous.
func TestHostileTwoPackagesClaimOneRuleID(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0", "example/beta": "2.0.0"})
	seedAlpha(t, root, alphaPlugin(false, []string{"skills/review-change"}, ""))
	writePluginJSON(t, root, "example/beta", map[string]any{
		"name":    "example/beta",
		"version": "2.0.0",
		"rules":   []string{"rules/always-rule.md"},
		"skills":  []string{},
	})
	writeRuleFile(t, root, "example/beta", "always-rule", "---\nalwaysApply: true\n---\n", "# Beta always\n")
	writeCursorMDC(t, root, "example/alpha", "always-rule", ruleSource(t, root, "example/alpha", "always-rule"))
	writeCursorMDC(t, root, "example/beta", "always-rule", ruleSource(t, root, "example/beta", "always-rule"))

	report := inventoryProject(t, root)
	if class := artifactClass(t, report, "example/alpha", kindRule, "always-rule"); class != classMigratable {
		t.Fatalf("alpha rule = %s, want migratable (Cursor rule natives are package-qualified)", class)
	}
	if class := artifactClass(t, report, "example/beta", kindRule, "always-rule"); class != classMigratable {
		t.Fatalf("beta rule = %s, want migratable", class)
	}
	alpha := artifactNatives(t, report, "example/alpha", kindRule, "always-rule")
	beta := artifactNatives(t, report, "example/beta", kindRule, "always-rule")
	if len(alpha) != 1 || len(beta) != 1 || alpha[0] == beta[0] {
		t.Fatalf("package-qualified natives collided: alpha=%v beta=%v", alpha, beta)
	}
}

// TestHostilePreservedAndUnmappedStayDisjoint holds the invariant the report
// contract rests on: a path is either the operator's to keep or Tessl-owned
// with no #4 home, never both, over a fixture that exercises every classifier.
func TestHostilePreservedAndUnmappedStayDisjoint(t *testing.T) {
	t.Parallel()

	report := inventoryProject(t, seedMaximalConsumer(t))
	if !hasRecord(report.Preserved, ".claude/settings.local.json", reasonUnmanagedConfig) {
		t.Fatalf("settings.local.json not preserved: %#v", report.Preserved)
	}
	unmapped := map[string]string{}
	for _, record := range report.Unmapped {
		unmapped[record.Path] = record.Reason
	}
	for _, record := range report.Preserved {
		if reason, ok := unmapped[record.Path]; ok {
			t.Errorf("path %s is both preserved (%s) and unmapped (%s)", record.Path, record.Reason, reason)
		}
	}
	assertPreservedHoldsUserFiles(t, report)
	assertNoDoubleOwnership(t, report)
	for _, host := range []string{"AGENTS.md", "CLAUDE.md"} {
		if !hasRecord(report.Preserved, host, reasonUnmanagedPrefix) {
			t.Errorf("user host %s is missing from preserved", host)
		}
	}
	for _, rule := range []string{"always-rule", "paths-rule"} {
		if class := artifactClass(t, report, "example/alpha", kindRule, rule); class != classMigratable {
			t.Errorf("reference rule %s = %q, want migratable", rule, class)
		}
	}
	for _, native := range []string{".claude/settings.json", ".cursor/hooks.json", ".codex/config.toml", ".gemini/settings.json"} {
		if !hasRecord(report.Preserved, native, reasonUnmanagedHook) {
			t.Errorf("user hook beside a Tessl hook in %s is not preserved: %#v", native, report.Preserved)
		}
	}
}

// TestHostileDeclaredDependencyWithNoInstalledTree covers the shape a fresh
// clone has: tessl.json names dependencies while .tessl/plugins is gitignored
// and absent. The inventory must not fail, and it must not invent packages.
func TestHostileDeclaredDependencyWithNoInstalledTree(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
	writeFile(t, root, "AGENTS.md", []byte("# User title\n\nUser prose.\n"), 0o644)

	report := inventoryProject(t, root)
	if len(report.Packages) != 0 {
		t.Fatalf("uninstalled dependency must not become a package: %#v", report.Packages)
	}
	if !hasRecord(report.Preserved, "AGENTS.md", reasonUnmanagedPrefix) {
		t.Fatalf("user file still preserved with no packages installed: %#v", report.Preserved)
	}
}

func seedMaximalConsumer(t *testing.T) string {
	t.Helper()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0", "example/beta": "2.0.0"})
	seedAlpha(t, root, alphaPlugin(true, []string{"skills/review-change"}, "https://github.com/example/alpha"))
	seedBeta(t, root, betaTile("skills/legacy-skill/SKILL.md"))
	writeRulesMD(t, root, []string{"example/alpha/rules/always-rule.md", "example/alpha/rules/paths-rule.md", "example/alpha/rules/gone.md"})
	writeAgentsMD(t, root, "# User title\n\nUser prose lives here.\n\n", "")
	writeFile(t, root, "CLAUDE.md", []byte("# Claude notes\n\n@AGENTS.md\n"), 0o644)
	writeFile(t, root, pluginPath("example/alpha", "tessl-package.json"), []byte(`{"name":"example/alpha"}`+"\n"), 0o644)
	writeFile(t, root, pluginPath("example/alpha", "README.md"), []byte("plugin readme\n"), 0o644)
	writeGitignoreTesslBlock(t, root)
	writeClaudeSettings(t, root, true)
	writeCursorHooks(t, root, true)
	writeCodexTOML(t, root, true, true)
	writeFile(t, root, ".claude/settings.local.json", []byte(`{"permissions":{}}`+"\n"), 0o644)
	writeJSON(t, root, ".cursor/mcp.json", map[string]any{"mcpServers": map[string]any{"tessl": map[string]any{}}})
	writeJSON(t, root, ".gemini/settings.json", map[string]any{
		"hooks": map[string]any{"SessionStart": []any{
			map[string]any{"hooks": []any{map[string]any{
				"type":    "command",
				"command": `tessl hook run --plugin-path=".tessl/plugins/example/alpha" --event="SessionStart" --agent=gemini --schema-version=1`,
			}}},
			map[string]any{"hooks": []any{map[string]any{"type": "command", "command": "user-hook.sh"}}},
		}},
	})
	writeNativeSkills(t, root, ".claude/skills", "example/alpha", "review-change", true)
	writeNativeSkills(t, root, ".cursor/skills", "example/alpha", "review-change", true)
	writeCursorMDC(t, root, "example/alpha", "always-rule", ruleSource(t, root, "example/alpha", "always-rule"))
	return root
}

func findArtifact(report Report, pkg, kind, id string) (string, bool) {
	for _, item := range report.Packages {
		if item.Name != pkg && item.TesslIdentity != pkg {
			continue
		}
		for _, artifact := range item.Artifacts {
			if artifact.Kind == kind && artifact.ID == id {
				return artifact.Classification, true
			}
		}
	}
	return "", false
}

func artifactsOfKind(report Report, pkg, kind string) []ArtifactReport {
	var artifacts []ArtifactReport
	for _, item := range report.Packages {
		if item.Name != pkg && item.TesslIdentity != pkg {
			continue
		}
		for _, artifact := range item.Artifacts {
			if artifact.Kind == kind {
				artifacts = append(artifacts, artifact)
			}
		}
	}
	return artifacts
}

func artifactNatives(t *testing.T, report Report, pkg, kind, id string) []string {
	t.Helper()
	for _, item := range report.Packages {
		if item.Name != pkg && item.TesslIdentity != pkg {
			continue
		}
		for _, artifact := range item.Artifacts {
			if artifact.Kind == kind && artifact.ID == id {
				return artifact.Natives
			}
		}
	}
	t.Fatalf("missing artifact %s %s %s", pkg, kind, id)
	return nil
}

func reportPaths(report Report) []string {
	var paths []string
	for _, agent := range report.Agents {
		paths = append(paths, agent.Evidence...)
	}
	for _, pkg := range report.Packages {
		for _, artifact := range pkg.Artifacts {
			paths = append(paths, artifact.Natives...)
		}
	}
	for _, records := range [][]PathRecord{report.Preserved, report.Unmapped, report.Ambiguous, report.Unsupported} {
		for _, record := range records {
			paths = append(paths, record.Path)
		}
	}
	return paths
}
