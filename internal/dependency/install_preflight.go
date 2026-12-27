package dependency

import (
	"bytes"
	"context"
	"fmt"
	"os"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// InstallPreflight checks the final selection against the manifests of the exact proposed lock.
type InstallPreflight func(context.Context, *os.Root, *Project, []adapter.Package) error

type installPreflight struct {
	sharedEnabled bool
	check         InstallPreflight
	manifests     map[manifestKey]manifest.Manifest
}
type installPreflightKey struct{}
type manifestKey struct{ source, digest string }

func rememberManifest(ctx context.Context, source, digest string, value manifest.Manifest) {
	if preflight, ok := ctx.Value(installPreflightKey{}).(*installPreflight); ok {
		preflight.manifests[manifestKey{source, digest}] = value
	}
}

func (service *Service) checkInstall(ctx context.Context, root *os.Root, state *State) error {
	preflight, ok := ctx.Value(installPreflightKey{}).(*installPreflight)
	if !ok || len(state.Project.Agents) == 0 {
		return nil
	}
	packages, err := service.resolver.CapabilityPackages(ctx, root, state.Lock.Dependencies)
	if err != nil {
		return err
	}
	before := state.Project.SharedSkills
	err = preflight.check(ctx, root, &state.Project, packages)
	preflight.sharedEnabled = !before && state.Project.SharedSkills
	return err
}

// CapabilityPackages reads manifests for the exact proposed lock, reusing packages verified during this install.
func (resolver *Resolver) CapabilityPackages(ctx context.Context, root *os.Root, lockedPackages []LockedDependency) ([]adapter.Package, error) {
	var manifests map[manifestKey]manifest.Manifest
	if preflight, ok := ctx.Value(installPreflightKey{}).(*installPreflight); ok {
		manifests = preflight.manifests
	}
	ctx = WithPackageCache(ctx, root, false)
	packages := make([]adapter.Package, 0, len(lockedPackages))
	for _, locked := range lockedPackages {
		value, found := manifests[manifestKey{locked.Source, locked.ContentHash}]
		if !found {
			// Retained pins may not have needed materialization during resolution.
			pkg, cleanup, err := resolver.MaterializeLockedAt(ctx, root.Name(), locked)
			if err != nil {
				return nil, err
			}
			value = pkg.Manifest
			if err := cleanup(); err != nil {
				return nil, err
			}
		}
		packages = append(packages, adapter.Package{Source: locked.Source, Manifest: value})
	}
	return packages, nil
}

func SharedSkillsNotice(preview bool) cli.Notice {
	verb := "Set"
	if preview {
		verb = "Would set"
	}
	return cli.Notice{Code: "shared_skills_enabled", Message: verb + " sharedSkills: true in agents.yaml so Antigravity can load plugin skills."}
}

func ApplyOfferedAgents(project *Project, before realize.StateFile, invocation *cli.Invocation) error {
	if invocation == nil || len(invocation.OfferedAgents) == 0 {
		return nil
	}
	if !before.BeforeExists || !bytes.Equal(before.BeforeContent, invocation.OfferedAgainst) {
		return fmt.Errorf("agents.yaml changed after the agent selection was offered. Retry against the current selection")
	}
	project.Agents = invocation.OfferedAgents
	return nil
}
