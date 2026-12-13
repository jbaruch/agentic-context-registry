package migrate

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedSharedSurfaceProject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	writeTesslJSON(t, root, map[string]string{"example/alpha": "1.0.0"})
	seedAlpha(t, root, alphaPlugin(false, []string{"skills/review-change"}, ""))
	return root
}

func linkShared(t *testing.T, root, name, target string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, ".agents", "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(root, ".agents", "skills", name)); err != nil {
		t.Fatal(err)
	}
}

// TestSharedSurfaceIsClassifiedPerEntry proves the surface is not an agent:
// an empty directory, a hand-written entry and a Tessl link each get their own
// disposition, and none of them is a declared coverage flag.
func TestSharedSurfaceIsClassifiedPerEntry(t *testing.T) {
	t.Parallel()

	t.Run("empty surface reports nothing and covers no agent", func(t *testing.T) {
		t.Parallel()
		root := seedSharedSurfaceProject(t)
		if err := os.MkdirAll(filepath.Join(root, ".agents", "skills"), 0o755); err != nil {
			t.Fatal(err)
		}
		report := inventoryProject(t, root)
		if len(report.SharedSkills) != 0 {
			t.Fatalf("sharedSkills = %#v", report.SharedSkills)
		}
		for _, agent := range report.Agents {
			if agent.ID == "agents" {
				t.Fatal("the shared surface is still reported as an agent")
			}
		}
	})

	t.Run("a declared Tessl link is removable", func(t *testing.T) {
		t.Parallel()
		root := seedSharedSurfaceProject(t)
		linkShared(t, root, "tessl__review-change", "../../.tessl/plugins/example/alpha/skills/review-change")
		report := inventoryProject(t, root)
		if !hasSharedSkill(report.SharedSkills, ".agents/skills/tessl__review-change", SharedSkillRemovable, "") {
			t.Fatalf("sharedSkills = %#v", report.SharedSkills)
		}
	})

	t.Run("a hand-written entry is never inspected further", func(t *testing.T) {
		t.Parallel()
		root := seedSharedSurfaceProject(t)
		writeFile(t, root, ".agents/skills/my-skill/SKILL.md", []byte("# Mine\n"), 0o644)
		report := inventoryProject(t, root)
		if !hasSharedSkill(report.SharedSkills, ".agents/skills/my-skill", SharedSkillUser, reasonSharedUserEntry) {
			t.Fatalf("sharedSkills = %#v", report.SharedSkills)
		}
	})

	t.Run("a real directory is retained", func(t *testing.T) {
		t.Parallel()
		root := seedSharedSurfaceProject(t)
		writeFile(t, root, ".agents/skills/tessl__review-change/SKILL.md", []byte("# Review\n"), 0o644)
		report := inventoryProject(t, root)
		if !hasSharedSkill(report.SharedSkills, ".agents/skills/tessl__review-change", SharedSkillRetained, reasonSharedNonSymlink) {
			t.Fatalf("sharedSkills = %#v", report.SharedSkills)
		}
	})

	t.Run("an escaping link is retained without following it", func(t *testing.T) {
		t.Parallel()
		root := seedSharedSurfaceProject(t)
		linkShared(t, root, "tessl__review-change", "../../../elsewhere/review")
		report := inventoryProject(t, root)
		if !hasSharedSkill(report.SharedSkills, ".agents/skills/tessl__review-change", SharedSkillRetained, reasonSkillEscape) {
			t.Fatalf("sharedSkills = %#v", report.SharedSkills)
		}
	})

	t.Run("a link outside .tessl is retained", func(t *testing.T) {
		t.Parallel()
		root := seedSharedSurfaceProject(t)
		writeFile(t, root, "team/skills/review/SKILL.md", []byte("# Team\n"), 0o644)
		linkShared(t, root, "tessl__review-change", "../../team/skills/review")
		report := inventoryProject(t, root)
		if !hasSharedSkill(report.SharedSkills, ".agents/skills/tessl__review-change", SharedSkillRetained, reasonSharedForeign) {
			t.Fatalf("sharedSkills = %#v", report.SharedSkills)
		}
	})

	t.Run("a tessl__ link through shortcut/.. is not retired", func(t *testing.T) {
		t.Parallel()
		root := seedSharedSurfaceProject(t)
		if err := os.MkdirAll(filepath.Join(root, "team", "stage"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("team/stage", filepath.Join(root, "shortcut")); err != nil {
			t.Fatal(err)
		}
		linkShared(t, root, "tessl__review-change", "../../shortcut/../.tessl/plugins/example/alpha/skills/review-change")
		report := inventoryProject(t, root)
		if hasSharedSkill(report.SharedSkills, ".agents/skills/tessl__review-change", SharedSkillRemovable, "") {
			t.Fatalf("shortcut/.. classified as removable: %#v", report.SharedSkills)
		}
		if !hasSharedSkill(report.SharedSkills, ".agents/skills/tessl__review-change", SharedSkillRetained, reasonSharedUnprovenTarget) {
			t.Fatalf("sharedSkills = %#v", report.SharedSkills)
		}
	})

	t.Run("a link naming undeclared Tessl state blocks", func(t *testing.T) {
		t.Parallel()
		root := seedSharedSurfaceProject(t)
		linkShared(t, root, "tessl__gone", "../../.tessl/plugins/example/alpha/skills/gone")
		report := inventoryProject(t, root)
		if !hasSharedSkill(report.SharedSkills, ".agents/skills/tessl__gone", SharedSkillBlocked, reasonOrphanNative) {
			t.Fatalf("sharedSkills = %#v", report.SharedSkills)
		}
	})

	t.Run("a symlinked surface directory is refused", func(t *testing.T) {
		t.Parallel()
		root := seedSharedSurfaceProject(t)
		writeFile(t, root, "elsewhere/keep.md", []byte("keep\n"), 0o644)
		if err := os.MkdirAll(filepath.Join(root, ".agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../elsewhere", filepath.Join(root, ".agents", "skills")); err != nil {
			t.Fatal(err)
		}
		_, err := Inventory(openSnapshot(t, root))
		var symlinkErr *SharedSurfaceSymlinkError
		if !errors.As(err, &symlinkErr) {
			t.Fatalf("Inventory() error = %v, want a shared-surface refusal", err)
		}
		if !strings.Contains(err.Error(), "replace it with a real directory") {
			t.Fatalf("refusal is not actionable: %v", err)
		}
	})
}

// TestMCPClassificationNeedsNameAndShape is D12, D21, D22, D23 and D26 at the
// inventory layer.
func TestMCPClassificationNeedsNameAndShape(t *testing.T) {
	t.Parallel()

	const token = "s3cr3t-token-do-not-print"
	const canonical = `{"mcpServers":{"tessl":{"type":"stdio","command":"tessl","args":["mcp","start"]}}}`
	canonicalRoot := seedSharedSurfaceProject(t)
	writeFile(t, canonicalRoot, ".mcp.json", []byte(canonical), 0o644)
	var canonicalDigest string
	for _, entry := range inventoryProject(t, canonicalRoot).MCP {
		if entry.Path == ".mcp.json" && entry.Disposition == MCPCanonical {
			canonicalDigest = entry.Digest
		}
	}
	if canonicalDigest == "" {
		t.Fatal("canonical entry has no digest")
	}
	for _, testCase := range []struct {
		name        string
		path        string
		document    string
		disposition string
		reason      string
		absent      bool
	}{
		{
			name:        "canonical entry reordered",
			path:        ".mcp.json",
			document:    `{"mcpServers":{"tessl":{"args":["mcp","start"],"command":"tessl","type":"stdio"}}}`,
			disposition: MCPCanonical, reason: reasonMCPRetiredShape,
		},
		{
			name:     "differently named server",
			path:     ".mcp.json",
			document: `{"mcpServers":{"tessl-proxy":{"type":"stdio","command":"tessl","args":["mcp","start"]}}}`,
			absent:   true,
		},
		{
			name:        "extra argument",
			path:        ".mcp.json",
			document:    `{"mcpServers":{"tessl":{"type":"stdio","command":"tessl","args":["mcp","start","--verbose"]}}}`,
			disposition: MCPAmbiguous, reason: reasonMCPArgs,
		},
		{
			name:        "environment block",
			path:        ".mcp.json",
			document:    `{"mcpServers":{"tessl":{"type":"stdio","command":"tessl","args":["mcp","start"],"env":{"TOKEN":"` + token + `"}}}}`,
			disposition: MCPAmbiguous, reason: reasonMCPExtraKeys,
		},
		{
			name:        "malformed document",
			path:        ".mcp.json",
			document:    `{"mcpServers":{"tessl":`,
			disposition: MCPAmbiguous, reason: reasonMCPMalformed,
		},
		{name: "syntax error", path: ".mcp.json", document: `{"mcpServers":,}`, disposition: MCPAmbiguous, reason: reasonMCPMalformed},
		{name: "trailing document", path: ".mcp.json", document: canonical + " {}", disposition: MCPAmbiguous, reason: reasonMCPMalformed},
		{name: "trailing garbage", path: ".mcp.json", document: canonical + " garbage", disposition: MCPAmbiguous, reason: reasonMCPMalformed},
		{
			name:        "unsupported agent config",
			path:        ".vscode/mcp.json",
			document:    `{"mcpServers":{"tessl":{"type":"stdio","command":"tessl","args":["mcp","start"]}}}`,
			disposition: MCPForeign, reason: reasonMCPUnsupported,
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			root := seedSharedSurfaceProject(t)
			writeFile(t, root, testCase.path, []byte(testCase.document+"\n"), 0o644)
			report := inventoryProject(t, root)
			if testCase.absent {
				for _, entry := range report.MCP {
					if entry.Path == testCase.path {
						t.Fatalf("unexpected MCP record: %#v", entry)
					}
				}
				return
			}
			if !hasMCPEntry(report.MCP, testCase.path, testCase.disposition, testCase.reason) {
				t.Fatalf("mcp = %#v", report.MCP)
			}
			for _, entry := range report.MCP {
				if entry.Path != testCase.path {
					continue
				}
				switch testCase.reason {
				case reasonMCPRetiredShape:
					if entry.Digest != canonicalDigest {
						t.Errorf("reordered entry digest = %q, want %q", entry.Digest, canonicalDigest)
					}
				case reasonMCPArgs:
					if entry.Digest == "" || entry.Digest == canonicalDigest {
						t.Errorf("changed argument digest = %q, canonical = %q", entry.Digest, canonicalDigest)
					}
				case reasonMCPMalformed:
					if !strings.Contains(entry.Detail, "byte offset") ||
						strings.Contains(entry.Detail, "mcpServers") || strings.Contains(entry.Detail, "garbage") {
						t.Errorf("detail = %q, want a sanitized byte offset", entry.Detail)
					}
				}
			}
			assertNoMCPSecret(t, report, token)
		})
	}
}

// assertNoMCPSecret proves the inventory reports identifiers about an entry,
// never its content, in both rendered forms.
func assertNoMCPSecret(t *testing.T, report Report, token string) {
	t.Helper()
	text := FormatText(report)
	if strings.Contains(text, token) {
		t.Fatalf("inventory text leaked the credential:\n%s", text)
	}
	if strings.Contains(text, "/usr/local/bin/tessl") || strings.Contains(text, "--verbose") {
		t.Fatalf("inventory text rendered entry content:\n%s", text)
	}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), token) {
		t.Fatalf("inventory JSON leaked the credential:\n%s", encoded)
	}
}

