package realizeapp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

func missingLockRefusal(state dependency.State, source, reason string) error {
	next := "Restore the reviewed .agents/registry.lock, then retry this uninstall."
	state.Lock.Dependencies = nil // The install command will read the working tree.
	if command := dependency.RecoveryInstallCommand(state); command != "" {
		next = fmt.Sprintf("Run '%s', then retry 'acr uninstall %s' with the same options.", command, source)
	}
	return cli.NewActionableError(cli.Error{ExitCode: cli.ExitConflict, Code: "realization_conflict", Message: fmt.Sprintf("Removal stopped. %s. Nothing was written.\n%s", reason, next)})
}

func recoverRemovalLedger(ctx context.Context, root *os.Root, state dependency.State, source string) (realize.Ledger, error) {
	var ledger realize.Ledger
	ledger.SchemaVersion = realize.CurrentLedgerSchemaVersion
	if err := refuseTrackedApplied(ctx, root); err != nil {
		return ledger, err
	}
	receipt, exists, err := realize.ReadRootStateFile(root, appliedPath)
	if err != nil {
		return ledger, missingLockRefusal(state, source, err.Error())
	}
	boundPaths := map[string]bool{}
	if exists {
		var bound realize.Ledger
		ledger, bound, err = realize.AppliedReceiptEvidence(root, receipt.Content)
		if err != nil {
			return ledger, missingLockRefusal(state, source, appliedPath+" cannot verify ownership: "+err.Error())
		}
		for _, target := range bound.Targets {
			boundPaths[target.Path] = true
		}
	}

	indexed, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return ledger, err
	}
	records := map[string]realize.Target{}
	for _, target := range ledger.Targets {
		records[target.Path] = target
	}
	for _, target := range indexed.Targets {
		// Keep a newer checkout receipt when its exact file still exists.
		// Git supplies the other records, including shared targets.
		if !boundPaths[target.Path] {
			records[target.Path] = target
		}
		boundPaths[target.Path] = true
	}
	ledger.Targets = nil
	for _, name := range slices.Sorted(maps.Keys(records)) {
		ledger.Targets = append(ledger.Targets, records[name])
	}
	snapshot := adapter.SnapshotFromRoot(root)
	owners, shared := retainedOutputs(ledger)
	owners = append(owners, state.Project.Agents...)
	slices.Sort(owners)
	traces, err := nativeTraces(snapshot, slices.Compact(owners), shared || state.Project.SharedSkills, realize.ModeApply)
	if err != nil {
		return ledger, missingLockRefusal(state, source, err.Error())
	}
	byPath := make(map[string][]nativeTrace)
	for _, trace := range traces {
		byPath[trace.path] = append(byPath[trace.path], trace)
	}
	verified := make(map[string]realize.Target)
	unproven := map[string]bool{}
	for _, target := range ledger.Targets {
		// Uninstall cannot adopt receipt claims for a different dependency.
		if slices.ContainsFunc(target.Entries, func(e realize.Entry) bool {
			return !builtinUninstallEntry(e, true) && !slices.ContainsFunc(state.Project.Dependencies, func(d dependency.Declaration) bool { return d.Source == e.Source })
		}) {
			continue
		}
		owned := slices.ContainsFunc(target.Entries, func(e realize.Entry) bool { return e.Source == source })
		file, err := snapshot.ReadFile(target.Path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return ledger, missingLockRefusal(state, source, err.Error())
		}
		recovered, ok := recoverNativeTarget(target, byPath[target.Path], file, boundPaths[target.Path])
		if ok {
			verified[target.Path] = recovered
		} else if owned {
			unproven[target.Path] = true
		}
	}
	for _, trace := range traces {
		target, ok := verified[trace.path]
		if ok && slices.ContainsFunc(target.Entries, func(entry realize.Entry) bool { return traceMatchesEntry(trace, entry) }) {
			continue
		}
		if trace.from(source) || compactArtifactName.MatchString(trace.name) {
			unproven[trace.path] = true
		}
	}
	if len(unproven) > 0 {
		return ledger, missingLockRefusal(state, source, "The missing lock leaves no matching ownership hash for "+pathSummary(slices.Sorted(maps.Keys(unproven))))
	}
	ledger.Targets = nil
	for _, name := range slices.Sorted(maps.Keys(verified)) {
		ledger.Targets = append(ledger.Targets, verified[name])
	}
	ledger.SchemaVersion = ledger.RequiredSchemaVersion()
	return ledger, nil
}

func traceMatchesEntry(trace nativeTrace, entry realize.Entry) bool {
	if trace.source != "" {
		return trace.source == entry.Source && trace.name == entry.ArtifactID && entry.ArtifactKind == realize.ArtifactManagedBlock
	}
	if strings.HasPrefix(trace.path, ".cursor/rules/") {
		name, err := adapter.NativeArtifactFilename(entry.Source, entry.ArtifactID, ".mdc")
		return err == nil && trace.name+".mdc" == name
	}
	name, err := adapter.NativeArtifactName(entry.Source, entry.ArtifactID)
	return err == nil && trace.name == name
}

