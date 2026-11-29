package tesslplugin

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestPrivateTrueBlocks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	plugin := alphaPlugin(false)
	plugin["private"] = true
	writePluginJSON(t, root, plugin)
	writeAlphaSources(t, root)

	report, err := Convert(Options{PackageRoot: root})
	var conv *Error
	if !errors.As(err, &conv) || conv.Code != CodeUnmappedField || conv.Field != "private" {
		t.Fatalf("err = %v", err)
	}
	if len(report.Unmapped) != 1 || report.Unmapped[0].Field != "private" {
		t.Fatalf("unmapped = %#v", report.Unmapped)
	}
	if _, statErr := os.Stat(filepath.Join(root, manifest.Filename)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("wrote YAML for private:true")
	}
}

func TestDivergentPrivateIsAmbiguous(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	plugin := pluginShape("example/alpha", "1.0.0")
	plugin["private"] = false
	tile := tileShape("example/alpha", "1.0.0")
	tile["private"] = true
	writePluginJSON(t, root, plugin)
	writeTileJSON(t, root, tile)
	writeAlphaSources(t, root)

	_, err := Convert(Options{PackageRoot: root})
	var conv *Error
	if !errors.As(err, &conv) || conv.Code != CodeAmbiguousManifest || conv.Field != "private" {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, manifest.Filename)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("wrote YAML for divergent private")
	}
}

func TestHonoredPrivateDestinationMatchesPrivateFalse(t *testing.T) {
	t.Parallel()

	repository := "https://github.com/example/alpha"
	writePrivate := func(t *testing.T, private bool) string {
		t.Helper()
		root := t.TempDir()
		plugin := alphaPlugin(false)
		plugin["private"] = private
		writePluginJSON(t, root, plugin)
		writeAlphaSources(t, root)
		return root
	}
	publicRoot := writePrivate(t, false)
	if _, err := Convert(Options{PackageRoot: publicRoot}); err != nil {
		t.Fatal(err)
	}
	for _, visibility := range []string{"private", "internal"} {
		t.Run(visibility, func(t *testing.T) {
			root := writePrivate(t, true)
			before, err := os.ReadFile(filepath.Join(root, ".tessl-plugin", "plugin.json"))
			if err != nil {
				t.Fatal(err)
			}
			report, err := Convert(Options{
				PackageRoot:        root,
				PrivateDestination: PrivateDestination{Repository: repository, Visibility: visibility},
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(report.Unmapped) != 0 {
				t.Fatalf("unmapped = %#v", report.Unmapped)
			}
			after, err := os.ReadFile(filepath.Join(root, ".tessl-plugin", "plugin.json"))
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Fatal("honored private: true rewrote the Tessl manifest")
			}
			got, err := os.ReadFile(filepath.Join(root, manifest.Filename))
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join(publicRoot, manifest.Filename))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Fatalf("honored manifest = %s, want the private:false manifest %s", got, want)
			}
		})
	}
}

func TestPrivateDestinationRefusesPublicAndUnverified(t *testing.T) {
	t.Parallel()

	repository := "https://github.com/example/alpha"
	tests := []struct {
		name        string
		destination PrivateDestination
		want        string
	}{
		{name: "public", destination: PrivateDestination{Repository: repository, Visibility: "public"}, want: `private: true cannot be honored for public repository "` + repository + `"`},
		{name: "unread", destination: PrivateDestination{}, want: `private: true cannot be honored because visibility of "` + repository + `" could not be read; confirm the repository is private or internal on GitHub, then retry`},
		{name: "guided", destination: PrivateDestination{Repository: repository, Guidance: "fixed guidance"}, want: `visibility of "` + repository + `" could not be read; fixed guidance`},
		{name: "other repository guidance ignored", destination: PrivateDestination{Repository: "https://github.com/other/alpha", Guidance: "fixed guidance"}, want: "could not be read; confirm the repository"},
		{name: "other repository", destination: PrivateDestination{Repository: "https://github.com/other/alpha", Visibility: "private"}, want: "could not be read"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			plugin := alphaPlugin(false)
			plugin["private"] = true
			writePluginJSON(t, root, plugin)
			writeAlphaSources(t, root)
			before, err := os.ReadFile(filepath.Join(root, ".tessl-plugin", "plugin.json"))
			if err != nil {
				t.Fatal(err)
			}
			report, err := Convert(Options{PackageRoot: root, PrivateDestination: test.destination})
			var conv *Error
			if !errors.As(err, &conv) || conv.Code != CodeUnmappedField || conv.Field != "private" || !strings.Contains(conv.Message, test.want) {
				t.Fatalf("err = %v, want %q", err, test.want)
			}
			if len(report.Unmapped) != 1 || !strings.Contains(report.Unmapped[0].Reason, test.want) {
				t.Fatalf("unmapped = %#v", report.Unmapped)
			}
			after, err := os.ReadFile(filepath.Join(root, ".tessl-plugin", "plugin.json"))
			if err != nil || string(after) != string(before) {
				t.Fatal("refusal rewrote the Tessl manifest")
			}
			if _, statErr := os.Stat(filepath.Join(root, manifest.Filename)); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatal("refusal wrote agent-plugin.yaml")
			}
		})
	}
}

