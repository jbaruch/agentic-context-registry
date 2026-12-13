package main

import (
	"encoding/json"
	"fmt"
	"go/types"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/cli"
	"github.com/jbaruch/agentic-context-registry/internal/codecensus"
)

type codeCensusFixture struct {
	sources     []codecensus.Source
	newImporter func() types.Importer
	targets     []codecensus.Target
	baseline    codecensus.Result
	err         error
}

// The four serial census suites share read-only inputs and baseline results.
// Each suite creates its own importer and each mutation copies the sources.
var sharedCodeCensusBaseline *codeCensusFixture

func codeCensusBaseline(t *testing.T, root string) *codeCensusFixture {
	t.Helper()
	if sharedCodeCensusBaseline != nil {
		return sharedCodeCensusBaseline
	}
	sources, newImporter, err := codecensus.RepositoryInputs(root)
	if err != nil {
		t.Fatal(err)
	}
	targets := []codecensus.Target{
		{Package: "github.com/jbaruch/agentic-context-registry/internal/cli", Type: "Error", Field: "Code", Namespace: "refusal", Registered: cli.RefusalCodes, AllowEmpty: true},
		{Package: "github.com/jbaruch/agentic-context-registry/internal/cli", Type: "Notice", Field: "Code", Namespace: "notice", Registered: append(append([]string(nil), cli.NoticeCodes...), cli.RefusalCodes...)},
	}
	baseline, err := codecensus.Analyze(sources, newImporter(), targets)
	sharedCodeCensusBaseline = &codeCensusFixture{sources: sources, newImporter: newImporter, targets: targets, baseline: baseline, err: err}
	return sharedCodeCensusBaseline
}

// Analyze the complete production inventory with real registries, then execute
// the exact changed source through namedError and migrateCLIError. Go overlays
// keep production files untouched and put all fixtures in the test temp root.
func TestCodeCensusAssignmentProductionBoundary(t *testing.T) {
	root := commandDocsRoot(t)
	fixture := codeCensusBaseline(t, root)
	sources, targets := fixture.sources, fixture.targets
	baseline, err := fixture.baseline, fixture.err
	if err != nil || len(baseline.Diagnostics) != 0 {
		t.Fatalf("baseline: %v %v", baseline, err)
	}
	t.Logf("production files=%d refusals=%d notices=%d", len(sources), len(baseline.Codes["refusal"]), len(baseline.Codes["notice"]))
	const filename = "internal/migrateapp/service.go"
	const anchor = `return &Error{Code: code, Message: message, Cause: cause}`
	for _, flow := range []struct{ name, assignment string }{
		{"multi", `candidate,slots[record(Error{Code:candidate,Message:message,Cause:cause})]="migrate_failed",1`},
		{"earlier", `slots[record(Error{Code:candidate,Message:message,Cause:cause})],candidate=1,"migrate_failed"`},
		{"split", `slots[record(Error{Code:candidate,Message:message,Cause:cause})]=1; candidate="migrate_failed"`},
	} {
		for _, value := range []struct{ name, expression, actual, diagnostic string }{
			{"registered", `"usage"`, "usage", ""},
			{"bad", `"assignment_unregistered"`, "assignment_unregistered", `unregistered code "assignment_unregistered"`},
			{"computed", `fmt.Sprint("assignment", "_unregistered")`, "assignment_unregistered", "cannot prove code expression; use a constant or a supported assignment flow"},
		} {
			t.Run(flow.name+"/"+value.name, func(t *testing.T) {
				t.Parallel()
				importer := fixture.newImporter()
				changed := append([]codecensus.Source(nil), sources...)
				var content string
				line := 0
				for i, s := range changed {
					if s.Filename != filename {
						continue
					}
					if strings.Count(string(s.Content), anchor) != 1 {
						t.Fatal("namedError return anchor moved")
					}
					replacement := `_ = code
 candidate:=` + value.expression + `
 result:=&Error{Code:"migrate_failed",Message:message,Cause:cause}
 record:=func(e Error)int{result=&e;return 0}
 slots:=[]int{0}
 ` + flow.assignment + `
 _=candidate
 return result`
					content = "// Source movement must shift diagnostics.\n\n" + strings.Replace(string(s.Content), anchor, replacement, 1)
					offset := strings.Index(content, "candidate:="+value.expression) + len("candidate:=")
					line = 1 + strings.Count(content[:offset], "\n")
					changed[i].Content = []byte(content)
				}
				if line == 0 {
					t.Fatal("production namedError source missing")
				}
				// Write runtime inputs before analysis assertions, so a red census still
				// executes its causal oracle and preserves the working controls.
				temp := t.TempDir()
				service := filepath.Join(temp, "service.go")
				testfile := filepath.Join(temp, "boundary_test.go")
				runtimeTest := fmt.Sprintf(`package migrateapp
import("testing";"github.com/jbaruch/agentic-context-registry/internal/cli")
func TestAssignmentBoundaryRuntime(t *testing.T){
 got,ok:=migrateCLIError(namedError("migrate_failed","boundary",nil)).(*cli.Error)
 if !ok || got.Code!=%q {t.Fatalf("CLI error=%%#v",got)}
}
`, value.actual)
				overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{
					filepath.Join(root, filename): service,
					filepath.Join(root, "internal/migrateapp/assignment_boundary_runtime_test.go"): testfile,
				}})
				if err != nil {
					t.Fatal(err)
				}
				for name, data := range map[string][]byte{service: []byte(content), testfile: []byte(runtimeTest), filepath.Join(temp, "overlay.json"): overlay} {
					if err := os.WriteFile(name, data, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				cmd := exec.Command("go", "test", "-overlay", filepath.Join(temp, "overlay.json"), "-count=1", "-run", "^TestAssignmentBoundaryRuntime$", "-v", "./internal/migrateapp")
				cmd.Dir = root
				output, err := cmd.CombinedOutput()
				t.Logf("actual production runtime:\n%s", output)
				if err != nil {
					t.Fatalf("runtime: %v", err)
				}
				got, err := codecensus.Analyze(changed, importer, targets)
				if err != nil {
					t.Fatal(err)
				}
				if value.diagnostic == "" {
					if len(got.Diagnostics) != 0 || !slices.Contains(got.Codes["refusal"], value.actual) {
						t.Errorf("registered flow: %v", got)
					}
				} else {
					want := fmt.Sprintf("%s:%d: refusal: %s", filename, line, value.diagnostic)
					if len(got.Diagnostics) != 1 || got.Diagnostics[0].String() != want {
						t.Errorf("diagnostics=%v, want %s", got.Diagnostics, want)
					}
				}
				if !reflect.DeepEqual(got.Codes["notice"], baseline.Codes["notice"]) {
					t.Errorf("unrelated notice vocabulary changed: %v", got.Codes["notice"])
				}
			})
		}
	}
}

