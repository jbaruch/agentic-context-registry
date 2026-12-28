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

func missingLockRefusal(source, reason string) error {
	return cli.NewActionableError(cli.Error{ExitCode: cli.ExitConflict, Code: "realization_conflict", Message: fmt.Sprintf("Removal stopped. %s. Nothing was written.\nBack up any edits and restore the reviewed %s before retrying 'acr uninstall %s' with the same options.", reason, dependency.LockFilename, source)})
}

func loadUninstallOwnership(ctx context.Context, root *os.Root, state *dependency.State, source string) error {
	var ledger realize.Ledger
	ledger.SchemaVersion = realize.CurrentLedgerSchemaVersion
	if err := refuseTrackedApplied(ctx, root); err != nil {
		return err
	}
	receipt, exists, err := realize.ReadRootStateFile(root, appliedPath)
	if err != nil {
		return missingLockRefusal(source, err.Error())
	}
	boundPaths := map[string]bool{}
	if exists {
		var bound realize.Ledger
		ledger, bound, err = realize.AppliedReceiptEvidence(root, receipt.Content)
		if err != nil {
			return missingLockRefusal(source, appliedPath+" cannot verify ownership: "+err.Error())
		}
		for _, target := range bound.Targets {
			boundPaths[target.Path] = true
		}
	}

	records := make(map[string]realize.Target)
	for _, target := range ledger.Targets {
		records[target.Path] = target
	}
	tracked, err := realize.RootTrackedPaths(ctx, root, []string{dependency.LockFilename})
	if err != nil {
		return err
	}
	if tracked[dependency.LockFilename] {
		indexed, err := dependency.RecoverIndexedLock(ctx, root, state.Project)
		if err != nil {
			return missingLockRefusal(source, "The indexed lock does not match agents.yaml: "+err.Error())
		}
		prior, err := realize.DecodeLedger(indexed.Lock.Realization)
		if err != nil {
			return err
		}
		for _, target := range prior.Targets {
			// Prefer a newer, still-bound receipt. Only the lock records shared files.
			if !boundPaths[target.Path] {
				records[target.Path] = target
				boundPaths[target.Path] = true
			}
		}
	}
	snapshot := adapter.SnapshotFromRoot(root)
	// Current selection and generated-only receipts can both omit an old surface.
	traces, err := nativeTraces(snapshot, slices.Sorted(maps.Keys(nativeSurfaces)), true, realize.ModeApply, realize.Ledger{})
	if err != nil {
		return missingLockRefusal(source, err.Error())
	}
	byPath := make(map[string][]nativeTrace)
	for _, trace := range traces {
		byPath[trace.path] = append(byPath[trace.path], trace)
	}
	verified := make(map[string]realize.Target)
	unproven := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(records)) {
		target := records[name]
		// Uninstall cannot adopt receipt claims for a different dependency.
		if slices.ContainsFunc(target.Entries, func(e realize.Entry) bool {
			return !builtinUninstallEntry(e, true) && !slices.ContainsFunc(state.Project.Dependencies, func(d dependency.Declaration) bool { return d.Source == e.Source })
		}) {
			continue
		}
		file, err := snapshot.ReadFile(target.Path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return missingLockRefusal(source, err.Error())
		}
		recovered, ok := recoverNativeTarget(target, byPath[target.Path], file, boundPaths[target.Path])
		if ok {
			verified[target.Path] = recovered
		} else {
			unproven[target.Path] = true
		}
	}
	for _, trace := range traces {
		target, ok := verified[trace.path]
		if ok && slices.ContainsFunc(target.Entries, func(entry realize.Entry) bool { return traceMatchesEntry(trace, entry) }) {
			continue
		}
		if trace.runtimeCache {
			continue
		}
		if slices.ContainsFunc(state.Project.Dependencies, func(d dependency.Declaration) bool { return trace.from(d.Source) }) || compactArtifactName.MatchString(trace.name) {
			unproven[trace.path] = true
		}
	}
	if len(unproven) > 0 {
		return missingLockRefusal(source, "The missing lock leaves no matching ownership hash for "+pathSummary(slices.Sorted(maps.Keys(unproven))))
	}
	if len(verified) == 0 {
		return nil
	}
	ledger.Targets = nil
	for _, name := range slices.Sorted(maps.Keys(verified)) {
		ledger.Targets = append(ledger.Targets, verified[name])
	}
	ledger.SchemaVersion = ledger.RequiredSchemaVersion()
	return state.Lock.RecoverRealization(ledger)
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