// TestGitHubMCPEvidenceCoversTheGitHubAgent is R8: `.github/mcp.json` was
// recognized as MCP evidence but fed no coverage entry, so an MCP-only GitHub
// consumer finalized with its `tessl mcp start` integration left behind.
func TestGitHubMCPEvidenceCoversTheGitHubAgent(t *testing.T) {
	t.Parallel()

	root := seedSharedSurfaceProject(t)
	writeFile(t, root, ".github/mcp.json", []byte(`{"mcpServers":{"tessl":{"type":"stdio","command":"tessl","args":["mcp","start"]}}}`+"\n"), 0o644)
	report := inventoryProject(t, root)

	covered := false
	for _, agent := range report.Agents {
		if agent.ID != "github" {
			continue
		}
		covered = true
		if agent.Covered {
			t.Fatal("github must stay uncovered")
		}
		if !hasEvidence(agent.Evidence, ".github/mcp.json") {
			t.Fatalf("github evidence = %v", agent.Evidence)
		}
	}
	if !covered {
		t.Fatalf("github agent missing from %#v", report.Agents)
	}
	// The file stays outside the three supported mutation paths.
	if !hasMCPEntry(report.MCP, ".github/mcp.json", MCPForeign, reasonMCPUnsupported) {
		t.Fatalf("mcp = %#v", report.MCP)
	}
	if _, known := MCPRetirementConfig(".github/mcp.json"); known {
		t.Fatal(".github/mcp.json must not be a retirement mutation target")
	}
}

func hasEvidence(evidence []string, want string) bool {
	for _, item := range evidence {
		if item == want {
			return true
		}
	}
	return false
}
