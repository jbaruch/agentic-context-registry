package publishapp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/diagnostic"
	"github.com/jbaruch/agentic-context-registry/internal/manifest"
)

func TestValidateListsEveryInvalidDeclaration(t *testing.T) {
	root := t.TempDir()
	content := "schemaVersion: 1\nname: example/alpha\nversion: 1.0.0\nsource:\n  repository: https://github.com/example/alpha\nartifacts:\n  rules:\n"
	var issues []string
	for i := 0; i < 3; i++ {
		content += fmt.Sprintf("    - id: INVALID%d\n      path: a.md\n      activation:\n        mode: always\n", i)
		issues = append(issues, fmt.Sprintf("invalid_artifact_id at artifacts.rules[%d].id: use a lowercase kebab-case artifact ID", i))
	}
	for filename, data := range map[string]string{"agent-plugin.yaml": content, "a.md": "Always.\n"} {
		if err := os.WriteFile(filepath.Join(root, filename), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := "validate package: manifest validation failed: " + strings.Join(issues, "; ")
	_, err := validatePackage(context.Background(), root)
	var validation *manifest.ValidationErrors
	if !errors.As(err, &validation) || len(validation.Issues) != 3 || err.Error() != want {
		t.Fatalf("validate lost author diagnostics: %v", err)
	}
	const retry = "; retry the command, then report the failure at https://github.com/jbaruch/agentic-context-registry/issues if it persists"
	for _, jsonOutput := range []bool{false, true} {
		args := []string{"validate", "--project", root}
		expected := "acr validate: " + strings.ReplaceAll(want, "; ", "\n") +
			"\nretry the command.\nReport persistent failures at https://github.com/jbaruch/agentic-context-registry/issues\n"
		if jsonOutput {
			args = append(args, "--json")
			expected = fmt.Sprintf("{\"ok\":false,\"command\":\"validate\",\"error\":{\"code\":\"invalid_artifact_id\",\"message\":%q,\"field\":\"artifacts.rules[0].id\"}}\n", want+retry)
		}
		var stdout, stderr bytes.Buffer
		exit := cli.New(&stdout, &stderr, newApplication(nil, nil), cli.Build{Version: "test"}).Run(context.Background(), args)
		if exit != cli.ExitOperational || stdout.Len() != 0 || stderr.String() != expected {
			t.Fatalf("validate output differs: exit=%d stdout=%q stderr=%q", exit, &stdout, &stderr)
		}
	}
}

// validatePackage checks a local package without credentials, remote calls or writes.
func validatePackage(ctx context.Context, root string) (cli.Result, error) {
	return validateAt(ctx, root, cli.Invocation{Command: cli.CommandValidate, ValidationPath: root})
}

func TestValidateCleanManifestArguments(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "examples", "complete", manifest.Filename)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ cwd, arg string }{
		{root, path}, {root, "examples/complete/agent-plugin.yaml"},
		{root, "./examples/complete/agent-plugin.yaml"}, {filepath.Dir(path), "../complete/agent-plugin.yaml"},
	} {
		t.Chdir(tc.cwd)
		var out, diag bytes.Buffer
		exit := cli.New(&out, &diag, newApplication(nil, nil), cli.Build{}).Run(t.Context(), []string{"validate", tc.arg})
		if exit != cli.ExitOperational || !strings.Contains(diag.String(), "Run "+string(diagnostic.ShellCommand("acr", "validate", filepath.Dir(tc.arg)))+"\n") {
			t.Fatalf("%s: %d %s", tc.arg, exit, &diag)
		}
	}
	t.Chdir(root)
	var out, diag bytes.Buffer
	exit := cli.New(&out, &diag, newApplication(nil, nil), cli.Build{}).Run(t.Context(), []string{"validate", ".//examples/complete/agent-plugin.yaml"})
	if exit != cli.ExitOperational || strings.Contains(diag.String(), "Run acr validate") {
		t.Fatalf("unclean path: %d %s", exit, &diag)
	}
}
