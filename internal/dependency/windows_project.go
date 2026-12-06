package dependency

import (
	"context"
	"errors"
	"os"
	"runtime"
	"slices"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// WindowsProjectRefusal keeps this first native slice explicit.
func WindowsProjectRefusal(message string) *cli.Error {
	return cli.NewActionableError(cli.Error{ExitCode: cli.ExitOperational, Code: "not_implemented", Message: message})
}

// CheckWindowsProjectState admits only state this native slice can render or
// remove. Check the ledger as well as the configured agent to avoid pruning
// another adapter's output when the selection was changed outside ACR.
func CheckWindowsProjectState(state State) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	if !slices.Equal(state.Project.Agents, []string{"codex"}) || state.Project.Freshness != "none" ||
		state.Project.SharedSkills || state.Project.TrackRealized || state.Lock.RealizationHash != "" {
		return WindowsProjectRefusal("Windows project commands require an existing agents.yaml with only codex, freshness: none, and no sharedSkills or tracked realization; use a supported Unix host for other layouts")
	}
	ledger, err := realize.DecodeLedger(state.Lock.Realization)
	if err != nil {
		return err
	}
	for _, target := range ledger.Targets {
		if err := CheckWindowsCodexTarget(target.Path, target.Owner, target.Entries); err != nil {
			return err
		}
	}
	for _, declaration := range state.Project.Dependencies {
		scheme, err := SourceScheme(declaration.Source)
		if err != nil {
			return err
		}
		if scheme != SchemeGitHub || declaration.Requested == RequestedLocal {
			return WindowsProjectRefusal("Windows project commands support only remote GitHub packages; manage other sources on a supported Unix host")
		}
	}
	return nil
}

// CheckWindowsCodexTarget applies the same restriction to rendered intents
// and persisted ownership. Callers restrict this check to Windows projects.
func CheckWindowsCodexTarget(path, owner string, entries []realize.Entry) error {
	if owner != "" || path != "AGENTS.md" {
		return WindowsProjectRefusal("Windows Codex rule realization supports only the root AGENTS.md target; use a supported Unix host for other instruction layouts")
	}
	for _, entry := range entries {
		if entry.Adapter != "codex" {
			return WindowsProjectRefusal("Windows Codex rule realization cannot manage a non-Codex adapter's ownership; use a supported Unix host")
		}
	}
	return nil
}

// CheckWindowsPackages materializes exact locked content outside the checkout
// before admission, without a project cache or a mutation claim.
func (resolver *Resolver) CheckWindowsPackages(ctx context.Context, state State) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	for _, locked := range state.Lock.Dependencies {
		pkg, cleanup, err := resolver.MaterializeLocked(ctx, locked)
		if err != nil {
			return err
		}
		err = manifest.CheckCompatibility(pkg.Manifest, locked.Source, "windows")
		if err == nil && (len(pkg.Manifest.Artifacts.Skills) != 0 || len(pkg.Manifest.Artifacts.Scripts) != 0) {
			err = WindowsProjectRefusal("Windows Codex realization supports rule-only packages; manage skills and scripts on a supported Unix host")
		}
		if cleanupErr := cleanup(); cleanupErr != nil {
			return errors.Join(err, cleanupErr)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// CheckWindowsProjectTransactions is read-only. Implicit crash recovery of a
// previous CLI invocation is outside this slice's admission contract.
func CheckWindowsProjectTransactions(root *os.Root) error {
	if runtime.GOOS != "windows" {
		return nil
	}
	if err := realize.CheckWindowsCheckout(root); err != nil {
		return err
	}
	_, err := realize.InspectRootTransactions(root)
	return err
}
