package realizeapp

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// agentFileChange reports an operation that writes or removes a file agents
// read. The git exclude and ACR's own state files are not package content.
func agentFileChange(operation realize.Operation) bool {
	path := operation.Path
	return operation.Kind != realize.OperationPreserve && path != dependency.ProjectFilename && path != dependency.LockFilename &&
		!strings.HasPrefix(path, ".git/") && !strings.HasPrefix(path, ".agents/.")
}

// receiptItem collapses a path to the item the receipt counts: a skill folder
// or the file itself.
func receiptItem(path string) string {
	parts := strings.Split(path, "/")
	if i := slices.Index(parts, "skills"); i >= 0 && i+2 < len(parts) {
		parts = parts[:i+2]
	}
	return strings.Join(parts, "/")
}

// splitRemoved separates operations into those that wrote something, those that
// left an item gone, and tracked files that stay unchanged while ownership ends.
// A removal that keeps the file's remaining text, or that drops one file from a
// skill that survives, is a write.
func splitRemoved(plan realize.Plan) (written, removed, kept []realize.Operation) {
	surviving := map[string]bool{}
	for _, target := range plan.NextLedger.Targets {
		surviving[receiptItem(target.Path)] = true
	}
	for _, operation := range plan.Operations {
		switch {
		case operation.Kind == realize.OperationRemove && operation.AfterHash != "" && operation.AfterHash == operation.BeforeHash:
			kept = append(kept, operation)
		case operation.Kind == realize.OperationRemove && operation.AfterHash == "" && !surviving[receiptItem(operation.Path)]:
			removed = append(removed, operation)
		default:
			written = append(written, operation)
		}
	}
	return written, removed, kept
}

// keptLine names tracked files that a removal left on disk.
func keptLine(kept []realize.Operation, dryRun bool) string {
	destinations := receiptDestinations("", kept)
	if destinations == "" {
		return ""
	}
	verb := "Kept "
	if dryRun {
		verb = "Would keep "
	}
	return "\n" + verb + "(tracked by Git, no longer managed by ACR):\n" + destinations
}

// receiptDestinations names the places operations touch: an item count per agent folder
// and each root file by name after prefix, wrapped to 80 columns. A skill is
// one item, and a file several packages share is named once. It is empty when
// operations touch no agent file.
func receiptDestinations(prefix string, operations []realize.Operation) string {
	items := map[string]bool{}
	for _, operation := range operations {
		path := operation.Path
		if !agentFileChange(operation) {
			continue
		}
		items[receiptItem(path)] = true
	}
	counts := map[string]int{}
	for item := range items {
		folder, _, nested := strings.Cut(item, "/")
		if nested {
			folder += "/"
		}
		counts[diagnostic.Escape(folder)]++
	}
	if len(counts) == 0 {
		return ""
	}
	text, width := prefix, len(prefix)
	for i, name := range slices.Sorted(maps.Keys(counts)) {
		if strings.HasSuffix(name, "/") {
			unit := "items"
			if counts[name] == 1 {
				unit = "item"
			}
			name = fmt.Sprintf("%s (%d %s)", name, counts[name], unit)
		}
		switch {
		case i == 0:
		case width+2+len(name) > 80:
			text, width = text+",\n", 0
		default:
			text, width = text+", ", width+2
		}
		text, width = text+name, width+len(name)
	}
	return text
}
