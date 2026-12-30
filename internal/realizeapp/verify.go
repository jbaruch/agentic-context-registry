package realizeapp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/dependency"
	"github.com/jbaruch/agentic-context-registry/internal/freshness"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// The digest covers effective settings, immutable lock rows and the complete
// canonical inventory. Unknown extensions and YAML spelling are not inputs.
// Hashing the inventory prevents a later partial run from blessing changed or
// omitted targets while leaving the original input digest in place.
func realizationHash(state dependency.State, ledger realize.Ledger) (string, error) {
	policy, _ := freshness.Resolve(state.Project.Freshness, "", false)
	agents := append([]string(nil), state.Project.Agents...)
	sort.Strings(agents)
	declarations := append([]dependency.Declaration(nil), state.Project.Dependencies...)
	sort.Slice(declarations, func(i, j int) bool { return declarations[i].Source < declarations[j].Source })
	locks := append([]dependency.LockedDependency(nil), state.Lock.Dependencies...)
	sort.Slice(locks, func(i, j int) bool { return locks[i].Source < locks[j].Source })
	material, err := json.Marshal(struct {
		Agents       []string
		SharedSkills bool
		Freshness    freshness.Policy
		Declarations []dependency.Declaration
		Resolutions  []dependency.LockedDependency
		Inventory    realize.Ledger
	}{agents, state.Project.SharedSkills, policy, declarations, locks, ledger})
	if err != nil {
		return "", fmt.Errorf("encode tracked realization inputs: %w", err)
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(append([]byte("acr tracked realization v1\x00"), material...))), nil
}

func editRecovery(path string, shared bool, command string) string {
	if shared {
		return fmt.Sprintf("Save a copy of %q, restore the reviewed managed blocks in place, then run %s", path, command)
	}
	return fmt.Sprintf("To keep your edits, move %q to an unused backup name, then run %s\nCompare the files before restoring your own prose outside managed blocks.", path, command)
}

func (service *Service) verify(ctx context.Context, projectDirectory string) (cli.Result, error) {
	root, err := realize.OpenProjectRoot(projectDirectory)
	if err != nil {
		return cli.Result{}, err
	}
	defer root.Close()
	state, files, err := dependency.LoadRootStateFiles(root)
	if err != nil {
		return cli.Result{}, err
	}
	if files[0].BeforeExists && !files[1].BeforeExists {
		// Only a full preview checks the skill trees and ownership of omitted outputs.
		preview := cli.Invocation{Command: cli.CommandRealize, ProjectDirectory: projectDirectory, DryRun: true}
		_, err := service.runRootStateFrom(ctx, root, state, files, state, nil, realize.ModeDryRun, nil, nil, nil, &preview)
		command := cli.ProjectCommand(projectDirectory, "acr", "realize")
		if err != nil {
			var failure *cli.Error
			if errors.As(err, &failure) {
				failure.Code, failure.ExitCode = "tracked_realization_unverified", cli.ExitChanges
				return cli.Result{}, failure
			}
			var native *adapter.NativeValidationError
			if errors.As(err, &native) && native.Code == adapter.CodeInvalidSkillTree {
				return cli.Result{}, verifyError(err, "%s is missing.\n%v\nMove any unexpected file outside the skill tree before running %s", dependency.LockFilename, err, command)
			}
			return cli.Result{}, verifyError(err, "%s is missing.\n%v", dependency.LockFilename, err)
		}
		return cli.Result{}, verifyError(nil, "%s is missing. Run %s", dependency.LockFilename, command)
	}
	if !files[0].BeforeExists || !state.Project.TrackRealized ||
		state.Lock.Realization == nil || state.Lock.RealizationHash == "" {
		const cause = "no complete tracked realization was recorded"
		const checkout = "use a checkout containing agents.yaml, .agents/registry.lock and the realized files"
		trackCommand := "or run '" + cli.ProjectCommand(projectDirectory, "acr", "realize", "--track") + "'"
		failure := verifyError(nil, cause+"\n"+checkout+", %s", trackCommand)
		failure.TextMessage = cause + "\n" + checkout + "\n" + trackCommand
		return cli.Result{}, failure
	}
	if len(state.Project.Dependencies) != len(state.Lock.Dependencies) {
		return cli.Result{}, verifyError(nil, "not every declared dependency is locked\nrestore the reviewed state or run '%s' and then '%s'", cli.ProjectCommand(projectDirectory, "acr", "install"), cli.ProjectCommand(projectDirectory, "acr", "realize"))
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return cli.Result{}, err
	}
	recorded, err := realizationHash(state, ledger)
	if err != nil {
		return cli.Result{}, err
	}
	if recorded != state.Lock.RealizationHash {
		return cli.Result{}, verifyError(nil, "tracked realization evidence is stale or invalid for the current project settings, locked dependencies or inventory\nrestore the reviewed state or run a full '%s'", cli.ProjectCommand(projectDirectory, "acr", "realize"))
	}
	if err := realize.VerifyLedgerFiles(projectDirectory, ledger); err != nil {
		failure := verifyError(err, "%v\nrestore the reviewed file or run a full '%s' after reviewing local edits", err, cli.ProjectCommand(projectDirectory, "acr", "realize"))
		var drift *realize.FileDrift
		if errors.As(err, &drift) {
			command := cli.RealizeRecoveryCommand(ctx, projectDirectory, nil, false)
			advice := editRecovery(drift.Target.Path, drift.Target.Ownership == realize.OwnershipShared, command)
			if drift.Missing {
				advice = "Run " + command + " to regenerate it."
				if drift.Target.Ownership == realize.OwnershipShared {
					advice = "Restore the reviewed shared file first, then run " + command
				}
			}
			failure.TextMessage = err.Error() + "\n" + advice
			failure.Message = strings.ReplaceAll(failure.TextMessage, "\n", "; ")
		}
		return cli.Result{}, failure
	}
	paths := make([]string, 0, len(ledger.Targets))
	for _, target := range ledger.Targets {
		paths = append(paths, target.Path)
	}
	return cli.Result{
		Message: fmt.Sprintf("Verified %d tracked realization files against the local lock. Upstream packages were not authenticated.", len(paths)),
		Value: struct {
			Paths []string `json:"paths"`
		}{paths},
	}, nil
}

func verifyError(cause error, format string, args ...any) *cli.Error {
	return cli.Error{Code: "tracked_realization_unverified", ExitCode: cli.ExitChanges, Cause: cause, Actionable: true}.WithMessage(format, args...)
}
