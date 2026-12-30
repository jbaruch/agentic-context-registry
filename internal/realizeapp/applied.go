package realizeapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/lockpolicy"
	"github.com/jbaruch/agentic-context-registry/internal/preserve"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

const appliedPath = ".agents/.acr-applied.json"
const appliedIgnorePath = ".agents/.gitignore"

// checkoutEvidence keeps the local before-image and the comparison it supports.
// An unusable receipt leaves the committed lock as the comparison baseline.
type checkoutEvidence struct {
	file       realize.StateFile
	comparison realize.Ledger
	eligible   realize.Ledger
	bound      realize.Ledger
	problem    string
}

func readCheckoutEvidence(ctx context.Context, root *os.Root, committed realize.Ledger, mode realize.Mode, selected []string) (checkoutEvidence, error) {
	evidence := checkoutEvidence{comparison: committed, eligible: realize.Ledger{SchemaVersion: realize.CurrentLedgerSchemaVersion}}
	if err := refuseTrackedApplied(ctx, root, selected); err != nil {
		return evidence, err
	}
	file, exists, err := realize.ReadRootStateFile(root, appliedPath)
	evidence.file = file
	if err != nil {
		var oversized *realize.FileTooLargeError
		if !errors.As(err, &oversized) {
			return evidence, err
		}
		if mode != realize.ModeCheck && mode != realize.ModeDryRun {
			return evidence, diagnostic.WithAdvice(diagnostic.WithAdvice(err, "back up/remove the named local receipt and retry '"+cli.AgentProjectCommand(root.Name(), selected, "realize")+"'"), "preserve .agents/registry.lock")
		}
	} else if !exists {
		evidence.problem = appliedPath + " is missing last-applied evidence"
		return evidence, nil
	} else {
		var decoded realize.Ledger
		decoded, err = realize.BoundAppliedReceipt(root, file.Content)
		if err == nil {
			var comparison, eligible realize.Ledger
			comparison, eligible, err = realize.RootComparisonLedger(root, committed, decoded)
			if err == nil {
				evidence.comparison, evidence.eligible, evidence.bound = comparison, eligible, decoded
				return evidence, nil
			}
		}
	}
	evidence.problem = fmt.Sprintf("%s is unusable last-applied evidence (%v)", appliedPath, err)
	return evidence, nil
}

func generatedLedger(ledger realize.Ledger) realize.Ledger {
	generated := realize.Ledger{SchemaVersion: ledger.SchemaVersion}
	for _, target := range ledger.Targets {
		if target.Ownership == realize.OwnershipGenerated {
			generated.Targets = append(generated.Targets, target)
		}
	}
	return generated
}

func refuseTrackedApplied(ctx context.Context, root *os.Root, selected []string) error {
	tracked, err := realize.TrackedPathAliases(ctx, root, appliedPath)
	if err != nil {
		return err
	}
	receiptInfo, receiptErr := root.Stat(appliedPath)
	if receiptErr != nil && !errors.Is(receiptErr, os.ErrNotExist) {
		return realize.WrapProjectAccessError(fmt.Sprintf("inspect applied receipt %q", appliedPath), receiptErr)
	}
	for indexed := range tracked {
		normalized := path.Clean(indexed)
		if !strings.EqualFold(normalized, appliedPath) {
			continue
		}
		info, err := root.Stat(normalized)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return realize.WrapProjectAccessError(fmt.Sprintf("inspect potential tracked receipt alias %q", indexed), err)
		}
		// Hardlink detection is best effort, limited to receipt-name candidates;
		// unrelated tracked paths must not require a full-index metadata scan.
		alias := receiptErr == nil && err == nil && os.SameFile(receiptInfo, info)
		// A missing potential alias cannot establish that creating the reserved
		// spelling is safe on this filesystem. Refuse without changing the index.
		if normalized == appliedPath || alias || receiptErr != nil || err != nil {
			return diagnostic.WithAdvice(fmt.Errorf("%s is tracked by Git", indexed), fmt.Sprintf("run 'git rm --cached -- %s' to keep last-applied evidence local, then retry '%s'", indexed, cli.AgentProjectCommand(root.Name(), selected, "realize")))
		}
	}
	return nil
}

