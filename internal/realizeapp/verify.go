package realizeapp

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"sort"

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

func verify(projectDirectory string) (cli.Result, error) {
	state, files, err := dependency.LoadStateFiles(projectDirectory)
	if err != nil {
		return cli.Result{}, err
	}
	if !files[0].BeforeExists || !files[1].BeforeExists || !state.Project.TrackRealized ||
		state.Lock.Realization == nil || state.Lock.RealizationHash == "" {
		return cli.Result{}, verifyError("no complete tracked realization was recorded; use a checkout containing agents.yaml, .agents/registry.lock and the realized files, or run 'acr realize --track'", nil)
	}
	if len(state.Project.Dependencies) != len(state.Lock.Dependencies) {
		return cli.Result{}, verifyError("not every declared dependency is locked; restore the reviewed state or run 'acr install' and then 'acr realize'", nil)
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
		return cli.Result{}, verifyError("tracked realization evidence is stale or invalid for the current project settings, locked dependencies or inventory; restore the reviewed state or run a full 'acr realize'", nil)
	}
	if err := realize.VerifyLedgerFiles(projectDirectory, ledger); err != nil {
		return cli.Result{}, verifyError(fmt.Sprintf("%v; restore the reviewed file or run a full 'acr realize' after reviewing local edits", err), err)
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

func verifyError(message string, cause error) error {
	return cli.NewActionableError(cli.Error{Code: "tracked_realization_unverified", ExitCode: cli.ExitChanges, Message: message, Cause: cause})
}