func TestPrivateFalseIsNotReported(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writePluginJSON(t, root, alphaPlugin(false))
	writeAlphaSources(t, root)

	report, err := Convert(Options{PackageRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range report.Lossy {
		if item.Field == "private" {
			t.Fatalf("private:false reported as lossy: %#v", report.Lossy)
		}
	}
	for _, item := range report.Unmapped {
		if item.Field == "private" {
			t.Fatalf("private:false reported as unmapped: %#v", report.Unmapped)
		}
	}
}

func TestProvenanceIsLossyNotBlocking(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	plugin := alphaPlugin(false)
	plugin["homepage"] = "https://example.test"
	plugin["license"] = "Apache-2.0"
	plugin["author"] = map[string]string{"name": "Ada", "email": "ada@example.test"}
	writePluginJSON(t, root, plugin)
	writeAlphaSources(t, root)

	report, err := Convert(Options{PackageRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Wrote {
		t.Fatal("provenance blocked the write")
	}
	fields := map[string]string{}
	for _, item := range report.Lossy {
		fields[item.Field] = item.Value
	}
	if fields["homepage"] != "https://example.test" || fields["license"] != "Apache-2.0" || fields["author.name"] != "Ada" {
		t.Fatalf("lossy = %#v", report.Lossy)
	}
}

func TestIgnoreLinesEchoedVerbatim(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writePluginJSON(t, root, alphaPlugin(false))
	writeAlphaSources(t, root)
	writeFile(t, root, ".tesslignore", []byte("# comment\n\nREADME.md\nhooks/tests/\n"), 0o644)
	writeFile(t, root, "README.md", []byte("# readme\n"), 0o644)

	report, err := Convert(Options{PackageRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Ignored) != 2 {
		t.Fatalf("ignored = %#v", report.Ignored)
	}
	if report.Ignored[0].Path != "README.md" || report.Ignored[0].Reason != "tesslignore" {
		t.Fatalf("ignored = %#v", report.Ignored)
	}
	if report.Ignored[1].Path != "hooks/tests/" {
		t.Fatalf("ignored = %#v", report.Ignored)
	}
}

func TestPycacheInSkillTreeBlocks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writePluginJSON(t, root, alphaPlugin(false))
	writeAlphaSources(t, root)
	writeFile(t, root, "skills/review-change/pkg/__pycache__/mod.pyc", []byte("not-binary-just-named"), 0o644)

	_, err := Convert(Options{PackageRoot: root})
	var conv *Error
	if !errors.As(err, &conv) || conv.Code != CodeUnpublishableContent {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, manifest.Filename)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("wrote YAML for unpublishable skill tree")
	}
}

func TestConvertUnknownKeyIsRejected(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	plugin := alphaPlugin(false)
	plugin["mystery"] = true
	writePluginJSON(t, root, plugin)
	writeAlphaSources(t, root)

	_, err := Convert(Options{PackageRoot: root})
	var conv *Error
	if !errors.As(err, &conv) || conv.Code != CodeUnknownField {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, manifest.Filename)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("wrote YAML for unknown field")
	}
}

func TestFormatTextNamesSource(t *testing.T) {
	t.Parallel()

	text := FormatText(Report{
		SourceManifest: pluginManifest,
		Manifest:       manifest.Filename,
		Package:        "example/alpha",
		Version:        "1.0.0",
		Wrote:          true,
		Artifacts:      []ArtifactRecord{{ID: "always", Kind: "rule", Path: "rules/always.md"}},
	})
	if text == "" {
		t.Fatal("empty text report")
	}
}

func TestFormatFailureTextRendersUnmapped(t *testing.T) {
	t.Parallel()

	text := FormatFailureText(Report{Unmapped: []UnmappedItem{{Field: "private", Reason: "private cannot be published"}}})
	if text != "unmapped:\n  - private: private cannot be published\n" {
		t.Fatalf("text = %q", text)
	}
	if text := FormatFailureText(Report{}); text != "" {
		t.Fatalf("empty failure report = %q", text)
	}
}
