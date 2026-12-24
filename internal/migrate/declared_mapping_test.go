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

	// tessl: and other-scheme declarations of the identity do not map it.
	got, err = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, declare("tessl:example/alpha", "latest"), true)
	if err != nil || got[0].Source != "tessl:example/alpha" || got[0].Origin == MappingOriginDeclared {
		t.Fatalf("tessl declaration: want tessl fallback, got %#v, %v", got, err)
	}

	// A local row maps too, and --vendor-unmapped does not turn the tier off.
	local := []dependency.Declaration{{Source: "github:example/alpha", Requested: dependency.RequestedLocal, Path: "./alpha"}}
	for _, vendor := range []bool{false, true} {
		got, err = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, vendor, nil, local, true)
		if err != nil || got[0].Origin != MappingOriginDeclared || got[0].Source != "github:example/alpha" || got[0].Requested != dependency.RequestedLocal {
			t.Fatalf("vendor=%t local declared row must map: %#v, %v", vendor, got, err)
		}
	}

	// Explicit tiers win over a declaration that would otherwise map the package.
	declared := declare("github:example/alpha", "v9.9.9")
	cli, err := ParseInlineMappings([]string{"example/alpha=github:cli/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	file := []Mapping{{From: "example/alpha", Source: "github:file/alpha"}}
	manifest := pkg
	manifest.PackageMapping, manifest.MappingCandidate = mappingGitHub, "github:manifest/alpha"
	for _, test := range []struct {
		name      string
		pkg       PackageReport
		file, cli []Mapping
		want      string
		origin    string
	}{
		{"cli", pkg, nil, cli, "github:cli/alpha", MappingOriginCLI},
		{"file", pkg, file, nil, "github:file/alpha", MappingOriginFile},
		{"manifest", manifest, nil, nil, "github:manifest/alpha", MappingOriginManifest},
		{"cli over file", pkg, file, cli, "github:cli/alpha", MappingOriginCLI},
	} {
		got, err = ResolveMappingsWithVendorSources([]PackageReport{test.pkg}, test.file, test.cli, false, nil, declared, true)
		if err != nil || got[0].Source != test.want || got[0].Origin != test.origin {
			t.Fatalf("%s must win over the declaration: %#v, %v", test.name, got, err)
		}
	}

	var unmapped *UnmappedPackageError
	if _, err = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, declared, false); !errors.As(err, &unmapped) {
		t.Fatalf("without install policy the package stays unmapped, got %v", err)
	}
}
