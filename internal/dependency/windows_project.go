package dependency

import (
	"context"
	"errors"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/adapter/codex"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// WindowsProjectRefusal keeps this first native slice explicit.
func WindowsProjectRefusal(message string) *cli.Error {
	return cli.NewActionableError(cli.Error{ExitCode: cli.ExitOperational, Code: "not_implemented", Message: strings.ReplaceAll(message, "\n", "; "), TextMessage: message})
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
		return WindowsProjectRefusal("Windows project commands require an existing agents.yaml with only codex, freshness: none, and no sharedSkills or tracked realization\nuse a supported Unix host for other layouts")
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
			return WindowsProjectRefusal("Windows project commands support only remote GitHub packages\nmanage other sources on a supported Unix host")
		}
	}
	return nil
}

// CheckWindowsCodexTarget applies the same restriction to rendered intents
// and persisted ownership. Callers restrict this check to Windows projects.
func CheckWindowsCodexTarget(target, owner string, entries []realize.Entry) error {
	if owner != "" {
		return WindowsProjectRefusal("Windows Codex realization cannot manage coordinator ownership\nuse a supported Unix host")
	}
	for _, entry := range entries {
		if entry.Adapter != "codex" {
			return WindowsProjectRefusal("Windows Codex realization cannot manage a non-Codex adapter's ownership\nuse a supported Unix host")
		}
	}
	switch target {
	case "AGENTS.md":
		return nil
	case ".codex/config.toml":
		// Removal of the last hook from a shared config has no remaining entries.
		if !slices.ContainsFunc(entries, func(entry realize.Entry) bool {
			return entry.ArtifactKind != realize.ArtifactStructuredEntry ||
				!strings.EqualFold(path.Ext(entry.SourcePath), ".ps1")
		}) {
			return nil
		}
	default:
		if len(entries) == 1 && isWindowsCodexHookFile(target, entries[0]) {
			return nil
		}
	}
	return WindowsProjectRefusal("Windows Codex realization supports only the root AGENTS.md target and native PowerShell hook outputs\nuse a supported Unix host for other layouts")
}

func isWindowsCodexHookFile(target string, entry realize.Entry) bool {
	if entry.ArtifactKind != realize.ArtifactFile {
		return false
	}
	const directory = ".codex/hooks/"
	for _, runtime := range []struct {
		basename string
		owner    adapter.OwnerRef
	}{
		{adapter.HookTranslatorBasename, adapter.HookTranslatorOwner},
		{adapter.WindowsHookTranslatorBasename, adapter.WindowsHookTranslatorOwner},
	} {
		if target == directory+runtime.basename {
			return entry.Source == runtime.owner.Source && entry.ArtifactID == runtime.owner.ArtifactID &&
				entry.SourcePath == runtime.owner.SourcePath
		}
	}
	if !strings.EqualFold(path.Ext(entry.SourcePath), ".ps1") {
		return false
	}
	name, err := adapter.NativeArtifactName(entry.Source, entry.ArtifactID)
	return err == nil && target == directory+name+"/"+path.Base(entry.SourcePath)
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
			err = WindowsProjectRefusal("Windows Codex realization does not support skills or standalone scripts\nmanage those artifacts on a supported Unix host")
		}
		if err == nil {
			err = codex.CheckWindowsHookCommands(locked.Source, pkg.Manifest)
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

// CheckWindowsProjectTransactions is read-only. Only mutating realization
// can act on a pending journal after taking the project claim.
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
