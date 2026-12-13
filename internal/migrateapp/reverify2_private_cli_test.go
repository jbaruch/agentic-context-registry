package migrateapp

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

// reverify2DualPrivateRoot writes a dual-manifest package that differs from the
// round-1 fixtures in exactly one axis: which manifest declares private, and
// with what value. An empty declaration string means the manifest stays silent.
func reverify2DualPrivateRoot(t *testing.T, pluginPrivate, tilePrivate string) string {
	t.Helper()
	root := t.TempDir()
	plugin := `{"name":"example/alpha","version":"1.0.0","description":"alpha plugin",` +
		`"repository":"https://github.com/example/alpha"` + reverify2PrivateField(pluginPrivate) +
		`,"rules":["rules/always.md"]}` + "\n"
	tile := `{"name":"example/alpha","version":"1.0.0"` + reverify2PrivateField(tilePrivate) +
		`,"rules":["rules/always.md"]}` + "\n"
	reverifyPut(t, root, ".tessl-plugin/plugin.json", plugin)
	reverifyPut(t, root, "tile.json", tile)
	reverifyPut(t, root, "rules/always.md", reverifyAlwaysRule)
	return root
}

func reverify2PrivateField(declaration string) string {
	if declaration == "" {
		return ""
	}
	return `,"private":` + declaration
}

type reverify2PartialReport struct {
	ReportVersion int  `json:"reportVersion"`
	DryRun        bool `json:"dryRun"`
	Wrote         bool `json:"wrote"`
	Unmapped      []struct {
		Field  string `json:"field"`
		Reason string `json:"reason"`
	} `json:"unmapped"`
	Ignored json.RawMessage `json:"ignored"`
}

// ignored is an array in every JSON envelope the command emits. A consumer
// iterating it must not have to special-case the packages that ignore nothing,
// nor the difference between a success and a refusal.
func TestReverify2IgnoredIsAnArrayInEveryJSONEnvelope(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		root        func(t *testing.T) string
		wantSuccess bool
		wantEntries int
	}{
		{name: "successWithoutIgnoreFile", root: reverify2ConvertibleRoot, wantSuccess: true, wantEntries: 0},
		{name: "successWithIgnoreFile", root: reverify2IgnoringRoot, wantSuccess: true, wantEntries: 1},
		{name: "refusal", root: reverifyUnmappedRoot, wantSuccess: false, wantEntries: 0},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			root := test.root(t)
			stdout, stderr, exitCode := runCLI(t, NewApplication(nil, "test"),
				"migrate", "tessl-plugin", root, "--dry-run", "--json")

			stream := stdout
			if !test.wantSuccess {
				stream = stderr
			}
			if test.wantSuccess != (exitCode == cli.ExitSuccess) {
				t.Fatalf("exit = %d, wantSuccess = %t (stdout %q stderr %q)", exitCode, test.wantSuccess, stdout, stderr)
			}
			if strings.Count(stream, "\n") != 1 || !strings.HasSuffix(stream, "\n") {
				t.Fatalf("envelope stream must be one line, got %q", stream)
			}
			var envelope struct {
				Result reverify2PartialReport `json:"result"`
			}
			if err := json.Unmarshal([]byte(stream), &envelope); err != nil {
				t.Fatal(err)
			}
			if string(envelope.Result.Ignored) == "null" {
				t.Fatalf("ignored marshalled as null: %s", stream)
			}
			var entries []struct {
				Path   string `json:"path"`
				Reason string `json:"reason"`
			}
			if err := json.Unmarshal(envelope.Result.Ignored, &entries); err != nil {
				t.Fatalf("ignored is not an array: %v (%s)", err, envelope.Result.Ignored)
			}
			if len(entries) != test.wantEntries {
				t.Fatalf("ignored = %+v, want %d entries", entries, test.wantEntries)
			}
		})
	}
}

func reverify2ConvertibleRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	reverifyPut(t, root, ".tessl-plugin/plugin.json",
		`{"name":"example/alpha","version":"1.0.0","description":"alpha plugin",`+
			`"repository":"https://github.com/example/alpha","rules":["rules/always.md"]}`+"\n")
	reverifyPut(t, root, "rules/always.md", reverifyAlwaysRule)
	return root
}

func reverify2IgnoringRoot(t *testing.T) string {
	t.Helper()
	root := reverify2ConvertibleRoot(t)
	reverifyPut(t, root, ".tesslignore", "docs/\n")
	if err := os.MkdirAll(filepath.Join(root, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	return root
}
