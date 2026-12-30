package realizeapp

import (
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func TestReceiptDestinationsCountFoldersAndNameSharedFiles(t *testing.T) {
	var operations []realize.Operation
	for _, path := range []string{
		".claude/skills/one/SKILL.md", ".claude/skills/one/check.sh", ".claude/skills/two/SKILL.md",
		".claude/hooks/a.sh", ".claude/settings.json", ".codex/config.toml",
		"AGENTS.md", "AGENTS.md", "CLAUDE.md",
		"agents.yaml", ".agents/registry.lock", ".agents/.acr-applied.json", ".git/info/exclude",
	} {
		operations = append(operations, realize.Operation{Path: path, Kind: realize.OperationCreate})
	}
	operations = append(operations, realize.Operation{Path: ".cursor/rules/kept.mdc", Kind: realize.OperationPreserve})

	got := receiptDestinations("", operations)
	if want := ".claude/ (4 items), .codex/ (1 item), AGENTS.md, CLAUDE.md"; got != want {
		t.Errorf("destinations = %q, want %q", got, want)
	}
}

func TestReceiptDestinationsWrapAtEightyColumns(t *testing.T) {
	var operations []realize.Operation
	for _, folder := range []string{".agent", ".agents", ".claude", ".codex", ".cursor", ".github", ".grok"} {
		operations = append(operations, realize.Operation{Path: folder + "/skills/x/SKILL.md", Kind: realize.OperationCreate})
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md", "GEMINI.md"} {
		operations = append(operations, realize.Operation{Path: name, Kind: realize.OperationUpdate})
	}
	for _, prefix := range []string{"", "Removed from: "} {
		lines := strings.Split(receiptDestinations(prefix, operations), "\n")
		if len(lines) > 3 || !strings.HasPrefix(lines[0], prefix+".agent/ (") {
			t.Errorf("receipt takes %d lines: %q", len(lines), lines)
		}
		for _, line := range lines {
			if len(line) > 80 {
				t.Errorf("line is %d columns: %q", len(line), line)
			}
		}
	}
}