func recoverNativeTarget(target realize.Target, traces []nativeTrace, file adapter.ObservedFile, bound bool) (realize.Target, bool) {
	entry := target.Entries[0]
	surface := nativeSurfaces[entry.Adapter]
	whole := bound && file.Hash == target.OutputHash && uint32(file.Mode.Perm()) == target.Mode
	switch entry.ArtifactKind {
	case realize.ArtifactStructuredEntry:
		if target.Path != surface.config {
			return target, false
		}
		ownership, err := preserve.RecoverHookOwnership(target, file, surface.format, surface.root+"/hooks")
		if err != nil {
			return target, false
		}
		if !whole || ownership == realize.OwnershipShared {
			target.Ownership = realize.OwnershipShared
			target.Excluded = false
		}
		return target, true
	case realize.ArtifactManagedBlock:
		if err := preserve.VerifyMarkdownProjectOwnership(target.Path, file.Content, &target); err != nil {
			return target, false
		}
		var hashes []string
		for _, e := range target.Entries {
			if !slices.ContainsFunc(traces, func(trace nativeTrace) bool { return traceMatchesEntry(trace, e) }) {
				return target, false
			}
			hashes = append(hashes, e.ManagedHash)
		}
		shared, err := preserve.MarkdownRetainsUnmanagedContent(target.Path, file.Content, hashes)
		if err != nil {
			return target, false
		}
		if shared || !whole {
			target.Ownership = realize.OwnershipShared
			target.Excluded = false
		}
		return target, true
	case realize.ArtifactFile:
		if !whole || len(target.Entries) != 1 {
			return target, false
		}
		if adapter.NamespacedLedgerFile(target.Path, entry) {
			return target, true
		}
		if entry.Source != adapter.HookTranslatorOwner.Source || entry.SourcePath != adapter.HookTranslatorOwner.SourcePath {
			return target, false
		}
		if entry.ArtifactID == adapter.HookTranslatorOwner.ArtifactID && target.Path == surface.root+"/hooks/"+adapter.HookTranslatorBasename {
			return target, slices.Equal(file.Content, translatorContent(entry.Adapter))
		}
		return target, entry.Adapter == "codex" && entry.ArtifactID == adapter.WindowsHookTranslatorOwner.ArtifactID && target.Path == ".codex/hooks/"+adapter.WindowsHookTranslatorBasename && slices.Equal(file.Content, adapter.WindowsHookTranslator())
	}
	return target, false
}

func translatorContent(agent string) []byte {
	switch agent {
	case "antigravity":
		return adapter.AntigravityHookTranslator()
	case "grok":
		return adapter.GrokHookTranslator()
	case "copilot":
		return adapter.CopilotHookTranslator()
	default:
		return adapter.HookTranslator()
	}
}

func checkOrphanOutputs(root *os.Root, state dependency.State, agents []string, shared bool, ledger, receipt realize.Ledger, plan *realize.Plan) error {
	traces, err := nativeTraces(adapter.SnapshotFromRoot(root), agents, shared, realize.ModeCheck)
	if err != nil {
		return err
	}
	known := map[string][]realize.Entry{}
	for _, target := range ledger.Targets {
		known[target.Path] = target.Entries
	}
	// Support files share their directory with user additions and runtime
	// caches. Their location alone cannot identify an uninstalled package.
	recordedSupport := map[string]bool{}
	for _, target := range receipt.Targets {
		recordedSupport[target.Path] = true
	}
	orphan := map[string]bool{}
	builtinName, _ := adapter.NativeArtifactName(freshness.Source, freshness.ArtifactID)
	for _, trace := range traces {
		if trace.skillSupport && !recordedSupport[trace.path] {
			continue
		}
		if slices.ContainsFunc(known[trace.path], func(e realize.Entry) bool { return traceMatchesEntry(trace, e) }) {
			continue
		}
		if trace.name == builtinName || trace.source == adapter.ProjectBlockSource && (trace.name == "project-instructions" || trace.name == "project-instructions-import") || slices.ContainsFunc(state.Project.Dependencies, func(d dependency.Declaration) bool { return trace.from(d.Source) }) {
			continue
		}
		orphan[trace.path] = true
	}
	if len(orphan) == 0 {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(orphan)) {
		plan.Operations = append(plan.Operations, realize.Operation{Kind: realize.OperationRemove, Path: name, Reason: "output from an undeclared package"})
	}
	return &realize.ChangesError{Plan: *plan}
}

func recoverUninstallState(ctx context.Context, root *os.Root, state dependency.State, source string) (dependency.State, error) {
	tracked, err := realize.RootTrackedPaths(ctx, root, []string{dependency.LockFilename})
	if err != nil {
		return state, err
	}
	if tracked[dependency.LockFilename] {
		indexed, err := dependency.RecoverIndexedLock(ctx, root, state.Project)
		if err != nil {
			return state, missingLockRefusal(state, source, "The indexed lock does not match agents.yaml: "+err.Error())
		}
		state = indexed
	}
	ledger, err := recoverRemovalLedger(ctx, root, state, source)
	if err != nil {
		return state, err
	}
	state.Lock.Realization, err = realize.EncodeLedger(ledger)
	return state, err
}
