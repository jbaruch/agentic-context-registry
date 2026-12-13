package tesslplugin

import (
	"errors"
	"testing"
)

func TestTrailingTopLevelJSONIsRejected(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	payload := []byte(`{"name":"example/alpha","version":"1.0.0"}{"extra":true}` + "\n")
	writeFile(t, root, pluginManifestRel, payload, 0o644)

	_, err := Read(root)
	var conv *Error
	if !errors.As(err, &conv) || conv.Code != CodeUnknownField {
		t.Fatalf("err = %v", err)
	}
}

func TestUnknownKeyIsRejected(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writePluginJSON(t, root, map[string]any{
		"name":        "example/alpha",
		"version":     "1.0.0",
		"description": "alpha",
		"mystery":     true,
	})

	_, err := Read(root)
	var conv *Error
	if !errors.As(err, &conv) || conv.Code != CodeUnknownField || conv.Field != "mystery" {
		t.Fatalf("err = %v", err)
	}
}

func TestUnknownNestedHookFieldIsRejected(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	writePluginJSON(t, root, map[string]any{
		"name":    "example/alpha",
		"version": "1.0.0",
		"hooks": map[string]any{
			"SessionStart": []any{map[string]any{
				"hooks": []any{map[string]any{"type": "command", "command": "bash", "cwd": "/tmp"}},
			}},
		},
	})

	_, err := Read(root)
	var conv *Error
	if !errors.As(err, &conv) || conv.Code != CodeUnknownField || conv.Field != "cwd" {
		t.Fatalf("err = %v", err)
	}
}

func TestMissingManifestFails(t *testing.T) {
	t.Parallel()

	_, err := Read(t.TempDir())
	if err == nil {
		t.Fatal("expected missing-manifest error")
	}
}
