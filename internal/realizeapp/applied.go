package realizeapp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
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
	state, files, stateErr := dependency.LoadRootStateForEdit(root)
	if stateErr != nil {
		return nil
	}
	return checkMissingLedger(root, state, files[1].BeforeExists)
}

func checkMissingLedger(root *os.Root, state dependency.State, lockExists bool) error {
	if len(state.Lock.Realization) != 0 {
		return nil
	}
	file, exists, err := realize.ReadRootStateFile(root, appliedPath)
	if err != nil && !lockExists {
		return missingLockFailure(root, state.Project, fmt.Errorf("cannot read %s", appliedPath), true)
	}
	if err != nil || !exists {
		return err
	}
	_, _, problem := inspectRecoveryReceipt(root, file, realize.Ledger{})
	if problem != nil && !lockExists {
		return missingLockFailure(root, state.Project, problem, true)
	}
	return recoveryConflict(problem)
}

type editedOutputs []string

func (paths editedOutputs) Error() string {
	return "Changed or unreadable outputs: " + strings.Join(paths, ", ")
}

// Old or missing receipts may lack shared hosts. When recovering local pins,
// verify unrecorded files against the proposed output before adopting them.
func inspectRecoveryReceipt(root *os.Root, file realize.StateFile, proposed realize.Ledger) (realize.Ledger, string, error) {
	var ledger realize.Ledger
	var checksum string
	if file.BeforeExists {
		var err error
		ledger, checksum, err = realize.RecoveryLedger(root, file.Content)
		if err != nil {
			return realize.Ledger{}, "", fmt.Errorf("cannot verify %s: %w", appliedPath, err)
		}
	}
	if len(proposed.Targets) != 0 {
		recorded := make(map[string]bool, len(ledger.Targets))
		for _, target := range ledger.Targets {
			recorded[target.Path] = true
		}
		for _, target := range proposed.Targets {
			if !recorded[target.Path] {
				ledger.Targets = append(ledger.Targets, target)
			}
		}
	}
	configs := priorConfigOptions(ledger)
	var edited []string
	for i, target := range ledger.Targets {
		live, exists, err := realize.ReadRootStateFile(root, target.Path)
		if err != nil || exists && !preserve.MatchesOutput(target, live.Content, configs[target.Path].ConfigFormat) {
			edited = append(edited, target.Path)
		} else if !exists {
			checksum = "" // An explicit install may recreate it. This is not lock-only loss.
		} else if checksum != "" {
			ledger.Targets[i].OutputHash = contentDigest(live.Content)
			ledger.Targets[i].Mode = live.Mode
		}
	}
	if len(edited) > 0 {
		return realize.Ledger{}, "", editedOutputs(edited)
	}
	return ledger, checksum, nil
}

