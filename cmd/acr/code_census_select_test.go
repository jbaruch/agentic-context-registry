package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/codecensus"
)

func TestCodeCensusSelectProductionBoundary(t *testing.T) {
	root := commandDocsRoot(t)
	sources, imports, err := codecensus.Repository(root)
	if err != nil {
		t.Fatal(err)
	}
	const pkg = "github.com/jbaruch/agentic-context-registry/internal/"
	targets := []codecensus.Target{
		{Package: pkg + "cli", Type: "Error", Field: "Code", Namespace: "refusal", Registered: cli.RefusalCodes, AllowEmpty: true},
		{Package: pkg + "cli", Type: "Notice", Field: "Code", Namespace: "notice", Registered: append(slices.Clone(cli.NoticeCodes), cli.RefusalCodes...)},
	}
	baseline, err := codecensus.Analyze(sources, imports, targets)
	if err != nil || len(baseline.Diagnostics) != 0 {
		t.Fatalf("baseline: %v %v", baseline, err)
	}
	t.Logf("production files=%d refusals=%d notices=%d", len(sources), len(baseline.Codes["refusal"]), len(baseline.Codes["notice"]))
	// A registered value already in the census cannot prove that this path
	// contributed its own code. Pick a real registry entry not emitted elsewhere.
	i := slices.IndexFunc(cli.RefusalCodes, func(code string) bool { return !slices.Contains(baseline.Codes["refusal"], code) })
	if i < 0 {
		t.Fatal("need a registered refusal absent from the baseline")
	}
	registered := cli.RefusalCodes[i]

	const filename = "internal/migrateapp/service.go"
	const anchor = `return &Error{Code: code, Message: message, Cause: cause}`
	const direct = `ready := make(chan int, 1)
 select {
 case ready <- 1:
  return &Error{Code: code, Message: message, Cause: cause}
 case <-func() chan int {
  code = %s
  return nil
 }():
 }
 panic("unreachable")`
	const carried = `ready := make(chan int, 1)
 change := func() chan int { return nil }
 for i := 0; i < 2; i++ {
  select {
  case ready <- 1:
   if i == 1 { return &Error{Code: code, Message: message, Cause: cause} }
   <-ready
  case <-change():
  }
  change = func() chan int {
   code = %s
   return nil
  }
 }
 panic("unreachable")`
	wrapped := strings.NewReplacer(
		"change = func() chan int {", "write := func() chan int {",
		"   return nil\n  }\n }", "   return nil\n  }\n  change = func() chan int { return write() }\n }",
	).Replace(carried)
	const shortCircuit = `change := func() chan int {
  code = %s
  return nil
 }
 replace := func() bool { change = func() chan int { return nil }; return true }
 var disabled chan bool
 select {
 case disabled <- false && replace():
 case <-change():
 default: return &Error{Code: code, Message: message, Cause: cause}
 }
 panic("unreachable")`
	shortCircuitMoved := strings.Replace(shortCircuit, "false && replace()", "true || replace()", 1)
	index := slices.IndexFunc(sources, func(s codecensus.Source) bool { return s.Filename == filename })
	if index < 0 || strings.Count(string(sources[index].Content), anchor) != 1 {
		t.Fatal("production namedError return anchor moved")
	}
	for _, tc := range []struct{ name, expression, actual, diagnostic string }{
		{"registered", fmt.Sprintf("%q", registered), registered, ""},
		{"unregistered", `"select_unregistered"`, "select_unregistered", `unregistered code "select_unregistered"`},
		{"computed", `fmt.Sprint("select", "_unregistered")`, "select_unregistered", "cannot prove code expression; use a constant or a supported assignment flow"},
	} {
		for _, layout := range []struct{ name, body string }{
			{"direct", direct}, {"loop", carried}, {"wrapped_moved", wrapped},
			{"short_circuit", shortCircuit}, {"short_circuit_moved", shortCircuitMoved},
		} {
			t.Run(tc.name+"/"+layout.name, func(t *testing.T) {
				content := strings.Replace(string(sources[index].Content), anchor, fmt.Sprintf(layout.body, tc.expression), 1)
				changed := slices.Clone(sources)
				if strings.HasSuffix(layout.name, "_moved") {
					changed[index].Filename = "moved/renamed_service.go"
					content = "// Shift the source position and filename without changing runtime behavior.\n\n" + content
				}
				changed[index].Content = []byte(content)
				offset := strings.Index(content, "code = "+tc.expression)
				if offset < 0 {
					t.Fatal("missing select operand source in namedError")
				}
				line := 1 + strings.Count(content[:offset], "\n")

				temp := t.TempDir()
				service, probe := filepath.Join(temp, "service.go"), filepath.Join(temp, "select_runtime_test.go")
				overlay, err := json.Marshal(map[string]map[string]string{"Replace": {
					filepath.Join(root, filename):                                     service,
					filepath.Join(root, "internal/migrateapp/select_runtime_test.go"): probe,
				}})
				if err != nil {
					t.Fatal(err)
				}
				runtimeTest := fmt.Sprintf(`package migrateapp
import ("testing"; "github.com/jbaruch/agentic-context-registry/internal/cli")
func TestSelectRuntime(t *testing.T) {
 got := migrateCLIError(namedError("migrate_failed", "select timing", nil))
 if e, ok := got.(*cli.Error); !ok || e.Code != %q { t.Fatalf("CLI error = %%#v", got) }
}
`, tc.actual)
				overlayPath := filepath.Join(temp, "overlay.json")
				for path, data := range map[string][]byte{service: []byte(content), probe: []byte(runtimeTest), overlayPath: overlay} {
					if err := os.WriteFile(path, data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.Command("go", "test", "-overlay", overlayPath, "-count=1", "-run", "^TestSelectRuntime$", "./internal/migrateapp")
				cmd.Dir = root
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("actual production runtime: %v\n%s", err, out)
				}

				got, err := codecensus.Analyze(changed, imports, targets)
				if err != nil {
					t.Fatal(err)
				}
				wantCodes := slices.Clone(baseline.Codes["refusal"])
				if tc.name != "computed" {
					wantCodes = append(wantCodes, tc.actual)
					slices.Sort(wantCodes)
				}
				if !slices.Equal(got.Codes["refusal"], wantCodes) {
					t.Errorf("refusal vocabulary changed: probe code %q present = %t, got %d codes, want %d", tc.actual, slices.Contains(got.Codes["refusal"], tc.actual), len(got.Codes["refusal"]), len(wantCodes))
				}
				if !slices.Equal(got.Codes["notice"], baseline.Codes["notice"]) {
					t.Errorf("notice codes = %v, want %v", got.Codes["notice"], baseline.Codes["notice"])
				}
				var want []string
				if tc.diagnostic != "" {
					want = []string{fmt.Sprintf("%s:%d: refusal: %s", changed[index].Filename, line, tc.diagnostic)}
				}
				var diagnostics []string
				for _, d := range got.Diagnostics {
					diagnostics = append(diagnostics, d.String())
				}
				if !slices.Equal(diagnostics, want) {
					t.Errorf("diagnostics = %v, want %v", diagnostics, want)
				}
			})
		}
	}
}
