package main

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/codecensus"
)

// Exercise a source-located refusal through the real migration error conversion
// and verify that the census catches it against the shipped CLI registries.
func TestCodeCensusAssignmentProductionBoundary(t *testing.T) {
	root := commandDocsRoot(t)
	sources, imports, err := codecensus.Repository(root)
	if err != nil {
		t.Fatal(err)
	}
	const filename = "internal/migrateapp/service.go"
	const anchor = `return &Error{Code: code, Message: message, Cause: cause}`
	const code = "assignment_unregistered"
	const replacement = `_ = code
		candidate := "assignment_unregistered"
		result := &Error{Code: "migrate_failed", Message: message, Cause: cause}
		record := func(e Error) int { result = &e; return 0 }
		slots := []int{0}
		candidate, slots[record(Error{Code: candidate, Message: message, Cause: cause})] = "migrate_failed", 1
		_ = candidate
		return result`
	dir := t.TempDir()
	line := 0
	for i, source := range sources {
		if source.Filename != filename {
			continue
		}
		content := string(source.Content)
		if strings.Count(content, anchor) != 1 {
			t.Fatal("namedError return anchor moved")
		}
		content = "// Source movement must shift diagnostics.\n\n" + strings.Replace(content, anchor, replacement, 1)
		line = 1 + strings.Count(content[:strings.Index(content, `candidate := "assignment_unregistered"`)], "\n")
		sources[i].Content = []byte(content)
		writeDocsFile(t, dir, "service.go", sources[i].Content, 0o600)
	}
	if line == 0 {
		t.Fatal("production namedError source missing")
	}
	runtimeTest := fmt.Sprintf(`package migrateapp
import ("testing"; "github.com/jbaruch/agentic-context-registry/internal/cli")
func TestAssignmentBoundaryRuntime(t *testing.T) {
	err := migrateCLIError(namedError("migrate_failed", "boundary", nil))
	got, ok := err.(*cli.Error)
	if !ok || got.Code != %q { t.Fatalf("CLI error = %%#v", err) }
}
`, code)
	writeDocsFile(t, dir, "boundary_test.go", []byte(runtimeTest), 0o600)
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {
		filepath.Join(root, filename): filepath.Join(dir, "service.go"),
		filepath.Join(root, "internal/migrateapp/assignment_boundary_runtime_test.go"): filepath.Join(dir, "boundary_test.go"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeDocsFile(t, dir, "overlay.json", overlay, 0o600)
	cmd := exec.Command("go", "test", "-overlay", filepath.Join(dir, "overlay.json"), "-count=1", "-run", "^TestAssignmentBoundaryRuntime$", "./internal/migrateapp")
	cmd.Dir = root
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("runtime: %v\n%s", err, output)
	}
	got, err := codecensus.Analyze(sources, imports, []codecensus.Target{
		{Package: "github.com/jbaruch/agentic-context-registry/internal/cli", Type: "Error", Field: "Code", Namespace: "refusal", Registered: cli.RefusalCodes, AllowEmpty: true},
		{Package: "github.com/jbaruch/agentic-context-registry/internal/cli", Type: "Notice", Field: "Code", Namespace: "notice", Registered: append(append([]string(nil), cli.NoticeCodes...), cli.RefusalCodes...)},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%s:%d: refusal: unregistered code %q", filename, line, code)
	if len(got.Diagnostics) != 1 || got.Diagnostics[0].String() != want {
		t.Errorf("diagnostics = %v, want %s", got.Diagnostics, want)
	}
}
