package migrate

import (
	"errors"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/dependency"
)

func TestDeclaredSourceMapping(t *testing.T) {
	t.Parallel()
	pkg := PackageReport{TesslIdentity: "example/alpha", Version: "1.2.3"}
	declare := func(source, requested string) []dependency.Declaration {
		return []dependency.Declaration{{Source: source, Requested: requested}}
	}

	// A declared pin is kept whatever Tessl installed: install freshness
	// discards the installed version.
	for _, requested := range []string{"latest", "v1.2.3", "v9.9.9"} {
		got, err := ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, declare("github:example/alpha", requested), true)
		if err != nil || len(got) != 1 || got[0].Source != "github:example/alpha" || got[0].Requested != requested || got[0].Origin != MappingOriginDeclared {
			t.Fatalf("declared %s not kept: %#v, %v", requested, got, err)
		}
	}

	got, err := ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, declare("github:other/alpha", "latest"), true)
	if err != nil || got[0].Source != "tessl:example/alpha" {
		t.Fatalf("other repository: want tessl fallback, got %#v, %v", got, err)
	}

	// A local row has no source to adopt: its path would be lost, so the
	// package falls through to the --map remedy path (tessl fallback here).
	local := []dependency.Declaration{{Source: "github:example/alpha", Requested: dependency.RequestedLocal, Path: "./alpha"}}
	got, err = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, local, true)
	if err != nil || got[0].Origin == MappingOriginDeclared || got[0].Source != "tessl:example/alpha" {
		t.Fatalf("local declared row must not map: %#v, %v", got, err)
	}

	// --map wins over a declaration that would otherwise map the package.
	declared := declare("github:example/alpha", "v9.9.9")
	cli, err := ParseInlineMappings([]string{"example/alpha=github:cli/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, cli, false, nil, declared, true)
	if got[0].Source != "github:cli/alpha" || got[0].Origin != MappingOriginCLI {
		t.Fatalf("explicit map must win: %#v", got)
	}

	var unmapped *UnmappedPackageError
	if _, err = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, declared, false); !errors.As(err, &unmapped) {
		t.Fatalf("without install policy the package stays unmapped, got %v", err)
	}
}