func appliedIgnore(before realize.StateFile, exists bool) realize.StateFile {
	content := append([]byte(nil), before.Content...)
	// Require a canonical rule after every unescaped negation while preserving
	// existing bytes. Append a separator after an unterminated line if needed.
	// ACR's own lock negation names another file and cannot re-include the receipt.
	found := false
	for _, line := range strings.Split(string(content), "\n") {
		if strings.HasPrefix(line, "!") && strings.TrimSuffix(line, "\r") != lockpolicy.CommitRule {
			found = false
		} else if strings.TrimRight(strings.TrimSuffix(line, "\r"), " ") == "/.acr-applied.json" {
			found = true
		}
	}
	if !found {
		if len(content) != 0 && content[len(content)-1] != '\n' {
			content = append(content, '\n')
		}
		content = append(content, []byte("/.acr-applied.json\n")...)
	}
	mode := before.Mode
	if !exists {
		mode = 0o644
	}
	before.Content, before.Mode = content, mode
	return before
}

// CheckMissingLock rejects edits before dependency resolution can publish a replacement lock.
// File bindings change on edit, so use recorded hashes even for unbound targets.
func CheckMissingLock(directory string) error {
	root, err := realize.OpenProjectRoot(directory)
	if err != nil {
		return err
	}
	defer root.Close()
	// Unreadable state belongs to transaction recovery. A failed read does
	// not establish that the ledger is missing.
	state, _, stateErr := dependency.LoadRootStateForEdit(root)
	if stateErr != nil || len(state.Lock.Realization) != 0 {
		return nil
	}
	file, exists, err := realize.ReadRootStateFile(root, appliedPath)
	if err != nil || !exists {
		return err
	}
	return checkRecoveryReceipt(root, file, realize.Ledger{}, unownedOutputs{})
}

// Old or missing receipts may lack shared hosts. When recovering local pins,
// verify unrecorded files against the proposed output before adopting them.
func checkRecoveryReceipt(root *os.Root, file realize.StateFile, proposed realize.Ledger, blockers unownedOutputs, intents ...realize.Intent) error {
	var ledger realize.Ledger
	if file.BeforeExists {
		var err error
		ledger, err = realize.RecoveryLedger(file.Content)
		if err != nil {
			return cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true, Cause: err}.WithMessage("Cannot verify %s: %v\nRestore the original lock from Git or a backup.", appliedPath, err)
		}
	}
	// The receipt can identify edits, but cannot authorize overwriting them.
	type output struct {
		recorded realize.Target
		intended *realize.Intent
		retiring bool
	}
	outputs := make(map[string]output)
	for _, target := range proposed.Targets {
		outputs[target.Path] = output{recorded: target, retiring: true}
	}
	for _, target := range ledger.Targets {
		entry := outputs[target.Path]
		entry.recorded = target
		outputs[target.Path] = entry
	}
	for i := range intents {
		entry := outputs[intents[i].Path]
		entry.intended = &intents[i]
		outputs[intents[i].Path] = entry
	}
	for path, entry := range outputs {
		if _, blocked := blockers[path]; blocked {
			continue
		}
		live, exists, err := realize.ReadRootStateFile(root, path)
		if err != nil {
			if entry, reason := realize.BlockingPath(err); entry != "" {
				blockers[entry] = reason
			} else {
				blockers[path] = "could not be read"
			}
			continue
		}
		if !exists {
			continue
		}
		intent := entry.intended
		if intent != nil {
			if reason := intent.UnownedModeConflict(live.Mode); reason != "" {
				blockers[path] = reason
				continue
			}
			if bytes.Equal(live.Content, intent.Content) {
				continue
			}
			if intent.Ownership != realize.OwnershipShared || !intent.ManagedIntact {
				blockers[path] = "differs from what ACR would write"
				continue
			}
		} else if !entry.retiring && intents != nil && entry.recorded.Ownership == realize.OwnershipGenerated {
			blockers[path] = "no longer selected"
			continue
		}
		target := entry.recorded
		if target.Path != "" && (live.Mode&0o111 != target.Mode&0o111 || !preserve.MatchesOutput(target, live.Content, recordedConfigFormat(target))) {
			blockers[path] = "differs from its recorded output"
		}
	}
	if len(blockers) == 0 {
		return nil
	}
	return blockers.failure("", "")
}

