package realizeapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func missingLockRefusal(ctx context.Context, cause error, reason, command string) error {
	failure := cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict}
	if cause != nil {
		var classified *cli.Error
		if errors.As(realizationError(ctx, cause, cli.CommandUninstall), &classified) {
			failure = *classified
		}
	}
	failure.Cause, failure.TextMessage = cause, ""
	failure.Message = "Nothing was written. " + reason + "\n" + command
	return cli.NewActionableError(failure)
}

// Use the ordinary removal planner only after the preview accounts for the
// installed package. A partial match cannot authorize a prune.
func (service *Service) rebuildOwnership(ctx context.Context, root *os.Root, state *dependency.State, source string, lockOnly bool) error {
	retry := cli.RecoveryCommand(ctx, cli.CommandUninstall, nil)
	refuse := func(err error, reason string) error {
		return missingLockRefusal(ctx, err, reason+" Restore the reviewed .agents/registry.lock and retry.", retry)
	}
	preview, err := service.runRootStateFrom(ctx, root, *state, nil, *state, nil, realize.ModeDryRun, nil, nil, nil, nil)
	if err != nil {
		var incompatible *manifest.CompatibilityError
		var unavailable *MaterializationError
		switch {
		case errors.As(err, &incompatible):
			return missingLockRefusal(ctx, err, fmt.Sprintf("%s on %s: %s. Retry on a supported host.", incompatible.Source, incompatible.TargetOS, incompatible.Reason), retry)
		case errors.As(err, &unavailable):
			return lockRebuildError(ctx, err, *state)
		default:
			return refuse(err, diagnostic.Escape(err.Error()))
		}
	}
	ledger := preview.Plan.NextLedger
	evidence, err := readCheckoutEvidence(ctx, root, ledger, realize.ModeDryRun)
	if err != nil {
		return refuse(err, diagnostic.Escape(err.Error()))
	}
	planned := make(map[string]realize.Target, len(ledger.Targets))
	for _, target := range ledger.Targets {
		planned[target.Path] = target
	}
	tracked, err := realize.RootTrackedPaths(ctx, root, slices.Sorted(maps.Keys(planned)))
	if err != nil {
		return refuse(err, diagnostic.Escape(err.Error()))
	}
	for _, prior := range evidence.bound.Targets {
		for _, entry := range prior.Entries {
			if removedEntry(entry, source, false) && !slices.ContainsFunc(planned[prior.Path].Entries, func(e realize.Entry) bool {
				return e.Source == entry.Source && e.ArtifactID == entry.ArtifactID && e.ArtifactKind == entry.ArtifactKind && e.SourcePath == entry.SourcePath && e.Adapter == entry.Adapter
			}) {
				return refuse(nil, "The resolved package no longer declares the installed artifact at "+prior.Path+".")
			}
		}
	}
	snapshot := adapter.SnapshotFromRoot(root)
	found := false
	ledger = evidence.comparison
	for i, target := range ledger.Targets {
		file, err := snapshot.ReadFile(target.Path)
		if errors.Is(err, os.ErrNotExist) {
			return missingLockRefusal(ctx, nil, "Missing installed output at "+target.Path+". To establish ownership, install the declared packages:",
				"acr install --project "+diagnostic.SingleQuote(root.Name()))
		}
		if err != nil || file.Hash != target.OutputHash || uint32(file.Mode.Perm()) != target.Mode {
			return refuse(err, "Cannot verify installed output at "+target.Path+".")
		}
		if tracked[target.Path] || state.Project.TrackRealized {
			if !slices.ContainsFunc(evidence.bound.Targets, func(t realize.Target) bool {
				return t.Path == target.Path && t.OutputHash == file.Hash && t.Mode == target.Mode
			}) {
				return refuse(nil, "Tracked output at "+target.Path+" lacks a matching checkout receipt.")
			}
			if hasStructuredEntry(target.Entries) {
				ledger.Targets[i].Ownership = realize.OwnershipShared
				ledger.Targets[i].Excluded = false
			}
		}
		for _, entry := range target.Entries {
			if removedEntry(entry, source, false) {
				found = true
				if lockOnly && entry.ArtifactKind == realize.ArtifactStructuredEntry {
					return missingLockRefusal(ctx, nil, "A package hook is still registered. Retry without --lock-only:",
						"acr uninstall --project "+diagnostic.SingleQuote(root.Name())+" -- "+diagnostic.ShellQuote(source))
				}
			}
		}
	}
	if !found {
		return refuse(nil, "Cannot verify any installed output for "+source+".")
	}
	// A newer release or agent selection may omit a live hook. Remove all
	// previewed entries in memory and look for ACR hooks left unaccounted for.
	for _, path := range slices.Sorted(maps.Keys(nativeHookFormats)) {
		file, err := snapshot.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return refuse(err, "Cannot inspect "+path+".")
		}
		remainder := file.Content
		if target := planned[path]; hasStructuredEntry(target.Entries) {
			target.Ownership = realize.OwnershipShared
			intent, _, err := adapter.CompilePackageRemoval(ctx, snapshot, preserve.NewCompiler(), target, nil, adapter.TargetOptions{ConfigFormat: nativeHookFormats[path]})
			if err != nil {
				return refuse(err, "Cannot verify registrations at "+path+".")
			}
			remainder = intent.Content
		}
		if bytes.Contains(remainder, []byte("acr__")) {
			return refuse(nil, "Cannot account for every ACR registration at "+path+".")
		}
	}
	return state.Lock.RecoverRealization(ledger)
}
