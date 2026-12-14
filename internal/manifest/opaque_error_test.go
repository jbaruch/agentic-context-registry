package manifest

import (
	"errors"
	"os"
	"strings"
	"testing"

	"go.yaml.in/yaml/v4"
)

func TestOpaqueManifestDecoderErrors(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, document, detail string }{
		{"megabyte key", "schemaVersion: 1\n? \"" + strings.Repeat("k", 1<<20) + "\"\n: true\n",
			"yaml: unmarshal errors:\n  line 2: field " + strings.Repeat("k", 16344) + "...[truncated]"},
		{"UTF-8 rune at cap", "schemaVersion: 1\n? \"" + strings.Repeat("k", 16343) + "é\"\n: true\n",
			"yaml: unmarshal errors:\n  line 2: field " + strings.Repeat("k", 16343) + "...[truncated]"},
		{"ordinary YAML", "schemaVersion: 1\nunknown: true\n",
			"yaml: unmarshal errors:\n  line 2: field unknown not found in type manifest.Manifest"},
		{"multiline YAML", "schemaVersion: 1\nunknown: true\nanother: true\nthird: true\n",
			"yaml: unmarshal errors:\n  line 2: field unknown not found in type manifest.Manifest\n  line 3: field another not found in type manifest.Manifest\n  line 4: field third not found in type manifest.Manifest"},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := decodeManifest([]byte(test.document), "/fixture")
			want := "decode /fixture/agent-plugin.yaml: " + test.detail
			if err == nil || err.Error() != want {
				t.Fatalf("producer output differs from exact expectation (%d bytes)", len(want))
			}
			var original *yaml.LoadErrors
			if !errors.As(err, &original) || len(original.Errors) == 0 {
				t.Fatal("lost native YAML decoder errors")
			}
			if test.name == "megabyte key" && original.Errors[0].Message != "field "+strings.Repeat("k", 1<<20)+" not found in type manifest.Manifest" {
				t.Fatal("original decoder error was truncated")
			}
		})
	}
}

type failingManifestRoot struct{ err error }

func (root failingManifestRoot) Lstat(string) (os.FileInfo, error) { return nil, root.err }
func (root failingManifestRoot) Open(string) (*os.File, error)     { return nil, root.err }