// These overlays exercise the four distinct graph boundaries through the real
// migration error conversion. None of the probe globals are production source.
func TestCodeCensusDependencyProductionBoundary(t *testing.T) {
	root := commandDocsRoot(t)
	fixture := codeCensusBaseline(t, root)
	sources, targets := fixture.sources, fixture.targets
	baseline, err := fixture.baseline, fixture.err
	const prefix = "github.com/jbaruch/agentic-context-registry/"
	if err != nil || len(baseline.Diagnostics) != 0 {
		t.Fatalf("baseline: %v %v", baseline, err)
	}
	t.Logf("production files=%d refusals=%d notices=%d", len(sources), len(baseline.Codes["refusal"]), len(baseline.Codes["notice"]))
	const filename = "internal/migrateapp/service.go"
	const anchor = `return &Error{Code: code, Message: message, Cause: cause}`
	for _, flow := range []struct {
		name, body, appendix, extra, marker string
		escaped, unordered                  bool
	}{
		{name: "direct", body: `candidate:=VALUE; return &Error{Code:candidate,Message:message,Cause:cause}`, marker: "candidate:="},
		{name: "return", body: `result,_:=censusBuild(message,cause);return result`, appendix: `
func censusBuild(message string,cause error)(*Error,int){
 candidate:="migrate_failed"
 return &Error{Code:candidate,Message:message,Cause:cause},func()int{candidate=VALUE;return 0}()
}
`, marker: "candidate=", unordered: true},
		{name: "global", body: `censusMutate();return &Error{Code:censusGlobal,Message:message,Cause:cause}`, appendix: `
var censusGlobal="migrate_failed"
func censusMutate(){f:=func(){censusGlobal=VALUE};f()}
`, marker: "censusGlobal="},
		{name: "qualified", body: `cli.CensusGlobal=VALUE; return &Error{Code:cli.CensusEmit().Code,Message:message,Cause:cause}`, extra: `package cli
var CensusGlobal="migrate_failed"
func CensusEmit()*Error{return &Error{Code:CensusGlobal}}
`, marker: "cli.CensusGlobal="},
		{name: "escaped_plain", body: `candidate:="migrate_failed"
 alias:=&candidate
 candidate="migrate_failed"
 *alias=VALUE
 return &Error{Code:candidate,Message:message,Cause:cause}`, marker: "&candidate", escaped: true},
		{name: "escaped_tuple", body: `candidate:="migrate_failed"
 var alias *string
 candidate,alias="migrate_failed",&candidate
 *alias=VALUE
 return &Error{Code:candidate,Message:message,Cause:cause}`, marker: "&candidate", escaped: true},
		{name: "escaped_helper", body: `candidate:="migrate_failed"
 alias:=censusKeep(&candidate)
 candidate="migrate_failed"
 *alias=VALUE
 return &Error{Code:candidate,Message:message,Cause:cause}`, appendix: `
func censusKeep(p *string)*string{return p}
`, marker: "&candidate", escaped: true},
	} {
		for _, value := range []struct{ name, expression, actual string }{{"registered", `"usage"`, "usage"}, {"bad", `"dependency_unregistered"`, "dependency_unregistered"}, {"computed", `fmt.Sprint("dependency","_unregistered")`, "dependency_unregistered"}} {
			t.Run(flow.name+"/"+value.name, func(t *testing.T) {
				t.Parallel()
				importer := fixture.newImporter()
				changed := append([]codecensus.Source(nil), sources...)
				var content string
				for i, s := range changed {
					if s.Filename == filename {
						if strings.Count(string(s.Content), anchor) != 1 {
							t.Fatal("namedError return anchor moved")
						}
						body := strings.ReplaceAll(flow.body, "VALUE", value.expression)
						appendix := strings.ReplaceAll(flow.appendix, "VALUE", value.expression)
						content = "// Source movement must shift diagnostics.\n\n" + strings.Replace(string(s.Content), anchor, "_ = Error{Code:code,Message:message,Cause:cause}\n"+body, 1) + appendix
						changed[i].Content = []byte(content)
					}
				}
				marker := flow.marker
				if !flow.escaped {
					marker += value.expression
				}
				if strings.Count(content, marker) != 1 {
					t.Fatalf("missing/ambiguous diagnostic marker %q", marker)
				}
				line := 1 + strings.Count(content[:strings.Index(content, marker)], "\n")
				temp := t.TempDir()
				replace := map[string]string{}
				write := func(rel, body string) {
					local := filepath.Join(temp, strings.ReplaceAll(rel, "/", "_"))
					if err := os.WriteFile(local, []byte(body), 0o600); err != nil {
						t.Fatal(err)
					}
					replace[filepath.Join(root, rel)] = local
				}
				write(filename, content)
				if flow.extra != "" {
					const extra = "internal/cli/census_dependency_probe.go"
					write(extra, flow.extra)
					changed = append(changed, codecensus.Source{Package: prefix + "internal/cli", Filename: extra, Content: []byte(flow.extra)})
				}
				write("internal/migrateapp/census_dependency_runtime_test.go", fmt.Sprintf(`package migrateapp
import("testing";"github.com/jbaruch/agentic-context-registry/internal/cli")
func TestDependencyBoundaryRuntime(t *testing.T){
 got,ok:=migrateCLIError(namedError("migrate_failed","boundary",nil)).(*cli.Error)
 if !ok {t.Fatalf("CLI error=%%#v",got)}
 t.Logf("OBSERVED=%%s",got.Code)
 if got.Code!=%q && !(%t && got.Code=="migrate_failed"){t.Fatalf("CLI code=%%q",got.Code)}
}
`, value.actual, flow.unordered))
				overlay, err := json.Marshal(map[string]any{"Replace": replace})
				if err != nil {
					t.Fatal(err)
				}
				overlayFile := filepath.Join(temp, "overlay.json")
				if err := os.WriteFile(overlayFile, overlay, 0o600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("go", "test", "-overlay", overlayFile, "-count=1", "-run", "^TestDependencyBoundaryRuntime$", "-v", "./internal/migrateapp")
				cmd.Dir = root
				output, err := cmd.CombinedOutput()
				t.Logf("actual production runtime:\n%s", output)
				if err != nil {
					t.Fatal(err)
				}
				got, err := codecensus.Analyze(changed, importer, targets)
				if err != nil {
					t.Fatal(err)
				}
				var wantDiagnostics []string
				if flow.escaped || value.name != "registered" {
					message := `unregistered code "dependency_unregistered"`
					if flow.escaped || value.name == "computed" {
						message = "cannot prove code expression; use a constant or a supported assignment flow"
					}
					wantDiagnostics = []string{fmt.Sprintf("%s:%d: refusal: %s", filename, line, message)}
				}
				var diagnostics []string
				for _, d := range got.Diagnostics {
					diagnostics = append(diagnostics, d.String())
				}
				t.Logf("diagnostics=%v want=%v", diagnostics, wantDiagnostics)
				if !reflect.DeepEqual(diagnostics, wantDiagnostics) {
					t.Errorf("diagnostics=%v want=%v", diagnostics, wantDiagnostics)
				}
				// Exact real-registry sets prevent an unrelated registered seed from
				// substituting for the dependency checks above.
				wantCodes := append([]string(nil), baseline.Codes["refusal"]...)
				if !flow.escaped && value.name == "bad" {
					wantCodes = append(wantCodes, value.actual)
					slices.Sort(wantCodes)
				}
				if !reflect.DeepEqual(got.Codes["refusal"], wantCodes) {
					t.Errorf("refusals=%v want=%v", got.Codes["refusal"], wantCodes)
				}
				if !reflect.DeepEqual(got.Codes["notice"], baseline.Codes["notice"]) {
					t.Errorf("notice namespace changed: %v", got.Codes["notice"])
				}
			})
		}
	}
}

// Ordinary returned callables through namedError must keep the invoked Code.
// A registered direct seed cannot mask unregistered or computed emissions.
func TestCodeCensusReturnedCallableProductionBoundary(t *testing.T) {
	root := commandDocsRoot(t)
	fixture := codeCensusBaseline(t, root)
	sources, targets := fixture.sources, fixture.targets
	baseline, err := fixture.baseline, fixture.err
	const prefix = "github.com/jbaruch/agentic-context-registry/"
	if err != nil || len(baseline.Diagnostics) != 0 {
		t.Fatalf("baseline=%v error=%v", baseline, err)
	}
	t.Logf("production files=%d refusals=%d notices=%d", len(sources), len(baseline.Codes["refusal"]), len(baseline.Codes["notice"]))
	const filename = "internal/migrateapp/service.go"
	const anchor = `return &Error{Code: code, Message: message, Cause: cause}`
	for _, route := range []string{"direct", "returned", "returned_unseeded", "tuple", "tuple_forward", "tuple_isolation", "conversion", "interface_dispatch"} {
		for _, value := range []struct{ name, expression, actual string }{
			{"registered", `"usage"`, "usage"},
			{"bad", `"returned_unregistered"`, "returned_unregistered"},
			{"computed", `fmt.Sprint("returned", "_unregistered")`, "returned_unregistered"},
		} {
			t.Run(route+"/"+value.name, func(t *testing.T) {
				t.Parallel()
				importer := fixture.newImporter()
				callee := "censusReturnedSupplier()"
				seed := `_ = censusReturnedOutput("migrate_failed",message,cause)
 `
				bind := "chosen := " + callee
				if route == "direct" {
					callee = "censusReturnedOutput"
					bind = "chosen := " + callee
				}
				if route == "returned_unseeded" {
					seed = ""
				}
				if route == "tuple" || route == "tuple_forward" {
					bind = "chosen, _ := " + callee
				}
				if route == "tuple_isolation" {
					seed = `_ = censusReturnedAlpha("migrate_failed",message,cause)
 `
					bind = "chosen, _ := censusReturnedSupplier()"
				}
				if route == "conversion" {
					bind = "chosen := censusReturnedFn(censusReturnedOutput)"
				}
				if route == "interface_dispatch" {
					seed = `_ = censusReturnedImpl{}.emit("migrate_failed",message,cause)
 `
					bind = "var chosen censusReturnedEmitter = censusReturnedImpl{}"
				}
				body := `_ = Error{Code:code,Message:message,Cause:cause}
 ` + seed + bind + `
 return chosen(` + value.expression + `,message,cause)`
				if route == "interface_dispatch" {
					body = `_ = Error{Code:code,Message:message,Cause:cause}
 ` + seed + bind + `
 return chosen.emit(` + value.expression + `,message,cause)`
				}
				suffix := `
func censusReturnedOutput(candidate,message string,cause error)*Error {return &Error{Code:candidate,Message:message,Cause:cause}}
func censusReturnedSupplier() func(string,string,error)*Error {return censusReturnedOutput}
`
				if route == "tuple" {
					suffix = `
func censusReturnedOutput(candidate,message string,cause error)*Error {return &Error{Code:candidate,Message:message,Cause:cause}}
func censusReturnedSupplier() (func(string,string,error)*Error, bool) {return censusReturnedOutput, true}
`
				}
				if route == "tuple_forward" {
					suffix = `
func censusReturnedOutput(candidate,message string,cause error)*Error {return &Error{Code:candidate,Message:message,Cause:cause}}
func censusReturnedPair() (func(string,string,error)*Error, bool) {return censusReturnedOutput, true}
func censusReturnedSupplier() (func(string,string,error)*Error, bool) {return censusReturnedPair()}
`
				}
				if route == "tuple_isolation" {
					suffix = `
type censusProbe struct{Code string}
func censusReturnedAlpha(candidate,message string,cause error)*Error {return &Error{Code:candidate,Message:message,Cause:cause}}
func censusReturnedBeta(candidate,message string,cause error)*Error {_ = censusProbe{Code:candidate}; return &Error{Code:"migrate_failed",Message:message,Cause:cause}}
func censusReturnedSupplier() (func(string,string,error)*Error, func(string,string,error)*Error) {return censusReturnedAlpha, censusReturnedBeta}
`
				}
				if route == "conversion" {
					suffix = `
type censusReturnedFn func(string,string,error)*Error
func censusReturnedOutput(candidate,message string,cause error)*Error {return &Error{Code:candidate,Message:message,Cause:cause}}
`
				}
				if route == "interface_dispatch" {
					suffix = `
type censusReturnedEmitter interface{ emit(string,string,error)*Error }
type censusReturnedImpl struct{}
func (censusReturnedImpl) emit(candidate,message string,cause error)*Error {return &Error{Code:candidate,Message:message,Cause:cause}}
`
				}
				changed := append([]codecensus.Source(nil), sources...)
				content := ""
				for i, s := range changed {
					if s.Filename == filename {
						if strings.Count(string(s.Content), anchor) != 1 {
							t.Fatal("anchor not unique")
						}
						content = "// source movement\n\n" + strings.Replace(string(s.Content), anchor, body, 1) + suffix
						changed[i].Content = []byte(content)
					}
				}
				if content == "" {
					t.Fatal("source not found")
				}
				marker := "return chosen(" + value.expression
				if route == "interface_dispatch" {
					marker = "return chosen.emit(" + value.expression
				}
				if strings.Count(content, marker) != 1 {
					t.Fatal("marker not unique")
				}
				line := 1 + strings.Count(content[:strings.Index(content, marker)], "\n")
				dir := t.TempDir()
				runtime := fmt.Sprintf(`package migrateapp
import("testing";"github.com/jbaruch/agentic-context-registry/internal/cli")
func TestReturnedProductionRuntime(t *testing.T){ got,ok:=migrateCLIError(namedError("migrate_failed","probe",nil)).(*cli.Error); if !ok {t.Fatalf("error=%%#v",got)};t.Logf("ACTUAL=%%s",got.Code);if got.Code!=%q {t.Fatalf("got=%%q",got.Code)} }
`, value.actual)
				for n, b := range map[string]string{"service.go": content, "runtime_test.go": runtime} {
					if err := os.WriteFile(filepath.Join(dir, n), []byte(b), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				overlay, marshalErr := json.Marshal(map[string]any{"Replace": map[string]string{
					filepath.Join(root, filename): filepath.Join(dir, "service.go"),
					filepath.Join(root, "internal/migrateapp/shipaccept_returned_runtime_test.go"): filepath.Join(dir, "runtime_test.go"),
				}})
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				overlayFile := filepath.Join(dir, "overlay.json")
				if err := os.WriteFile(overlayFile, overlay, 0o600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("go", "test", "-overlay", overlayFile, "-count=1", "-run", "^TestReturnedProductionRuntime$", "-v", "./internal/migrateapp")
				cmd.Dir = root
				output, err := cmd.CombinedOutput()
				t.Logf("runtime:\n%s", output)
				if err != nil {
					t.Fatal(err)
				}
				analyzeTargets := targets
				if route == "tuple_isolation" {
					analyzeTargets = append(append([]codecensus.Target(nil), targets...), codecensus.Target{
						Package:    prefix + "internal/migrateapp",
						Type:       "censusProbe",
						Field:      "Code",
						Namespace:  "probe",
						Registered: []string{"usage"},
					})
				}
				got, err := codecensus.Analyze(changed, importer, analyzeTargets)
				if err != nil {
					t.Fatal(err)
				}
				t.Logf("diagnostics=%v expected target source=%s:%d probe=%v", got.Diagnostics, filename, line, got.Codes["probe"])
				want := append([]string(nil), baseline.Codes["refusal"]...)
				if (route == "direct" || route == "returned" || route == "conversion") && value.name == "bad" {
					want = append(want, value.actual)
					slices.Sort(want)
				}
				if route == "direct" {
					if !reflect.DeepEqual(got.Codes["refusal"], want) {
						t.Errorf("codes=%v want=%v", got.Codes["refusal"], want)
					}
				} else {
					for _, code := range baseline.Codes["refusal"] {
						if !slices.Contains(got.Codes["refusal"], code) {
							t.Errorf("baseline code lost: %s", code)
						}
					}
					for _, code := range got.Codes["refusal"] {
						if !slices.Contains(baseline.Codes["refusal"], code) && code != value.actual {
							t.Errorf("unexpected code: %s", code)
						}
					}
				}
				if !reflect.DeepEqual(got.Codes["notice"], baseline.Codes["notice"]) {
					t.Error("notice vocabulary changed")
				}
				if slices.Contains(got.Codes["probe"], value.actual) || slices.Contains(got.Codes["probe"], "returned_unregistered") {
					t.Errorf("uninvoked tuple slot received the argument: probe=%v", got.Codes["probe"])
				}
				for _, d := range got.Diagnostics {
					if d.Namespace == "probe" && strings.Contains(d.Message, "unregistered code") {
						t.Errorf("uninvoked tuple slot diagnostic: %s", d.String())
					}
				}
				if value.name == "registered" {
					if route == "interface_dispatch" {
						located := false
						for _, d := range got.Diagnostics {
							if d.Namespace == "refusal" && d.Position.Filename == filename && d.Position.Line > 0 {
								located = true
							}
						}
						if !slices.Contains(got.Codes["refusal"], value.actual) && !located {
							t.Error("registered unresolved emission omitted without target uncertainty")
						}
						return
					}
					for _, d := range got.Diagnostics {
						if d.Namespace != "probe" {
							t.Errorf("registered control=%v", got.Diagnostics)
							break
						}
					}
					return
				}
				meaningful := false
				for _, d := range got.Diagnostics {
					if d.Namespace == "refusal" && d.Position.Filename == filename && d.Position.Line > 0 {
						meaningful = true
					}
				}
				if !meaningful {
					t.Error("runtime emits unregistered code without target uncertainty")
				}
				if (route == "direct" || route == "conversion") && (len(got.Diagnostics) != 1 || got.Diagnostics[0].Position.Line != line) {
					t.Errorf("%s diagnostic location mismatch", route)
				}
			})
		}
	}
}

// Keep namedError's original Code dependency while calling seeded helpers with
// its actual error result signature. An unrelated parameter fallback cannot
// substitute for the source-located refusal diagnostic.
func TestCodeCensusErrorResultProductionBoundary(t *testing.T) {
	root := commandDocsRoot(t)
	fixture := codeCensusBaseline(t, root)
	sources, targets := fixture.sources, fixture.targets
	baseline, err := fixture.baseline, fixture.err
	// The static census includes the legacy exclusion and unsupported receipt
	// notices, the package archive cache notice, the tracked realization codes,
	// the producer input, public skill hold, missing selected skill, and v2
	// manifest compatibility refusals, the skill lint and review refusals,
	// the uninstall notices for retained incompatible packages and skipped
	// directory cleanup, the Tessl snapshot pin notice, the detected and
	// installed agent selection notices, the lock policy Git access notice,
	// and the development build notice.
	if err != nil || len(sources) == 0 || len(baseline.Codes["refusal"]) != 103 || len(baseline.Codes["notice"]) != 27 || len(baseline.Diagnostics) != 0 {
		t.Fatalf("baseline files=%d result=%v err=%v", len(sources), baseline, err)
	}
	for _, code := range []string{
		"hold_unsupported", "tracked_realization_unverified", "unsupported_adapter_capability",
		"invalid_plugin_manifest", "package_directory_not_found", "incompatible_package", "invalid_os", "artifact_not_in_package",
		"review_response_invalid", "review_runner_unavailable", "skill_discovery_failed", "skill_lint_failed",
		"skill_operation_cancelled", "skill_read_failed", "skill_review_failed", "skill_root_failed",
	} {
		if !slices.Contains(baseline.Codes["refusal"], code) {
			t.Errorf("missing refusal %s", code)
		}
	}
	for _, code := range []string{"adapter_hook_skipped", "ambiguous_legacy_git_exclusion", "development_build", "directory_cleanup_skipped", "git_access_failed", "package_archive_cache_unavailable", "stage_tracked_realization", "stale_transaction_staging", "tessl_snapshot_pin", "uninstall_retained_incompatible", "unsupported_git_exclusion_receipt_version"} {
		if !slices.Contains(baseline.Codes["notice"], code) {
			t.Errorf("missing notice %s", code)
		}
	}
	t.Logf("baseline: %d sources / %d refusals / %d notices / %d diagnostics", len(sources), len(baseline.Codes["refusal"]), len(baseline.Codes["notice"]), len(baseline.Diagnostics))
	for _, route := range []struct {
		name, bind, call string
		finite           bool
	}{
		{"direct", `chosen:=censusErrorOutput`, `chosen(VALUE,message,cause)`, true},
		{"slice", `chosen:=[]func(string,string,error)error{censusErrorOutput}`, `chosen[0](VALUE,message,cause)`, false},
		{"map", `chosen:=map[int]func(string,string,error)error{0:censusErrorOutput}`, `chosen[0](VALUE,message,cause)`, false},
		{"interface", `censusErrorImpl{}.Emit("migrate_failed",message,cause);var chosen censusErrorEmitter=censusErrorImpl{}`, `chosen.Emit(VALUE,message,cause)`, false},
	} {
		for _, val := range []struct{ name, expr, actual string }{{"registered", `"usage"`, "usage"}, {"bad", `"error_result_unregistered"`, "error_result_unregistered"}, {"computed", `fmt.Sprint("error_result","_unregistered")`, "error_result_unregistered"}} {
			t.Run(route.name+"/"+val.name, func(t *testing.T) {
				t.Parallel()
				importer := fixture.newImporter()
				const filename = "internal/migrateapp/service.go"
				const anchor = `return &Error{Code: code, Message: message, Cause: cause}`
				body := `_ = Error{Code:code,Message:message,Cause:cause}
 censusErrorOutput("migrate_failed",message,cause)
 ` + route.bind + `
 return ` + strings.ReplaceAll(route.call, "VALUE", val.expr)
				suffix := `
 func censusErrorOutput(candidate,message string,cause error)error{return &Error{Code:candidate,Message:message,Cause:cause}}
`
				if route.name == "interface" {
					suffix += `
 type censusErrorEmitter interface{Emit(string,string,error)error}
 type censusErrorImpl struct{}
 func(censusErrorImpl)Emit(candidate,message string,cause error)error{return &Error{Code:candidate,Message:message,Cause:cause}}
`
				}
				changed := append([]codecensus.Source(nil), sources...)
				content := ""
				for i, s := range changed {
					if s.Filename == filename {
						if strings.Count(string(s.Content), anchor) != 1 {
							t.Fatal("namedError anchor moved")
						}
						content = "// Shifted production input\n\n" + strings.Replace(string(s.Content), anchor, body, 1) + suffix
						content = strings.ReplaceAll(content, "chosen", "renamedCallee")
						changed[i].Content = []byte(content)
					}
				}
				if content == "" || strings.Count(content, val.expr) != 1 {
					t.Fatal("missing or ambiguous production input")
				}
				line := 1 + strings.Count(content[:strings.Index(content, val.expr)], "\n")
				dir := t.TempDir()
				runtimeTest := fmt.Sprintf(`package migrateapp
import("testing";"github.com/jbaruch/agentic-context-registry/internal/cli")
func TestErrorResultRuntime(t *testing.T){got,ok:=migrateCLIError(namedError("migrate_failed","probe",nil)).(*cli.Error);if !ok{t.Fatalf("error=%%#v",got)};t.Logf("ACTUAL=%%s",got.Code);if got.Code!=%q{t.Fatal(got.Code)}}
`, val.actual)
				for name, data := range map[string]string{"service.go": content, "runtime_test.go": runtimeTest} {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{filepath.Join(root, filename): filepath.Join(dir, "service.go"), filepath.Join(root, "internal/migrateapp/error_result_runtime_test.go"): filepath.Join(dir, "runtime_test.go")}})
				if err != nil {
					t.Fatal(err)
				}
				overlayFile := filepath.Join(dir, "overlay.json")
				if err := os.WriteFile(overlayFile, overlay, 0o600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("go", "test", "-overlay", overlayFile, "-count=1", "-run", "^TestErrorResultRuntime$", "-v", "./internal/migrateapp")
				cmd.Dir = root
				out, err := cmd.CombinedOutput()
				t.Logf("production runtime:\n%s", out)
				if err != nil {
					t.Fatal(err)
				}
				got, err := codecensus.Analyze(changed, importer, targets)
				if err != nil {
					t.Fatal(err)
				}
				var diagnostics []string
				for _, d := range got.Diagnostics {
					diagnostics = append(diagnostics, d.String())
				}
				var wantDiagnostics []string
				wantCodes := append([]string(nil), baseline.Codes["refusal"]...)
				if !route.finite || val.name == "computed" {
					wantDiagnostics = []string{fmt.Sprintf("%s:%d: refusal: cannot prove code expression; use a constant or a supported assignment flow", filename, line)}
				} else if val.name == "bad" {
					wantCodes = append(wantCodes, val.actual)
					slices.Sort(wantCodes)
					wantDiagnostics = []string{fmt.Sprintf("%s:%d: refusal: unregistered code %q", filename, line, val.actual)}
				}
				if !reflect.DeepEqual(diagnostics, wantDiagnostics) || !reflect.DeepEqual(got.Codes["refusal"], wantCodes) {
					t.Errorf("got=%v want codes=%v diagnostics=%v", got, wantCodes, wantDiagnostics)
				}
				if !reflect.DeepEqual(got.Codes["notice"], baseline.Codes["notice"]) {
					t.Errorf("notice changed: %v", got.Codes["notice"])
				}
			})
		}
	}
}

func TestCodeCensusSelectProductionBoundary(t *testing.T) {
	root := commandDocsRoot(t)
	f := codeCensusBaseline(t, root)
	if f.err != nil || len(f.baseline.Diagnostics) > 0 {
		t.Fatalf("production baseline: %v, %v", f.err, f.baseline.Diagnostics)
	}
	// Use a registered code absent from the unmodified census so that another
	// production emitter cannot satisfy the assertion for this select.
	var label string
	for _, code := range cli.RefusalCodes {
		if !slices.Contains(f.baseline.Codes["refusal"], code) {
			label = code
			break
		}
	}
	if label == "" {
		t.Fatal("the select fixture needs a distinct registered refusal code")
	}
	const file = "internal/migrateapp/service.go"
	const anchor = "func namedError(code, message string, cause error) error {"
	body := fmt.Sprintf(`
	if message == "select fixture" {
		ready := make(chan int, 1)
		select {
		case ready <- 1:
			return &Error{Code: code, Message: message, Cause: cause}
		case <-func() chan int { code = %q; return nil }():
		}
	}
`, label)
	changed := slices.Clone(f.sources)
	dir := t.TempDir()
	for i, source := range changed {
		if source.Filename == file {
			if strings.Count(string(source.Content), anchor) != 1 {
				t.Fatal("namedError declaration moved")
			}
			changed[i].Content = []byte(strings.Replace(string(source.Content), anchor, anchor+body, 1))
			writeDocsFile(t, dir, "service.go", changed[i].Content, 0o600)
		}
	}
	runtimeTest := fmt.Sprintf(`package migrateapp
import ("testing"; "github.com/jbaruch/agentic-context-registry/internal/cli")
func TestSelectForward(t *testing.T) {
	err := migrateCLIError(namedError("usage", "select fixture", nil))
	got, ok := err.(*cli.Error)
	if !ok || got.Code != %q { t.Fatalf("forwarded error = %%#v", err) }
}
`, label)
	writeDocsFile(t, dir, "forward_test.go", []byte(runtimeTest), 0o600)
	overlay, err := json.Marshal(map[string]any{"Replace": map[string]string{
		filepath.Join(root, file): filepath.Join(dir, "service.go"),
		filepath.Join(root, "internal/migrateapp/select_forward_test.go"): filepath.Join(dir, "forward_test.go"),
	}})
	if err != nil {
		t.Fatal(err)
	}
	writeDocsFile(t, dir, "overlay.json", overlay, 0o600)
	cmd := exec.Command("go", "test", "-overlay", filepath.Join(dir, "overlay.json"), "-count=1", "-run", "^TestSelectForward$", "./internal/migrateapp")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("runtime: %v\n%s", err, out)
	}
	got, err := codecensus.Analyze(changed, f.newImporter(), f.targets)
	if err != nil || len(got.Diagnostics) > 0 {
		t.Fatalf("analyze: %v, diagnostics %v", err, got.Diagnostics)
	}
	want := append(slices.Clone(f.baseline.Codes["refusal"]), label)
	slices.Sort(want)
	if !slices.Equal(got.Codes["refusal"], want) || !slices.Equal(got.Codes["notice"], f.baseline.Codes["notice"]) {
		t.Errorf("select forwarding %q: got %v, baseline %v", label, got.Codes, f.baseline.Codes)
	}
}