// Verify whole-file destinations while resolution still holds the locked packages,
// before it publishes the declaration, lock or a local source grant.
func checkInstallOutputs(ctx context.Context, root *os.Root, project dependency.Project, packages []adapter.Package, layout adapter.SkillLayout) error {
	state, _, err := dependency.LoadRootStateForEdit(root)
	if err != nil {
		return err
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return err
	}
	adapters, ids, err := selectAdapters(project.Agents, layout)
	if err != nil {
		return err
	}
	if _, _, err := configureNativeHooks(ctx, root, adapters, ids, packages); err != nil {
		return err
	}

	var intents []realize.Intent
	if project.SharedSkills {
		intents, err = adapter.SharedSkillIntents(packages)
		if err != nil {
			return err
		}
	}
	policy, _ := freshness.Resolve(project.Freshness, "", false)
	if hook, present := freshness.HookPackage(policy); present {
		packages = append(slices.Clone(packages), hook)
	}
	snapshot := adapter.SnapshotFromRoot(root)
	blockers := unownedOutputs{}
	for _, native := range adapters {
		plan, err := native.Plan(ctx, adapter.PlanRequest{Project: snapshot, Packages: packages, Previous: ledger})
		if err != nil {
			return err
		}
		outputs, err := native.Render(ctx, adapter.RenderRequest{Packages: packages, Plan: plan})
		if err != nil {
			return err
		}
		var files []adapter.CandidateFile
		for _, output := range outputs {
			if output.Kind != adapter.OutputGeneratedFile {
				continue
			}
			intents = append(intents, realize.Intent{Path: output.Target, Content: output.File.Content, Mode: uint32(output.Mode.Perm()), Ownership: realize.OwnershipGenerated})
			files = append(files, adapter.CandidateFile{Path: output.Target, Mode: output.Mode, Content: output.File.Content})
		}
		err = adapter.ValidateFileProjection(adapter.ValidateRequest{Project: snapshot, Plan: plan, Files: files, Previous: ledger}, adapter.OwnSkillTree(plan.Adapter.ID))
		if extra, ok := errors.AsType[*adapter.ProjectionConflicts](err); ok {
			maps.Copy(blockers, extra.Paths)
		} else if err != nil {
			return err
		}
	}
	if err := checkUnownedIntents(root, ledger, blockers, intents); err != nil {
		return blockers.failure("Nothing was written.", cli.RecoveryCommand(ctx, cli.CommandInstall, nil))
	}
	return nil
}

func checkUnownedIntents(root *os.Root, committed realize.Ledger, blockers unownedOutputs, intents []realize.Intent) error {
	owned := make(map[string]bool, len(committed.Targets))
	for _, target := range committed.Targets {
		owned[target.Path] = true
	}
	unowned := slices.DeleteFunc(slices.Clone(intents), func(intent realize.Intent) bool { return owned[intent.Path] })
	return checkRecoveryReceipt(root, realize.StateFile{}, realize.Ledger{}, blockers, unowned...)
}

type unownedOutputs map[string]string

func (paths unownedOutputs) Error() string {
	var lines []string
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		lines = append(lines, "- "+diagnostic.Escape(path)+": "+paths[path])
	}
	return strings.Join(lines, "\n")
}

func (paths unownedOutputs) failure(status, command string) *cli.Error {
	remedy := "Move the listed files elsewhere and run the same command again."
	if command != "" {
		remedy = "Move the listed files elsewhere, then run\n" + command
	}
	message := paths.Error() + "\n" + remedy
	if status != "" {
		message = status + "\n" + message
	}
	return &cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true, Cause: paths, Message: message}
}

// Receipt-only paths can block a rebuild, but never authorize removing a file.
func checkReceiptCoverage(ctx context.Context, root *os.Root, file realize.StateFile, next realize.Ledger, retiring ...realize.Target) error {
	if !file.BeforeExists {
		return nil
	}
	previous, err := realize.DecodeAppliedReceipt(file.Content)
	if err != nil {
		if len(next.Targets) != 0 {
			// A usable ledger already describes these outputs. The normal
			// realization path reports an unusable receipt.
			return nil
		}
		return cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true, Cause: err}.WithMessage("Cannot verify prior outputs from %s: %v\nRestore the original lock from backup before retrying.", appliedPath, err)
	}
	covered := make(map[string]bool, len(next.Targets))
	for _, target := range next.Targets {
		covered[target.Path] = true
	}
	// A verified layout migration accounts for these files by retiring them.
	for _, target := range retiring {
		covered[target.Path] = true
	}
	var paths []string
	for _, target := range previous.Targets {
		if covered[target.Path] {
			continue
		}
		if _, err := root.Lstat(target.Path); !errors.Is(err, os.ErrNotExist) {
			paths = append(paths, target.Path)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	slices.Sort(paths)
	return cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true}.WithMessage("%s lacks ownership records for these files from %s: %s. Earlier hooks may still run.\nRestore the original lock from backup, or restore the original package versions and agents before running\n%s", dependency.LockFilename, appliedPath, strings.Join(paths, ", "), cli.InstallForUninstall(ctx, root.Name(), ""))
}
