package migrate

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestFormatTextGroupsByPackage(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
	plugin := alphaPlugin(true, []string{"skills/review-change"}, "")
	plugin["nativeHooks"] = map[string]any{
		"claude-code": map[string]any{
			"Stop": []any{map[string]any{"hooks": []any{map[string]any{
				"type": "command", "command": "bash", "args": []string{"README.md"},
			}}}},
		},
	}
	seedAlpha(t, root, plugin)
	writeClaudeSettings(t, root, false)
	writeGeminiSettings(t, root)
	writeAgentsMD(t, root, "# User\n\n", "")
	writeJSON(t, root, ".cursor/mcp.json", map[string]any{"mcpServers": map[string]any{
		"tessl": map[string]any{"type": "stdio", "command": "tessl", "args": []any{"mcp", "start"}},
	}})

	text := FormatText(inventoryProject(t, root))
	for _, want := range []string{
		"Tessl inventory (dry-run, no files written)",
		"Agents",
		"claude-code",
		"covered",
		"gemini",
		"uncovered",
		"Package example/alpha",
		"migratable",
		"rule always-rule",
		"skill review-change",
		"hook session-start",
		"hook bash stop",
		"reason=hook-command-grammar",
		"remedy:",
		"${TESSL_PLUGIN_DIR}",
		"Preserved",
		"AGENTS.md",
		"MCP servers",
		".cursor/mcp.json",
		"mcpServers.tessl",
		"canonical",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("text missing %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "\n  unmapped\n") {
		t.Fatalf("per-package unmapped group is always empty and must be omitted:\n%s", text)
	}
}

func TestCoexistenceReportBoundsTextAndPreservesJSON(t *testing.T) {
	t.Parallel()
	const start = "review\nline two\x1b[2J"
	value := start + strings.Repeat("x", (1<<20)-len(start))
	shown := `"review\nline two\x1b[2J` + strings.Repeat("x", 128-len(start)) + `...[truncated]"`
	change := AcceptedChange{Package: value, Kind: kindRule, ID: value, Reason: DiffLossy, Detail: value}
	ownership := []OwnershipRecord{{Path: value, Kind: kindRule, ID: value}}
	const acceptanceID = AcceptanceTokenPrefix + "example"
	report := MigrationReport{
		Mode: "finalize", DryRun: true,
		Packages: []PackageReport{{TesslIdentity: value, Version: value, Manifest: value,
			Artifacts: []ArtifactReport{{Kind: kindSkill, ID: value, Classification: classUnsupported}}}},
		Vendored:        []VendoredPackage{{Source: value, Destination: value, ContentHash: "sha256:vendor"}},
		Removed:         []RemovalRecord{{Operation: "delete", Path: value, Hash: "sha256:removed", Replacement: value}},
		Retained:        []RetentionRecord{{Path: value, Reason: "retained"}},
		StaleReferences: []StaleReference{{Path: value, Line: 5, Text: value, Replacement: value}},
		AcceptedChanges: []AcceptedChange{change},
		Acceptance:      &Acceptance{Token: acceptanceID, Changes: []AcceptedChange{change}},
		Blockers: []Blocker{
			{Code: "ambiguous-path", Path: value, Detail: value, Remedy: "review the path and rerun"},
			{Code: "ambiguous-artifact", ID: value, Remedy: "review the artifact and rerun"},
		},
		ToolOwned: ownership, TesslOwned: ownership, Unmanaged: ownership,
		EffectiveDiffs: []EffectiveDiff{{EffectiveKey: EffectiveKey{Package: value, Kind: kindSkill, ID: value}, Reason: DiffBody}},
		Notes: []CoexistenceNote{
			{Code: "uncovered-agent", Path: value, IgnoredBy: value, Agent: value, Artifacts: 2, Detail: value, Paths: []string{value, "second,path"}},
			{Code: "duplicate-effect", Event: "stop", Tessl: "tessl hook run --event=stop", ACR: value},
			{Code: "gitignored_state", Path: ".agents/registry.lock", IgnoredBy: ".gitignore:36"},
			{Code: "ambiguous", Path: "AGENTS.md", Detail: "managed span changed"},
		},
	}

	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var decoded MigrationReport
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}

	text := FormatCoexistenceText(report)
	if len(text) > 8192 || strings.ContainsAny(text, "\x1b\r") || strings.Contains(text, "\nline two") {
		t.Fatalf("report is unbounded or contains raw controls (%d bytes)", len(text))
	}
	for _, want := range []string{
		"Package inventory\n  " + shown + " (" + shown + ", " + shown + ")\n    skill " + shown + "  unsupported",
		"Vendored packages\n  " + shown + "  " + shown + "  sha256:vendor",
		"Planned removals\n  delete  " + shown + "  sha256:removed\n    replacement: " + shown,
		"Retained Tessl output\n  " + shown + "  retained",
		"Stale tracked references\n  " + shown + ":5  " + shown + "\n    replacement: " + shown,
		"Accepted reviewed changes\n  " + shown + " rule " + shown + "  lossy\n    detail: " + shown,
		"Reviewable changes\n  token: " + acceptanceID + "\n  " + shown + " rule " + shown + "  lossy",
		"Finalization blockers\n  ambiguous-path  " + shown + "\n    detail: " + shown + "\n    remedy: review the path and rerun\n  ambiguous-artifact  " + shown,
		"Tool-owned\n  " + shown + "  rule " + shown,
		"Tessl-owned (frozen)\n  " + shown + "  rule " + shown,
		"Unmanaged (preserved)\n  " + shown + "  rule " + shown,
		"Effective differences\n  " + shown + " skill " + shown + "  body",
		"NOTE uncovered-agent: " + shown + "\n    agent=" + shown + "\n    artifacts=2\n    ignored by " + shown + "\n    " + shown + "\n    paths=" + shown + `,"second,path"`,
		"NOTE gitignored_state: \".agents/registry.lock\"\n    ignored by \".gitignore:36\"",
		"NOTE ambiguous: \"AGENTS.md\"\n    \"managed span changed\"",
		"WARNING duplicate-effect stop: tessl hook run --event=stop + " + shown,
	} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("text report missing %q", want)
		}
	}

	if !reflect.DeepEqual(decoded, report) {
		t.Fatal("report evidence changed during text rendering or JSON round-trip")
	}
}

func TestFinalizePreviewNamesEveryPlace(t *testing.T) {
	report := MigrationReport{Mode: "finalize", DryRun: true, FinalizationReady: true, Removed: []RemovalRecord{
		{Path: ".tessl/RULES.md", Operation: "delete"},
		{Path: "tessl.json", Operation: "delete"},
		{Path: ".claude/skills/tessl__a/SKILL.md", Operation: "delete"},
		{Path: ".claude/skills/tessl__b/SKILL.md", Operation: "delete"},
		{Path: "AGENTS.md", Operation: "edit"},
	}}
	got, ok := FormatChangeSummary(report)
	want := "Preview only. Would remove 5 Tessl items. Nothing was written or removed.\n" +
		"  .claude/skills/tessl__a/\n  .claude/skills/tessl__b/\n  .tessl/\n  AGENTS.md\n  tessl.json\n"
	if !ok || got != want {
		t.Fatalf("summary = %q, %v; want %q", got, ok, want)
	}
}
