package migrateapp

import (
	"fmt"
	"github.com/jbaruch/agentic-context-registry/internal/commandline"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/migrate"
)

// MCP blocker codes.
const (
	blockerMCPAmbiguous = "mcp-ambiguous"
	blockerMCPMalformed = "mcp-malformed-config"
	blockerMCPOwnership = "mcp-ownership-changed"
	blockerMCPLayout    = "mcp-unsupported-representation"
)

// malformedConfigBlockers reports the supported agent configs that do not
// parse. A config ACR cannot read is a refusal, and it has to be raised before
// realization: the preservation compiler reaches the same file first and would
// fail the whole command with a decoder message instead of the blocker report
// finalization owes the operator.
func malformedConfigBlockers(projectDirectory string, inventory migrate.Report) []migrate.Blocker {
	var blockers []migrate.Blocker
	for _, entry := range inventory.MCP {
		if entry.Disposition != migrate.MCPAmbiguous || entry.Reason != "malformed-config" {
			continue
		}
		detail, displayDetail := mcpBlockerDetail(entry)
		blockers = append(blockers, migrate.Blocker{
			Code: blockerMCPMalformed, Path: entry.Path, Kind: "structured-entry",
			Detail: detail, DisplayDetail: displayDetail,
			Remedy: fmt.Sprintf("repair %s so it parses, then re-run '%s'", entry.Path, commandline.Project(projectDirectory, nil, "migrate", "tessl", "--finalize")),
		})
	}
	return blockers
}

// malformedConfigRetentions names the same files as deliberately untouched.
func malformedConfigRetentions(inventory migrate.Report) []migrate.RetentionRecord {
	var retained []migrate.RetentionRecord
	for _, entry := range inventory.MCP {
		if entry.Disposition != migrate.MCPAmbiguous || entry.Reason != "malformed-config" {
			continue
		}
		retained = append(retained, migrate.RetentionRecord{Path: entry.Path, Kind: "structured-entry", Reason: entry.Reason})
	}
	return retained
}

// Retirement contract for the Tessl MCP server entry in each supported
// agent's config, spliced inside the same finalization transaction as every
// other edit.
//
// Only an entry keyed exactly tessl whose whole object matches the shape real
// Tessl writes is retired. A user's differently named server survives whatever
// command it runs, and an entry keyed tessl that ACR cannot prove is retained
// byte for byte and blocks with a remedy — deleting it on the strength of its
// name would destroy configuration ACR never authored.
//
// Diagnostics name the file, the container, the key, the field names and a
// digest. No command string, argument value or environment value is ever
// carried out of this function: an MCP entry can hold a credential, and these
// records reach stdout, the JSON envelope and CI logs.
// mcpRetirementDecisions classifies every MCP record the inventory produced
// into the hosts whose canonical entry may be retired, the evidence retained,
// and the refusals. It plans no splice: the splice is composed against the
// exact bytes planning reads for that host, so ownership is bound to what the
// transaction will actually accept as its before-image.
func mcpRetirementDecisions(projectDirectory string, inventory migrate.Report) (map[string]migrate.MCPEntry, []migrate.RetentionRecord, []migrate.Blocker) {
	canonical := make(map[string]migrate.MCPEntry)
	var retained []migrate.RetentionRecord
	var blockers []migrate.Blocker
	for _, entry := range inventory.MCP {
		switch entry.Disposition {
		case migrate.MCPForeign:
			// An unsupported agent's config is evidence, never a mutation
			// target: ACR does not own that surface and cannot replace it.
			retained = append(retained, migrate.RetentionRecord{Path: entry.Path, Kind: "mcp-config", Reason: entry.Reason})
		case migrate.MCPAmbiguous:
			code := blockerMCPAmbiguous
			remedy := fmt.Sprintf("remove the %q server from %s yourself, then re-run '%s'", entry.Key, entry.Path, commandline.Project(projectDirectory, nil, "migrate", "tessl", "--finalize"))
			if entry.Reason == "malformed-config" {
				code = blockerMCPMalformed
				remedy = fmt.Sprintf("repair %s so it parses, then re-run '%s'", entry.Path, commandline.Project(projectDirectory, nil, "migrate", "tessl", "--finalize"))
			}
			retained = append(retained, migrate.RetentionRecord{
				Path: entry.Path, Kind: "structured-entry", ID: entry.Container + "." + entry.Key, Reason: entry.Reason,
			})
			detail, displayDetail := mcpBlockerDetail(entry)
			blockers = append(blockers, migrate.Blocker{
				Code: code, Path: entry.Path, Kind: "structured-entry", ID: entry.Container + "." + entry.Key,
				Detail: detail, DisplayDetail: displayDetail, Remedy: remedy,
			})
		case migrate.MCPCanonical:
			canonical[entry.Path] = entry
		}
	}
	return canonical, retained, blockers
}

// mcpLayoutBlocker refuses an entry ACR identified but cannot address. The
// same canonical object written as an inline table has no header and no
// per-field location to splice; refusing is the safe outcome, and it must be
// reported as a refusal rather than surface as a planning failure.
func mcpLayoutBlocker(projectDirectory string, entry migrate.MCPEntry) migrate.Blocker {
	return migrate.Blocker{
		Code: blockerMCPLayout, Path: entry.Path, Kind: "structured-entry", ID: entry.Container + "." + entry.Key,
		Detail: "the " + entry.Key + " entry is not written as its own table, which this removal cannot address",
		Remedy: fmt.Sprintf("remove the %q server from %s yourself, then re-run '%s'", entry.Key, entry.Path, commandline.Project(projectDirectory, nil, "migrate", "tessl", "--finalize")),
	}
}

// mcpOwnershipBlocker refuses a host whose Tessl entry no longer matches the
// evidence the inventory classified.
func mcpOwnershipBlocker(projectDirectory string, entry migrate.MCPEntry, reason string) migrate.Blocker {
	return migrate.Blocker{
		Code: blockerMCPOwnership, Path: entry.Path, Kind: "structured-entry", ID: entry.Container + "." + entry.Key,
		Detail: "the " + entry.Key + " entry changed after it was inventoried: " + reason,
		Remedy: fmt.Sprintf("re-run '%s' to re-inventory %s, then finalize", commandline.Project(projectDirectory, nil, "migrate", "tessl", "--vendor-unmapped"), entry.Path),
	}
}

// mcpBlockerDetail keeps raw evidence for JSON and limits the field-name list
// for display. The reason, parse coordinates and digest are generated by ACR.
func mcpBlockerDetail(entry migrate.MCPEntry) (string, string) {
	detail := entry.Reason
	if entry.Detail != "" {
		detail += "; " + entry.Detail
	}
	display := diagnostic.Escape(entry.Reason)
	if entry.Detail != "" {
		display += "\n" + diagnostic.Escape(entry.Detail)
	}
	if len(entry.Fields) != 0 {
		fields := strings.Join(entry.Fields, ", ")
		detail += "; fields present: " + fields
		display += "\nfields present: " + migrate.DiagnosticToken(fields)
	}
	if entry.Digest != "" {
		entryDigest := "; entry " + entry.Digest
		detail += entryDigest
		display += "\nentry " + entry.Digest
	}
	return detail, display
}