func recoveryConflict(problem error) error {
	if problem == nil {
		return nil
	}
	failure := cli.Error{Code: "realization_conflict", ExitCode: cli.ExitConflict, Actionable: true, Cause: problem}
	var edits editedOutputs
	if !errors.As(problem, &edits) {
		return failure.WithMessage("%s\nRestore the original lock from Git or a backup.", problem)
	}
	return failure.WithMessage("Nothing was written. %s\nRestore %s from Git or a backup, or move your edits and any personal content elsewhere and delete the listed files. Then run the same command again.", problem, dependency.LockFilename)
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

func onlyLocal(project dependency.Project) bool {
	return len(project.Dependencies) > 0 && !slices.ContainsFunc(project.Dependencies, func(d dependency.Declaration) bool { return d.Requested != dependency.RequestedLocal })
}

func contentDigest(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }

// Reconstruct the full lock in memory. The checksum includes every local
// resolution and the original ownership of generated and shared files.
func prepareLocalLock(ctx context.Context, root *os.Root, state dependency.State) (dependency.State, string, *cli.Error) {
	fail := func(reason error, conflict bool) (dependency.State, string, *cli.Error) {
		return dependency.State{}, "", missingLockFailure(root, state.Project, reason, conflict)
	}
	file, exists, err := realize.ReadRootStateFile(root, appliedPath)
	if err != nil {
		return fail(errors.New("The last-applied receipt is unreadable."), true)
	}
	ledger, hash, err := inspectRecoveryReceipt(root, file, realize.Ledger{})
	if err != nil {
		return fail(err, true)
	}
	if !onlyLocal(state.Project) || state.Project.TrackRealized || !exists || hash == "" {
		return fail(errors.New("No complete local lock evidence is available for this checkout."), false)
	}
	if err := dependency.NewService(nil).ResolveMissingPins(ctx, root.Name(), &state); err != nil {
		var advice *diagnostic.AdviceError
		cause := err
		if errors.As(err, &advice) {
			cause = advice.Diagnosis
		}
		failure := missingLockFailure(root, state.Project, cause, false)
		if local := dependency.LocalCLIError(err); local != nil {
			failure.Code, failure.Cause = local.Code, err
		}
		return dependency.State{}, "", failure
	}
	if len(ledger.Targets) > 0 {
		state.Lock.Realization, err = realize.EncodeLedger(ledger)
		if err != nil {
			return fail(err, false)
		}
	}
	_, candidate, err := dependency.MarshalState(state)
	if err != nil {
		return fail(err, false)
	}
	if contentDigest(candidate) != hash {
		return fail(errors.New("The current local sources or outputs differ from the last applied lock."), false)
	}
	return state, hash, nil
}

// Installing one path writes only its pin. Offer a path install only when it
// can account for the entire lock; otherwise name all prerequisites first.
func missingLockFailure(root *os.Root, project dependency.Project, reason error, conflict bool) *cli.Error {
	code, exit := "realization_failed", cli.ExitOperational
	if conflict {
		code, exit = "realization_conflict", cli.ExitConflict
	}
	prefix := dependency.LockFilename + " is missing. Nothing was written."
	var edits editedOutputs
	var remedy string
	missing := project.UnavailableLocalPaths(root.Name())
	pins := dependency.MissingTesslPins(project)
	switch {
	case len(missing) != 0 && len(project.Dependencies) > 1:
		remedy = fmt.Sprintf("Restore the original directories and the ACR_STATE_HOME containing this checkout's grants for %q.", missing)
		if onlyLocal(project) && !project.TrackRealized {
			remedy += " With the original receipt, sources and outputs in place, run " + cli.ProjectCommand(root.Name(), "acr", "realize")
		} else {
			remedy += " Restore the reviewed lock from backup before running " + cli.ProjectCommand(root.Name(), "acr", "install")
		}
	case len(pins) > 1:
		remedy = "Set LOCK_BACKUP to the absolute path of your reviewed lock backup, then run cp -i \"$LOCK_BACKUP\" " + diagnostic.SingleQuote(filepath.Join(root.Name(), dependency.LockFilename))
	default:
		operand := ""
		if len(missing) == 1 {
			operand = "file:" + missing[0]
		} else if len(pins) == 1 {
			operand = pins[0]
		}
		lead := "Run "
		if conflict && !errors.As(reason, &edits) {
			lead = "Move " + appliedPath + " to a backup, then run "
		} else if conflict {
			lead = "Restore the original lock from Git or a backup if available. Otherwise save your edits elsewhere and delete the listed files, then run "
		} else if len(missing) != 0 {
			lead = "Check the source directory and ACR_STATE_HOME are accessible. To authorize this source, run "
		}
		args := []string{"acr", "install"}
		if operand != "" {
			args = append(args, operand)
		}
		remedy = lead + cli.ProjectCommand(root.Name(), args...)
	}
	return cli.Error{Code: code, ExitCode: exit, Actionable: true}.WithMessage("%s\n%s\n%s", prefix, reason, remedy)
}
