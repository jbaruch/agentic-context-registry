package publishapp

import (
	"os"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
)

func TestValidateNamesManifestWithoutStraySegments(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/agent-plugin.yaml", []byte("name: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, project := range []string{".", dir} {
		_, err := newApplication(NewService(nil, nil), nil).Execute(t.Context(), cli.Invocation{Command: cli.CommandValidate, ProjectDirectory: project})
		want := "YAML error in " + project + "/agent-plugin.yaml"
		if project == "." {
			want = "YAML error in agent-plugin.yaml"
		}
		if err == nil || !strings.Contains(err.Error(), want+":") || strings.Contains(err.Error(), "/./") {
			t.Errorf("project %q: want %q in %v", project, want, err)
		}
	}
}
