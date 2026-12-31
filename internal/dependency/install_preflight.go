package dependency

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"

	"go.yaml.in/yaml/v4"

	"github.com/jbaruch/agentic-context-registry/internal/adapter"
	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/realize"
)

// InstallPreflight checks the final selection against the manifests of the exact proposed lock.
type InstallPreflight func(context.Context, *os.Root, *Project, []adapter.Package, cli.Command) error

type installPreflight struct {
	sharingNotice cli.Notice
	preview       bool
	check         InstallPreflight
	packages      map[manifestKey]adapter.Package
	cleanups      []func() error
	command       cli.Command
}
type installPreflightKey struct{}
type capabilityPackagesKey struct{}

// WithCapabilityPackages lets the capability checks under ctx share one load
// of each locked package. release removes the loaded trees.
func WithCapabilityPackages(ctx context.Context) (_ context.Context, release func() error) {
	shared := &installPreflight{packages: map[manifestKey]adapter.Package{}}
	return context.WithValue(ctx, capabilityPackagesKey{}, shared), shared.release
}

type manifestKey struct{ source, digest string }

// Resolution owns these temporary trees until selection planning has read them.
func (p *installPreflight) release() error {
	var err error
	for _, cleanup := range p.cleanups {
		err = errors.Join(err, cleanup())
	}
	p.cleanups = nil
	clear(p.packages)
	return err
}

// WithPackageCleanup preserves both diagnostics when the CLI renders a typed refusal.
func WithPackageCleanup(primary, cleanup error) error {
	if cleanup == nil {
		return primary
	}
	cleanup = diagnostic.WithAdvice(fmt.Errorf("remove temporary package files: %w", cleanup), "check temporary directory permissions before retrying")
	var refusal *cli.Error
	if !errors.As(primary, &refusal) {
		return errors.Join(primary, cleanup)
	}
	result := *refusal
	detail := diagnostic.Escape(cleanup.Error())
	result.Message += "\n" + detail
	if result.TextMessage != "" {
		result.TextMessage += "\n" + detail
	}
	result.Cause = errors.Join(primary, cleanup)
	return &result
}

func releaseVerified(ctx context.Context, source, digest string, pkg MaterializedPackage, cleanup func() error) error {
	if setup, ok := ctx.Value(setupPackageKey{}).(*SetupPackage); ok && len(pkg.Manifest.Artifacts.Rules) > 0 && setup.Root == "" {
		*setup = SetupPackage{MaterializedPackage: pkg, Source: source, release: cleanup}
		cleanup = func() error { return nil }
	}
	if p, ok := ctx.Value(installPreflightKey{}).(*installPreflight); ok {
		p.packages[manifestKey{source, digest}] = adapter.Package{Source: source, Manifest: pkg.Manifest, Root: os.DirFS(pkg.Root)}
		p.cleanups = append(p.cleanups, cleanup)
		return nil
	}
	return cleanup()
}

func (service *Service) checkInstall(ctx context.Context, root *os.Root, state *State, original []byte, invocation *cli.Invocation) error {
	p, ok := ctx.Value(installPreflightKey{}).(*installPreflight)
	before := state.Project.SharedSkills
	var err error
	if ok && len(state.Project.Agents) > 0 {
		if invocation != nil && invocation.ChooseInstallSetup != nil {
			ctx = cli.WithSetupPolicy(ctx, cli.CommandInstall, state.Project.Freshness)
		}
		err = service.resolver.CheckCapabilityPackages(ctx, root, state, p.command, p.check)
	}
	if err == nil && invocation != nil && invocation.CheckInstallSetup != nil {
		project := state.Project
		err = invocation.CheckInstallSetup(original, cli.InstallSetup{
			Agents: project.Agents, Freshness: project.Freshness,
			Track: project.TrackRealized,
		})
	}
	if !ok {
		return err
	}
	if err == nil && before != state.Project.SharedSkills {
		p.sharingNotice, err = SharedSkillsNotice(original, state.Project.SharedSkills, p.preview)
	}
	return WithPackageCleanup(err, p.release())
}

// CheckCapabilityPackages keeps verified trees available while the planner renders its candidates.
func (resolver *Resolver) CheckCapabilityPackages(ctx context.Context, root *os.Root, state *State, command cli.Command, check InstallPreflight) (err error) {
	var verified map[manifestKey]adapter.Package
	if p, ok := ctx.Value(installPreflightKey{}).(*installPreflight); ok {
		verified = p.packages
	}
	shared, _ := ctx.Value(capabilityPackagesKey{}).(*installPreflight)
	ctx = WithPackageCache(ctx, root, false)
	var packages []adapter.Package
	for _, locked := range state.Lock.Dependencies {
		key := manifestKey{locked.Source, locked.ContentHash}
		value, found := verified[key]
		if !found && shared != nil {
			value, found = shared.packages[key]
		}
		if !found {
			pkg, cleanup, loadErr := resolver.MaterializeLockedAt(ctx, root.Name(), locked)
			if loadErr != nil {
				return loadErr
			}
			value = adapter.Package{Source: locked.Source, Manifest: pkg.Manifest, Root: os.DirFS(pkg.Root)}
			if shared != nil {
				shared.packages[key] = value
				shared.cleanups = append(shared.cleanups, cleanup)
			} else {
				defer func() { err = WithPackageCleanup(err, cleanup()) }()
			}
		}
		packages = append(packages, value)
	}
	return check(ctx, root, &state.Project, packages, command)
}

// SharedSkillsNotice describes an automatic layout change using the original project YAML.
func SharedSkillsNotice(original []byte, enabled, preview bool) (cli.Notice, error) {
	var previous struct {
		SharedSkills *bool `yaml:"sharedSkills"`
	}
	if err := yaml.Unmarshal(original, &previous); err != nil {
		return cli.Notice{}, err
	}
	if previous.SharedSkills != nil || !enabled {
		verb := "Changed"
		if preview {
			verb = "Would change"
		}
		if !enabled {
			return cli.Notice{Code: "shared_skills_disabled", Message: verb + " sharedSkills from true to false in agents.yaml. Plugin skills go to each agent's own folders."}, nil
		}
		return cli.Notice{Code: "shared_skills_enabled", Message: verb + " sharedSkills from false to true in agents.yaml so Antigravity can load plugin skills."}, nil
	}
	verb := "Enabled"
	if preview {
		verb = "Would enable"
	}
	return cli.Notice{Code: "shared_skills_enabled", Message: verb + " shared skills in agents.yaml for Antigravity."}, nil
}

func ApplyOfferedAgents(project *Project, before realize.StateFile, invocation *cli.Invocation) error {
	if invocation == nil || invocation.OfferedAgents == nil {
		return nil
	}
	if before.BeforeExists != (invocation.OfferedAgainst != nil) || !bytes.Equal(before.BeforeContent, invocation.OfferedAgainst) {
		return fmt.Errorf("agents.yaml changed after the agent selection was offered. Retry against the current selection")
	}
	project.Agents = invocation.OfferedAgents
	return nil
}
