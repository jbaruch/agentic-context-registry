package migrate

import (
	"errors"
	"testing"
)

func TestDeclaredSourceMapping(t *testing.T) {
	t.Parallel()
	pkg := PackageReport{TesslIdentity: "example/alpha", Version: "1.2.3"}
	declared := map[string]string{"github:example/alpha": "latest"}

	got, err := ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, declared, true)
	if err != nil || len(got) != 1 || got[0].Source != "github:example/alpha" || got[0].Requested != "latest" || got[0].Origin != MappingOriginDeclared {
		t.Fatalf("declared source not used: %#v, %v", got, err)
	}

	for name, declared := range map[string]map[string]string{
		"other pin":  {"github:example/alpha": "v9.9.9"},
		"other repo": {"github:other/alpha": "latest"},
	} {
		got, err = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, declared, true)
		if err != nil || got[0].Source != "tessl:example/alpha" {
			t.Fatalf("%s: want tessl fallback, got %#v, %v", name, got, err)
		}
	}
	matching := map[string]string{"github:example/alpha": "v1.2.3"}
	if got, _ = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, matching, true); got[0].Requested != "v1.2.3" {
		t.Fatalf("matching pin = %#v", got)
	}

	cli, err := ParseInlineMappings([]string{"example/alpha=github:cli/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	got, _ = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, cli, false, nil, declared, true)
	if got[0].Source != "github:cli/alpha" {
		t.Fatalf("explicit map must win: %#v", got)
	}

	var unmapped *UnmappedPackageError
	if _, err = ResolveMappingsWithVendorSources([]PackageReport{pkg}, nil, nil, false, nil, map[string]string{"github:example/alpha": "latest"}, false); !errors.As(err, &unmapped) {
		t.Fatalf("without install policy the package stays unmapped, got %v", err)
	}
}
