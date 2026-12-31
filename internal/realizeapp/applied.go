package realizeapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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
			return evidence, diagnostic.WithAdvice(diagnostic.WithAdvice(err, "back up/remove the named local receipt and retry `"+cli.AgentProjectCommand(cli.RecoveryProject(ctx, root.Name()), selected, "realize")+"`"), "preserve .agents/registry.lock")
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
			return diagnostic.WithAdvice(fmt.Errorf("%s is tracked by Git", indexed), fmt.Sprintf("run `%s` to keep last-applied evidence local, then retry `%s`", cli.GitCommand(root.Name(), "rm", "--cached", "--", indexed), cli.AgentProjectCommand(cli.RecoveryProject(ctx, root.Name()), selected, "realize")))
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
	return checkRecoveryReceipt(root, file, realize.Ledger{}, adapter.BlockedOutputs{})
}

// Old or missing receipts may lack shared hosts. When recovering local pins,
// verify unrecorded files against the proposed output before adopting them.
func checkRecoveryReceipt(root *os.Root, file realize.StateFile, proposed realize.Ledger, blockers adapter.BlockedOutputs, intents ...realize.Intent) error {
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
	delivered := deliveredArtifacts{}
	for i := range intents {
		entry := outputs[intents[i].Path]
		entry.intended = &intents[i]
		outputs[intents[i].Path] = entry
		delivered.add(intents[i].Entries)
	}
	for path, entry := range outputs {
		if _, blocked := blockers[path]; blocked {
			continue
		}
		live, exists, err := realize.ReadRootStateFile(root, path)
		if err != nil {
			if entry, reason := realize.BlockingPath(path, err); entry != "" {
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
			// Markers, hook signatures and reserved paths identify ACR's older
			// output. A receipt below can still show that the owner edited it.
			if !intent.ManagedIntact && !intent.RecoverGenerated {
				blockers[path] = "differs from what ACR would write"
				continue
			}
		} else if !entry.retiring && intents != nil && entry.recorded.Ownership == realize.OwnershipGenerated && !delivered.has(entry.recorded) {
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
	return blockedFailure(blockers, "", cli.ProjectCommand(root.Name(), "acr", "install"))
}

func checkUnownedIntents(root *os.Root, committed realize.Ledger, blockers adapter.BlockedOutputs, intents []realize.Intent) error {
	owned := make(map[string]bool, len(committed.Targets))
	for _, target := range committed.Targets {
		owned[target.Path] = true
	}
	unowned := slices.DeleteFunc(slices.Clone(intents), func(intent realize.Intent) bool { return owned[intent.Path] })
	return checkRecoveryReceipt(root, realize.StateFile{}, realize.Ledger{}, blockers, unowned...)
}

// An artifact the same agent still receives under a new file name leaves its
// old file unreferenced. Any other unrecorded output may still run.
type deliveredArtifacts map[[3]string]bool

func (d deliveredArtifacts) add(entries []realize.Entry) {
	for _, e := range entries {
		d[[3]string{e.Source, e.ArtifactID, e.Adapter}] = true
	}
}

func (d deliveredArtifacts) has(target realize.Target) bool {
	return slices.ContainsFunc(target.Entries, func(e realize.Entry) bool { return d[[3]string{e.Source, e.ArtifactID, e.Adapter}] })
}

// blockedFailure opens with how many files are in the way and, when the caller
// knows it, what was or was not written.
func blockedFailure(paths adapter.BlockedOutputs, status, command string) *cli.Error {
	message := fmt.Sprintf("%d files are in the way.", len(paths))
	if len(paths) == 1 {
		message = "1 file is in the way."
	}
	if status != "" {
		message += " " + status
	}
	message += "\n" + paths.Error() + "\nMove the listed files elsewhere, then run\n" + command
	return &cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true, Cause: paths, Message: message}
}

// Receipt-only paths can block a rebuild, but never authorize removing a file.
func checkReceiptCoverage(ctx context.Context, root *os.Root, file realize.StateFile, state dependency.State, next realize.Ledger, retiring ...realize.Target) error {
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
	delivered := deliveredArtifacts{}
	for _, target := range next.Targets {
		covered[target.Path] = true
		delivered.add(target.Entries)
	}
	// A verified layout migration accounts for these files by retiring them.
	for _, target := range retiring {
		covered[target.Path] = true
	}
	var paths []string
	var leftovers []realize.Target
	for _, target := range previous.Targets {
		if covered[target.Path] || delivered.has(target) {
			continue
		}
		if _, err := root.Lstat(target.Path); !errors.Is(err, os.ErrNotExist) {
			paths = append(paths, target.Path)
			leftovers = append(leftovers, target)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	slices.Sort(paths)
	if len(next.Targets) != 0 {
		// The lock is intact; its selection no longer covers these earlier outputs.
		remedy, args := leftoverRemedy(cli.RecoveryProject(ctx, root.Name()), state, next, leftovers)
		return cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true}.WithMessage("%s lists files from an earlier selection that %s no longer owns: %s. Nothing was changed. Registered hooks can still run.\n"+remedy, append([]any{appliedPath, dependency.LockFilename, strings.Join(paths, ", ")}, args...)...)
	}
	return cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true}.WithMessage("%s lacks ownership records for these files from %s: %s. Earlier hooks may still run.\nRestore the original lock from backup, or restore the original package versions and agents before running\n%s", dependency.LockFilename, appliedPath, strings.Join(paths, ", "), cli.ProjectCommand(cli.RecoveryProject(ctx, root.Name()), "acr", "install"))
}

// leftoverRemedy names the shortest proven way to let the current lock remove
// earlier outputs. Re-selecting an agent recreates its files' ownership; any
// other output needs the selection this checkout last applied.
// It returns a message format whose line breaks survive diagnostic escaping.
func leftoverRemedy(project string, state dependency.State, next realize.Ledger, leftovers []realize.Target) (string, []any) {
	declared := map[string]bool{}
	for _, locked := range state.Lock.Dependencies {
		declared[locked.Source] = true
	}
	selected, _ := dependency.OutputOwners(next)
	selected = append(selected, state.Project.Agents...)
	var agents, sources []string
	for _, target := range leftovers {
		for _, entry := range target.Entries {
			switch {
			case target.Owner != realize.OwnerCoordinator && (declared[entry.Source] || entry.Source == freshness.Source) && !slices.Contains(selected, entry.Adapter):
				agents = append(agents, entry.Adapter)
			case entry.Source != freshness.Source:
				sources = append(sources, entry.Source)
			}
		}
	}
	if len(sources) != 0 {
		slices.Sort(sources)
		sources = slices.Compact(sources)
		commands := make([]string, 0, len(sources))
		for _, source := range sources {
			commands = append(commands, cli.ProjectCommand(project, "acr", "uninstall", source))
		}
		return "They come from %s, and this lock no longer delivers them, so ACR cannot remove them. Restore the %s and %s this checkout last applied, then run\n%s\nThen restore the current %s and %s and run the command again.",
			[]any{strings.Join(sources, ", "), dependency.ProjectFilename, dependency.LockFilename, strings.Join(commands, " && "), dependency.ProjectFilename, dependency.LockFilename}
	}
	if len(agents) == 0 {
		return "This lock no longer delivers them, so ACR cannot remove them.", nil
	}
	slices.Sort(agents)
	agents = slices.Compact(agents)
	pronoun := "it"
	if len(agents) > 1 {
		pronoun = "them"
	}
	selected = append(selected, agents...)
	slices.Sort(selected)
	words := append(append([]string{"acr", "init"}, cli.InitAgentFlags(slices.Compact(selected))...), "--non-interactive")
	command := cli.ProjectCommand(project, words...) + " && " + cli.ProjectCommand(project, "acr", "install")
	return "They are for %s, which %s no longer selects. To remove them, select %s again and reinstall, then run the command again:\n%s", []any{strings.Join(agents, ", "), dependency.ProjectFilename, pronoun, command}
}