// A lock-only install restores versions. Give the ordinary planner the previous
// hook files and registrations that still identify this checkout's output.
func checkoutHookLedger(snapshot adapter.Snapshot, receipt, bound realize.Ledger, packages []adapter.Package, agents []string) (realize.Ledger, error) {
	ledger := realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}
	for _, target := range receipt.Targets {
		e := target.Entries[0]
		surface := nativeSurfaces[e.Adapter]
		executable := packageHookFile(target)
		if !slices.Contains(agents, e.Adapter) || (!executable && target.Path != surface.config && !builtinUninstallEntry(e, false)) {
			continue
		}
		if slices.ContainsFunc(target.Entries, func(e realize.Entry) bool {
			return !builtinUninstallEntry(e, false) && !slices.ContainsFunc(packages, func(p adapter.Package) bool { return p.Source == e.Source })
		}) {
			continue
		}
		file, err := snapshot.ReadFile(target.Path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return ledger, err
		}
		exact := slices.ContainsFunc(bound.Targets, func(t realize.Target) bool { return t.Path == target.Path })
		if verified, ok := recoverNativeTarget(target, nil, file, exact); ok {
			ledger.Targets = append(ledger.Targets, verified)
		} else if executable {
			return ledger, &realize.ConflictError{Operations: []realize.Operation{{Path: target.Path, Reason: "the hook executable no longer matches the checkout receipt", Advice: "back up edits and restore the reviewed lock before retrying realization"}}}
		}
	}
	ledger.SchemaVersion = ledger.RequiredSchemaVersion()
	return ledger, nil
}

// A shared config may have no usable receipt. Keep the executable if its old
// namespace would still be registered after rendering.
func verifyRetiredHook(snapshot adapter.Snapshot, intents []realize.Intent, entry realize.Entry, previous realize.Ledger) error {
	config := nativeSurfaces[entry.Adapter].config
	var content []byte
	var entries []realize.Entry
	index := slices.IndexFunc(intents, func(intent realize.Intent) bool { return intent.Path == config })
	if index >= 0 && intents[index].Action != realize.ActionPreserve {
		intent := intents[index]
		entries, content = intent.Entries, intent.Content
	} else {
		// The ordinary planner deletes a verified, omitted generated config.
		if index < 0 && slices.ContainsFunc(previous.Targets, func(t realize.Target) bool { return t.Path == config && t.Ownership == realize.OwnershipGenerated }) {
			return nil
		}
		file, err := snapshot.ReadFile(config)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		content = file.Content
	}
	refs, _, err := inspectHooks(entry.Adapter, content, entries...)
	if err != nil {
		return err
	}
	name, err := adapter.NativeArtifactName(entry.Source, entry.ArtifactID)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(refs, func(r preserve.NativeHookReference) bool { return !r.Recorded && r.Name == name }) {
		return &realize.ConflictError{Operations: []realize.Operation{{Path: config, Reason: "a retained registration still invokes " + name, Advice: "restore the reviewed lock or remove the stale registration, then retry realization"}}}
	}
	return nil
}

func unrecordedOutputs(traces []nativeTrace, declarations []dependency.Declaration, ledger, receipt realize.Ledger) (drift []realize.Operation, kept []string) {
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
	orphan := map[string]string{}
	builtinName, _ := adapter.NativeArtifactName(freshness.Source, freshness.ArtifactID)
	for _, trace := range traces {
		if (trace.skillSupport || trace.runtimeCache) && !recordedSupport[trace.path] {
			continue
		}
		if trace.missingExecutable != "" {
			orphan[trace.path] = "registered hook executable is missing: " + trace.missingExecutable
			continue
		}
		if !trace.unrecordedHook && slices.ContainsFunc(known[trace.path], func(e realize.Entry) bool { return traceMatchesEntry(trace, e) }) {
			continue
		}
		if trace.hook && trace.name != builtinName {
			orphan[trace.path] = "hook registration without matching ownership: " + trace.name
			continue
		}
		if trace.name == builtinName || trace.source == adapter.ProjectBlockSource && (trace.name == "project-instructions" || trace.name == "project-instructions-import") || slices.ContainsFunc(declarations, func(d dependency.Declaration) bool { return trace.from(d.Source) }) {
			continue
		}
		// A skill name alone cannot distinguish a restored copy from an
		// owner edit. Report it in both modes without claiming its bytes.
		if strings.HasSuffix(trace.path, "/skills/"+trace.name+"/SKILL.md") {
			kept = append(kept, trace.path)
			continue
		}
		orphan[trace.path] = "output from an undeclared package"
	}
	for _, name := range slices.Sorted(maps.Keys(orphan)) {
		drift = append(drift, realize.Operation{Kind: realize.OperationRemove, Path: name, Reason: orphan[name]})
	}
	slices.Sort(kept)
	return drift, kept
}

func strandedSkillNotices(kept []string) []adapter.Notice {
	if len(kept) == 0 {
		return nil
	}
	return []adapter.Notice{{Code: "unverified_skill", Message: "Kept " + strings.Join(kept, ", ") + ". No ownership record verifies these skills. Move them outside the native skills directory to disable them."}}
}
