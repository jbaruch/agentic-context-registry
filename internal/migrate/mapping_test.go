package migrate

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestAllMissingMappings(t *testing.T) {
	packages := []PackageReport{
		{TesslIdentity: "example/beta", MappingCandidate: "github:example/beta"},
		{TesslIdentity: "example/alpha", MappingCandidate: "github:example/alpha"},
	}
	got, err := ResolveMappings(packages, nil, nil)
	if err == nil || got != nil || !strings.Contains(err.Error(), "--map example/alpha=github:example/alpha") || !strings.Contains(err.Error(), "--map example/beta=github:example/beta") {
		t.Fatalf("unresolved packages: %v, %v", got, err)
	}
}

func TestCliMapOverridesMappingFile(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, candidate string
		explicit        bool
	}{
		{name: "CLI overrides file and manifest", candidate: "github:manifest/alpha", explicit: true},
		{name: "candidate alone does not map", candidate: "github:example/alpha"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := PackageReport{TesslIdentity: "example/alpha", Version: "1.2.3", MappingCandidate: tc.candidate}
			var file, inline []Mapping
			if tc.explicit {
				pkg.PackageMapping = mappingGitHub
				file = []Mapping{{From: pkg.TesslIdentity, Source: "github:file/alpha", Requested: "v1.2.3"}}
				var err error
				inline, err = ParseInlineMappings([]string{"example/alpha=github:cli/alpha@release-1"})
				if err != nil {
					t.Fatal(err)
				}
			}
			got, err := ResolveMappings([]PackageReport{pkg}, file, inline)
			if !tc.explicit {
				var unmapped *UnmappedPackageError
				if !errors.As(err, &unmapped) || unmapped.Package != pkg.TesslIdentity || unmapped.Candidate != tc.candidate {
					t.Fatalf("ResolveMappings() error = %v, want unmapped package and candidate", err)
				}
				return
			}
			want := []Mapping{{
				From: pkg.TesslIdentity, Source: "github:cli/alpha", Requested: "release-1",
				TesslVersion: pkg.Version, Origin: MappingOriginCLI, Explicit: true,
				Overrides: []string{MappingOriginManifest, MappingOriginFile},
			}}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("ResolveMappings() = %#v, %v; want %#v", got, err, want)
			}
		})
	}
}

func TestDecodeMappingFileRejectsWithinTierConflict(t *testing.T) {
	t.Parallel()

	const declarations = "packages:\n  - from: example/alpha\n    source: github:one/alpha\n  - from: example/alpha\n    source: "
	for _, tc := range []struct {
		name, document                 string
		wantConflict, wantVersionError bool
	}{
		{name: "different sources", document: "schemaVersion: 1\n" + declarations + "github:two/alpha\n", wantConflict: true},
		{name: "identical sources", document: "schemaVersion: 1\n" + declarations + "github:one/alpha\n"},
		{name: "unsupported version", document: "schemaVersion: 2\npackages: []\n", wantVersionError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := DecodeMappingFile([]byte(tc.document))
			switch {
			case tc.wantConflict:
				var conflict *MappingConflictError
				if !errors.As(err, &conflict) || conflict.Origin != MappingOriginFile {
					t.Fatalf("DecodeMappingFile() error = %v, want mapping-file conflict", err)
				}
			case tc.wantVersionError:
				if err == nil || !strings.Contains(err.Error(), "schemaVersion") {
					t.Fatalf("DecodeMappingFile() error = %v, want version guidance", err)
				}
			default:
				if err != nil || len(got) != 1 || got[0].Source != "github:one/alpha" || got[0].Origin != MappingOriginFile {
					t.Fatalf("DecodeMappingFile() = %#v, %v; want one mapping-file entry", got, err)
				}
			}
		})
	}
}

func TestMigrationMappingRequiresExplicitGitHubRepository(t *testing.T) {
	t.Parallel()

	for _, source := range []string{"example/plugins", "github:example/plugins#review", "github:Owner/Plugin"} {
		t.Run(source, func(t *testing.T) {
			_, inlineErr := ParseInlineMappings([]string{"example/old=" + source + "@v1.0.0"})
			_, fileErr := DecodeMappingFile([]byte("schemaVersion: 1\npackages:\n  - from: example/old\n    source: " + source + "\n    requested: v1.0.0\n"))
			for _, err := range []error{inlineErr, fileErr} {
				var operator *OperatorSourceError
				if !errors.As(err, &operator) || !strings.Contains(err.Error(), "use github:owner/repository") {
					t.Fatalf("mapping for %s error = %v, want explicit repository guidance", source, err)
				}
			}
		})
	}
}

func TestMappingProducersBoundOnlyOperands(t *testing.T) {
	for _, input := range []struct{ name, value, token string }{
		{"controls", "bad\nvalue\x1b[2J\u202e", `"bad\nvalue\x1b[2J\u202e"`},
		{"limit", strings.Repeat("x", 128), `"` + strings.Repeat("x", 128) + `"`},
		{"split UTF-8", strings.Repeat("x", 127) + "é", `"` + strings.Repeat("x", 127) + `\xc3...[truncated]"`},
		{"maximal escaped operand", strings.Repeat("\x00", 129), `"` + strings.Repeat(`\x00`, 128) + `...[truncated]"`},
	} {
		t.Run(input.name, func(t *testing.T) {
			for _, test := range []struct{ value, want string }{
				{input.value, "invalid --map " + input.token + "; use FROM=github:owner/repository[@REQUESTED]"},
				{input.value + "=github:example/alpha", "invalid --map package " + input.token + "; use a workspace/package identity"},
				{"example/alpha=" + input.value, "invalid mapping source " + input.token + "; use github:owner/repository with lowercase canonical names"},
			} {
				_, err := ParseInlineMapping(test.value)
				if err == nil || err.Error() != test.want || strings.ContainsAny(err.Error(), "\n\x00\x1b\u202e") {
					t.Fatalf("mapping error = %v, want %s", err, test.want)
				}
			}
			conflict := &MappingConflictError{From: input.value, Origin: MappingOriginFile}
			want := "mapping " + input.token + " is declared more than once with different values in mapping-file; keep one mapping for that package"
			if conflict.Error() != want {
				t.Fatalf("conflict = %s, want %s", conflict.Error(), want)
			}
		})
	}
	for _, test := range []struct{ name, content, suffix string }{
		{"unknown YAML field", "schemaVersion: 1\n" + strings.Repeat("x", 512) + ": true\n", "; use schemaVersion: 1 with a packages list"},
		{"trailing YAML", "schemaVersion: 1\npackages: []\n---\n[" + strings.Repeat("x", 512) + ":", "; keep one YAML document"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeMappingFile([]byte(test.content))
			if err == nil || !strings.HasSuffix(err.Error(), test.suffix) || len(err.Error()) > 700 || strings.ContainsAny(err.Error(), "\n\x1b\u202e") {
				t.Fatalf("YAML diagnostic must bound opaque detail before fixed guidance: %v", err)
			}
		})
	}
}
