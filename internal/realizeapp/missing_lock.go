package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const restoreUninstallLock = "Nothing was written. Restore the reviewed .agents/registry.lock and retry uninstall."

// Plan the declared installation without applying it. Only adopt targets
// already present exactly as planned, before planning the ordinary prune.
func (service *Service) rebuildOwnership(ctx context.Context, root *os.Root, state *dependency.State, removal *uninstallRecovery) ([]adapter.Notice, error) {
	if len(state.Project.Agents) == 0 {
		return nil, nil
	}
	preview, err := service.runRootStateFrom(ctx, root, *state, nil, *state, nil, realize.ModeDryRun, nil, nil, nil, nil)
	if err != nil {
		var planConflict *realize.ConflictError
		var contentConflict *preserve.ConflictError
		var incompatible *manifest.CompatibilityError
		if errors.As(err, &planConflict) || errors.As(err, &contentConflict) || errors.As(err, &incompatible) {
			return nil, diagnostic.WithAdvice(err, restoreUninstallLock)
		}
		return nil, err
	}
	snapshot := adapter.SnapshotFromRoot(root)
	evidence, err := readCheckoutEvidence(ctx, root, preview.Plan.NextLedger, realize.ModeDryRun)
	if err != nil {
		return nil, err
	}
	planned := make(map[string]realize.Target, len(preview.Plan.NextLedger.Targets))
	for _, target := range preview.Plan.NextLedger.Targets {
		planned[target.Path] = target
	}
	for _, prior := range evidence.bound.Targets {
		for _, entry := range prior.Entries {
			if removedEntry(entry, removal.source, false) && !slices.ContainsFunc(planned[prior.Path].Entries, func(e realize.Entry) bool {
				return e.Source == entry.Source && e.ArtifactID == entry.ArtifactID && e.ArtifactKind == entry.ArtifactKind && e.SourcePath == entry.SourcePath && e.Adapter == entry.Adapter
			}) {
				return nil, missingLockConflict(prior.Path, "the resolved package no longer declares this installed artifact")
			}
		}
	}
	ledger := evidence.comparison
	ledger.Targets = nil
	formats := priorConfigOptions(preview.Plan.NextLedger)
	tracked, err := realize.RootTrackedPaths(ctx, root, slices.Collect(maps.Keys(formats)))
	if err != nil {
		return nil, err
	}
	var kept []adapter.Notice
	for _, target := range evidence.comparison.Targets {
		file, err := snapshot.ReadFile(target.Path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if tracked[target.Path] && hasStructuredEntry(target.Entries) {
			target.Ownership = realize.OwnershipShared
			target.Excluded = false
		}
		if file.Hash != target.OutputHash || uint32(file.Mode.Perm()) != target.Mode {
			if slices.ContainsFunc(target.Entries, func(e realize.Entry) bool {
				return e.ArtifactKind == realize.ArtifactManagedBlock && removedEntry(e, removal.source, false)
			}) {
				if err := preserve.VerifyMarkdownProjectOwnership(target.Path, file.Content, &target); err != nil {
					return nil, diagnostic.WithAdvice(err, restoreUninstallLock)
				}
				target.Ownership = realize.OwnershipShared
				target.Excluded = false
				target.OutputHash = file.Hash
				target.Mode = uint32(file.Mode.Perm())
				ledger.Targets = append(ledger.Targets, target)
				continue
			}
			if options, ok := formats[target.Path]; ok {
				matches, err := preserve.MatchingConfigEntries(options.ConfigFormat, file, target.Entries)
				if err != nil {
					return nil, err
				}
				for _, entry := range target.Entries {
					if slices.Contains(matches, entry) {
						continue
					}
					if removedEntry(entry, removal.source, false) {
						return nil, missingLockConflict(target.Path, "cannot verify the departing package’s hook registration")
					}
					kept = append(kept, adapter.Notice{Code: "uninstall_unverified_hook", Path: target.Path,
						Message: fmt.Sprintf("Could not verify %s hook %s. Review its existing registration before running acr realize.", entry.Source, entry.ArtifactID)})
				}
				if len(matches) > 0 {
					target.Entries = matches
					target.Ownership = realize.OwnershipShared
					target.Excluded = false
					target.Mode = uint32(file.Mode.Perm())
					target.OutputHash = file.Hash
					ledger.Targets = append(ledger.Targets, target)
					retained := slices.DeleteFunc(slices.Clone(matches), func(entry realize.Entry) bool {
						return removedEntry(entry, removal.source, false)
					})
					intent, notices, err := adapter.CompilePackageRemoval(ctx, snapshot, preserve.NewCompiler(), target, retained, options)
					if err != nil {
						return nil, err
					}
					removal.edited = append(removal.edited, *intent)
					kept = append(kept, notices...)
					continue
				}
			}
			removal.edited = append(removal.edited, realize.Intent{Action: realize.ActionPreserve, Path: target.Path, Owner: target.Owner})
			kept = append(kept, adapter.Notice{Code: "uninstall_kept_edit", Path: target.Path, Message: "Kept edited target. Back up your edits before running acr realize, install or update."})
			continue
		}
		ledger.Targets = append(ledger.Targets, target)
	}
	ledger.SchemaVersion = ledger.RequiredSchemaVersion()
	return kept, state.Lock.RecoverRealization(ledger)
}

func missingLockConflict(path, reason string) error {
	return &realize.ConflictError{Operations: []realize.Operation{{
		Kind: realize.OperationConflict, Path: path, Reason: reason + "; " + restoreUninstallLock,
		Advice: restoreUninstallLock,
	}}}
}
