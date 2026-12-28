package dependency

import "context"

// SetupPackage borrows the verified first-install package until setup returns.
// Keeping its staging directory alive avoids another download or a second read
// of a mutable local source while choosing a compatible layout.
type SetupPackage struct {
	MaterializedPackage
	Source  string
	release func() error
}

type setupPackageKey struct{}

func WithSetupPackage(ctx context.Context, pkg *SetupPackage) context.Context {
	return context.WithValue(ctx, setupPackageKey{}, pkg)
}

func (pkg *SetupPackage) Close() error {
	if pkg.release == nil {
		return nil
	}
	return pkg.release()
}

func releaseAfterSetup(ctx context.Context, source string, pkg MaterializedPackage, cleanup func() error) error {
	if setup, ok := ctx.Value(setupPackageKey{}).(*SetupPackage); ok && len(pkg.Manifest.Artifacts.Rules) > 0 {
		*setup = SetupPackage{MaterializedPackage: pkg, Source: source, release: cleanup}
		return nil
	}
	return cleanup()
}
