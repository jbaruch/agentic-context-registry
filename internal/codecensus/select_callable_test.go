package codecensus

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSelectLoopCarriedWriterAgainstRuntime(t *testing.T) {
	const source = `package sample
type Error struct{ Code string }
type Notice struct{ Code string }
var trace string
var observed []string
func emit() Notice {
 code := "entry"
 saved := code
 %[1]s
 %[2]s {
  %[3]s
  %[4]s
 }
 return Notice{Code: saved}
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectcallable\n\ngo 1.25\n")
	for _, tc := range []struct{ name, setup, loop, selection, writer, trace string }{
		{"send_rhs", `var disabled chan int; change := func() int { trace += "f"; return 0 }`,
			`for i := 0; i < 2; i++`,
			`ready := make(chan int, 1)
 select {
 case ready <- func() int { trace += "s"; return 1 }():
  observed = append(observed, Error{Code: code}.Code)
 case disabled <- change():
 }`,
			`func() int { trace += "w"; code = "operand_unregistered"; return 0 }`, "sfsw"},
		{"receive_channel", `change := func() chan int { trace += "f"; return nil }`,
			`for range 2`,
			`ready := make(chan int, 1)
 select {
 case ready <- func() int { trace += "s"; return 1 }():
  observed = append(observed, Error{Code: code}.Code)
 case <-change():
 }`,
			`func() chan int { trace += "w"; code = "operand_unregistered"; return nil }`, "sfsw"},
		{"receive_destination", `var disabled chan int; var slots [1]int
 ready := make(chan int, 1)
 change := func() int { if len(ready) != 0 { panic("early destination") }; trace += "f"; return 0 }`,
			`for i := 0; i < 2; i++`,
			`ready <- 7
 select {
 case slots[change()] = <-func() chan int { trace += "r"; return ready }():
  if slots[0] != 7 { panic("missing receive assignment") }
  observed = append(observed, Error{Code: code}.Code)
 case disabled <- func() int { trace += "s"; return 1 }():
 }`,
			`func() int { if len(ready) != 0 { panic("early destination") }
 trace += "w"
 code = "operand_unregistered"
 return 0
 }`, "rsfrsw"},
	} {
		for _, wrapped := range []bool{false, true} {
			name, write := tc.name, "change = "+tc.writer
			if wrapped {
				name += "_wrapped"
				signature, _, _ := strings.Cut(tc.writer, " {")
				write = fmt.Sprintf("write := %s\n  change = %s { return write() }", tc.writer, signature)
			}
			t.Run(name, func(t *testing.T) {
				input := fmt.Sprintf(source, tc.setup, tc.loop, tc.selection, write)
				dir := filepath.Join(root, name)
				writeAssignmentFixture(t, filepath.Join(dir, "source.go"), input)
				writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), fmt.Sprintf(`package sample
import ("slices"; "testing")
func TestRuntime(t *testing.T) {
 saved := emit()
 if !slices.Equal(observed, []string{"entry", "operand_unregistered"}) || saved.Code != "entry" || trace != %q {
  t.Fatalf("observed=%%v, saved=%%q, trace=%%q", observed, saved.Code, trace)
 }
}
`, tc.trace))
				file := "moved/" + name + ".go"
				got, err := Analyze([]Source{{Package: "sample", Filename: file, Content: []byte(input)}}, nil, []Target{
					{Package: "sample", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"entry"}},
					{Package: "sample", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"entry"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				want := map[string][]string{"refusal": {"entry", "operand_unregistered"}, "notice": {"entry"}}
				diagnostics := []string{fmt.Sprintf(`%s:%d: refusal: unregistered code "operand_unregistered"`, file, sourceLine(input, `code = "operand_unregistered"`))}
				if !reflect.DeepEqual(got.Codes, want) || !reflect.DeepEqual(diagnosticStrings(got), diagnostics) {
					t.Errorf("codes = %v, want %v, diagnostics = %v, want %v", got.Codes, want, got.Diagnostics, diagnostics)
				}
			})
		}
	}
	pendingWriteRuntime(t, root)
}

func TestSelectLoopCapturePathsAgainstRuntime(t *testing.T) {
	const source = `package sample
type Error struct{ Code string }
type ReturnOnly struct{ Code string }
type BreakOnly struct{ Code string }
type AfterPost struct{ Code string }
type Fresh struct{ Code string }
func emit() Error {
 code := "entry"
 ready := make(chan int, 1)
 read := func() Error { return Error{Code: "entry"} }
 for {
  select {
  case ready <- 1:
   read = func() Error { return Error{Code: code} }
  default:
   code = "reader_unregistered"
   return read()
  }
 }
}
func exitPaths(returnNow bool) func() ReturnOnly {
 code := "entry"
 var ready chan int
 if returnNow { ready = make(chan int, 1) }
 for i := 0; i < 1; i++ {
  select {
  case ready <- 1:
   return func() ReturnOnly { return ReturnOnly{Code: code} }
  default:
   code = "sibling_only"
   code = "entry"
  }
 }
 return func() ReturnOnly { return ReturnOnly{Code: "continued"} }
}
func breakPath() BreakOnly {
 code := "entry"
 read := func() BreakOnly { return BreakOnly{Code: "entry"} }
 ready := make(chan int, 1)
 for {
  select {
  case ready <- 1:
   read = func() BreakOnly { return BreakOnly{Code: code} }
  default:
   code = "back_edge_only"
   code = "entry"
   continue
  }
  break
 }
 code = "after_break"
 return read()
}
func postPath() AfterPost {
 code := "entry"
 noop := func() {}
 change, pending := noop, noop
 for i := 0; i < 2; func() { change(); change = pending; i++ }() {
  select {
  default:
   pending = func() { code = "in_post" }
   continue
  }
 }
 return AfterPost{Code: code}
}
func freshBinding() Fresh {
 change := func() {}
 done := false
 for code := "entry"; ; {
  select {
  default:
   change()
   if code != "entry" { panic("wrong binding") }
   if done { return Fresh{Code: code} }
   change = func() { code = "old_binding_only" }
   done = true
  }
 }
}
`
	// Reset the lexical value before each back edge so a reader that wrongly
	// reaches that edge observes a value it cannot otherwise see at formation.
	const runtime = `package sample
import "testing"
func TestRuntime(t *testing.T) {
 if got := emit().Code; got != "reader_unregistered" { t.Fatal(got) }
 if a, b := exitPaths(true)().Code, exitPaths(false)().Code; a != "entry" || b != "continued" { t.Fatal(a, b) }
 if got := breakPath().Code; got != "after_break" { t.Fatal(got) }
 if got := postPath().Code; got != "in_post" { t.Fatal(got) }
 if got := freshBinding().Code; got != "entry" { t.Fatal(got) }
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectcapturepaths\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(root, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(root, "source_test.go"), runtime)
	const file = "moved/capture_paths.go"
	got, err := Analyze([]Source{{Package: "sample", Filename: file, Content: []byte(source)}}, nil, []Target{
		{Package: "sample", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"entry"}},
		{Package: "sample", Type: "ReturnOnly", Field: "Code", Namespace: "return", Registered: []string{"continued", "entry"}},
		{Package: "sample", Type: "BreakOnly", Field: "Code", Namespace: "break", Registered: []string{"after_break", "entry"}},
		{Package: "sample", Type: "AfterPost", Field: "Code", Namespace: "post", Registered: []string{"entry", "in_post"}},
		{Package: "sample", Type: "Fresh", Field: "Code", Namespace: "fresh", Registered: []string{"entry"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"refusal": {"entry", "reader_unregistered"},
		"return":  {"continued", "entry"},
		"break":   {"after_break", "entry"},
		"post":    {"entry", "in_post"},
		"fresh":   {"entry"},
	}
	diagnostics := []string{fmt.Sprintf(`%s:%d: refusal: unregistered code "reader_unregistered"`, file, sourceLine(source, `code = "reader_unregistered"`))}
	if !reflect.DeepEqual(got.Codes, want) || !reflect.DeepEqual(diagnosticStrings(got), diagnostics) {
		t.Errorf("codes = %v, want %v, diagnostics = %v, want %v", got.Codes, want, got.Diagnostics, diagnostics)
	}
	pendingWriteRuntime(t, root)
}

func TestSelectLoopCallableEffectFixedPointAgainstRuntime(t *testing.T) {
	const source = `package sample
type Error struct{ Code string }
var trace string
var observed []string
func emit() {
 code := "entry"
 noop := func() int { trace += "n"; return 0 }
 write := func() int { trace += "w"; code = "chain_unregistered"; return 0 }
 next := noop
 first, second, third := noop, noop, noop
 var disabled chan int
 for range 4 {
  ready := make(chan int, 1)
  select {
  case ready <- first():
   observed = append(observed, Error{Code: code}.Code)
  case disabled <- next():
  }
  first, second, third = second, third, func() int { trace += "f"; next = write; return 0 }
 }
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectfixedpoint\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(root, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(root, "source_test.go"), `package sample
import ("slices"; "testing")
func TestRuntime(t *testing.T) {
 emit()
 if !slices.Equal(observed, []string{"entry", "entry", "entry", "chain_unregistered"}) || trace != "nnnnnnfw" {
  t.Fatalf("observed=%v, trace=%q", observed, trace)
 }
}
`)
	const file = "moved/rebinding.go"
	got, err := Analyze([]Source{{Package: "sample", Filename: file, Content: []byte(source)}}, nil, []Target{
		{Package: "sample", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"entry"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"chain_unregistered", "entry"}
	diagnostics := []string{
		fmt.Sprintf(`%s:%d: refusal: unregistered code "chain_unregistered"`, file, sourceLine(source, `code = "chain_unregistered"`)),
	}
	if !reflect.DeepEqual(got.Codes["refusal"], want) || !reflect.DeepEqual(diagnosticStrings(got), diagnostics) {
		t.Errorf("codes = %v, want %v, diagnostics = %v, want %v", got.Codes["refusal"], want, got.Diagnostics, diagnostics)
	}
	pendingWriteRuntime(t, root)
}

func TestSelectDistinctCarriedBindingPairsAgainstRuntime(t *testing.T) {
	const fixture = `package sample
type Recent struct{ Code string }
type Older struct{ Code string }
func emit() (Recent, Older) {
 read := func() Recent { return Recent{Code: "entry"} }
 readOlder := func() Older { return Older{Code: "entry"} }
 lastRecent := read
 previousOlder, lastOlder := readOlder, readOlder
 idle := func() chan int { return nil }
 writeOlder, write, lastWrite := idle, idle, idle
 %[3]s
 %[4]s {
  %[5]s
  change := func() chan int { code = "changed"; return nil }
  read, lastRecent = lastRecent, func() Recent { return Recent{Code: code} }
  readOlder, previousOlder, lastOlder = previousOlder, lastOlder, func() Older { return Older{Code: code} }
  writeOlder, write, lastWrite = write, lastWrite, %[1]s
 }
 // The older pair keeps the first iteration's cell, the recent pair keeps
 // the second, and both survive the third allocation at the same declaration.
 _, _ = writeOlder, write
 select {
 case <-%[2]s():
 default:
  return read(), readOlder()
 }
 panic("unreachable")
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectpairs\n\ngo 1.25\n")
	for _, tc := range []struct {
		name, writer, callee, changedNamespace string
		outside, loop, inside                  string
	}{
		{"direct_recent", "change", "write", "recent", "", "for range 3", `code := "entry"`},
		{"direct_older", "change", "writeOlder", "older", "", "for range 3", `code := "entry"`},
		{"wrapped_recent", "func() chan int { return change() }", "write", "recent", "", "for range 3", `code := "entry"`},
		{"wrapped_older", "func() chan int { return change() }", "writeOlder", "older", "", "for range 3", `code := "entry"`},
		{"uninvoked_wrapper", "func() chan int { return change() }", "idle", "", "", "for range 3", `code := "entry"`},
		{"shared", "func() chan int { return change() }", "write", "both", `code := "entry"`, "for range 3", `code = "entry"`},
		{"range_define", "func() chan int { return change() }", "writeOlder", "older", "", "for _, code := range []string{\"\",\"\",\"\"}", `code = "entry"`},
		{"range_assign", "change", "writeOlder", "both", "var code string", "for _, code = range []string{\"\",\"\",\"\"}", `code = "entry"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := fmt.Sprintf(fixture, tc.writer, tc.callee, tc.outside, tc.loop, tc.inside)
			wantRecent, wantOlder := "entry", "entry"
			if tc.changedNamespace == "recent" || tc.changedNamespace == "both" {
				wantRecent = "changed"
			}
			if tc.changedNamespace == "older" || tc.changedNamespace == "both" {
				wantOlder = "changed"
			}
			dir := filepath.Join(root, tc.name)
			writeAssignmentFixture(t, filepath.Join(dir, "source.go"), source)
			writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), fmt.Sprintf(`package sample
import "testing"
func TestRuntime(t *testing.T) {
 a, b := emit()
 if a.Code != %q || b.Code != %q { t.Fatal(a, b) }
}
`, wantRecent, wantOlder))
			file := "moved/" + tc.name + ".go"
			got, err := Analyze([]Source{{Package: "sample", Filename: file, Content: []byte(source)}}, nil, []Target{
				{Package: "sample", Type: "Recent", Field: "Code", Namespace: "recent", Registered: []string{"entry"}},
				{Package: "sample", Type: "Older", Field: "Code", Namespace: "older", Registered: []string{"entry"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string][]string{"recent": {"entry"}, "older": {"entry"}}
			var diagnostics []string
			for _, ns := range []string{"older", "recent"} {
				if tc.changedNamespace == ns || tc.changedNamespace == "both" {
					want[ns] = []string{"changed", "entry"}
					diagnostics = append(diagnostics, fmt.Sprintf(`%s:%d: %s: unregistered code "changed"`, file, sourceLine(source, `code = "changed"`), ns))
				}
			}
			if !reflect.DeepEqual(got.Codes, want) || !reflect.DeepEqual(diagnosticStrings(got), diagnostics) {
				t.Errorf("codes = %v, want %v, diagnostics = %v, want %v", got.Codes, want, got.Diagnostics, diagnostics)
			}
		})
	}
	pendingWriteRuntime(t, root)
}

func TestRangeDestinationTimingAgainstRuntime(t *testing.T) {
	const source = `package sample
type Before struct{ Code string }
type Destination struct{ Code string }
type Body struct{ Code string }
var trace string
func emit() {
 code := "entry"
 values := func() [2]int {
  trace += "R"
  _ = Before{Code:code}
  code = "range_value"
  return [2]int{}
 }
 index := func() int {
  trace += "L"
  _ = Destination{Code:code}
  code = "destination_run"
  return 0
 }
 var slots [1]int
 for slots[index()] = range values() {
  trace += "B"
  _ = Body{Code:code}
  code = "next_iteration"
 }
 // len is constant and there is no second iteration variable. The
 // aggregate is not evaluated and must not emit a Before vocabulary fact.
 for _ = range [1]Before{{Code:"not_evaluated"}} {}
}`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module rangetiming\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(root, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(root, "source_test.go"), `package sample
import "testing"
func TestRuntime(t *testing.T) {
 emit()
 if trace!="RLBLB" {t.Fatal(trace)}
}
`)
	pendingWriteRuntime(t, root)
	got, err := Analyze([]Source{{Package: "sample", Filename: "moved/range_timing.go", Content: []byte(source)}}, nil, []Target{
		{Package: "sample", Type: "Before", Field: "Code", Namespace: "before", Registered: []string{"entry"}},
		{Package: "sample", Type: "Destination", Field: "Code", Namespace: "destination", Registered: []string{"entry", "next_iteration", "range_value"}},
		{Package: "sample", Type: "Body", Field: "Code", Namespace: "body", Registered: []string{"destination_run", "entry", "next_iteration", "range_value"}},
	})
	want := map[string][]string{"before": {"entry"}, "destination": {"entry", "next_iteration", "range_value"}, "body": {"destination_run", "entry", "next_iteration", "range_value"}}
	if err != nil || !reflect.DeepEqual(got.Codes, want) || len(got.Diagnostics) != 0 {
		t.Fatalf("got %v (%v), want %v and no diagnostics", got, err, want)
	}
}

func TestSelectRepeatedCaptureTailKeepsIndependentCell(t *testing.T) {
	const source = `package sample
type Deep struct{ Code string }
type Isolated struct{ Code string }
func emit() Isolated {
 head := func() {}
 isolated := func() Isolated { return Isolated{Code:"entry"} }
 for i:=range 7 {
  code := "entry"
  if i==0 {
   isolated=func() Isolated{return Isolated{Code:code}}
   continue
  }
  prev:=head
  head=func(){
   prev()
   code="tail_changed"
   _=Deep{Code:code}
  }
 }
 select {
 case <-func() chan int { head(); return nil }():
 default:
 }
 return isolated()
}`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module capturetail\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(root, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(root, "source_test.go"), `package sample
import "testing"
func TestRuntime(t *testing.T) {if got:=emit().Code;got!="entry"{t.Fatal(got)}}
`)
	pendingWriteRuntime(t, root)
	const path = "moved/repeated_capture.go"
	got, err := Analyze([]Source{{Package: "sample", Filename: path, Content: []byte(source)}}, nil, []Target{
		{Package: "sample", Type: "Deep", Field: "Code", Namespace: "deep", Registered: []string{"entry"}},
		{Package: "sample", Type: "Isolated", Field: "Code", Namespace: "isolated", Registered: []string{"entry"}},
	})
	want := map[string][]string{"deep": {"entry", "tail_changed"}, "isolated": {"entry"}}
	diagnostic := fmt.Sprintf(`%s:%d: deep: unregistered code "tail_changed"`, path, sourceLine(source, `code="tail_changed"`))
	if err != nil || !reflect.DeepEqual(got.Codes, want) || !reflect.DeepEqual(diagnosticStrings(got), []string{diagnostic}) {
		t.Fatalf("got %v (%v), want %v with %s", got, err, want, diagnostic)
	}
}

func TestUnresolvedCallbackRetainsEscapedCell(t *testing.T) {
	const source = `package sample
type Output struct{Code string}
var observed Output
type Saver interface{Save(func())}
func setup(s Saver) {
 code:="entry"
 s.Save(func(){observed=Output{Code:code}})
 code="after_escape"
}`
	dir := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(dir, "go.mod"), "module callbackescape\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(dir, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), `package sample
import "testing"
type SaveFunc func(func())
func (f SaveFunc) Save(cb func()){f(cb)}
func TestRuntime(t *testing.T){
 var callback func()
 setup(SaveFunc(func(f func()){callback=f}))
 callback()
 if observed.Code!="after_escape"{t.Fatal(observed)}
}`)
	pendingWriteRuntime(t, dir)
	const path = "moved/callback_escape.go"
	got, err := Analyze([]Source{{Package: "sample", Filename: path, Content: []byte(source)}}, nil, []Target{
		{Package: "sample", Type: "Output", Field: "Code", Namespace: "output", Registered: []string{"entry"}},
	})
	want := fmt.Sprintf(`%s:%d: output: unregistered code "after_escape"`, path, sourceLine(source, `code="after_escape"`))
	if err != nil || !reflect.DeepEqual(got.Codes["output"], []string{"after_escape", "entry"}) || !reflect.DeepEqual(diagnosticStrings(got), []string{want}) {
		t.Fatalf("got %v (%v), want entry and after_escape with %s", got, err, want)
	}
}

func TestDeferredCallKeepsArgumentCopyAndLiveCapture(t *testing.T) {
	const source = `package sample
type Early struct{Code string}
type Live struct{Code string}
type Copy struct{Code string}
var live Live
var copied Copy
func emit() Early {
 code:="entry"
 defer func(arg string){
  live=Live{Code:code}
  copied=Copy{Code:arg}
  code="deferred_write"
 }(code)
 code="after_schedule"
 return Early{Code:code}
}`
	dir := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(dir, "go.mod"), "module deferredcapture\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(dir, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), `package sample
import "testing"
func TestRuntime(t *testing.T){
 if got:=emit().Code;got!="after_schedule" || live.Code!="after_schedule" || copied.Code!="entry" {t.Fatal(got,live,copied)}
}`)
	pendingWriteRuntime(t, dir)
	got, err := Analyze([]Source{{Package: "sample", Filename: "moved/deferred_capture.go", Content: []byte(source)}}, nil, []Target{
		{Package: "sample", Type: "Early", Field: "Code", Namespace: "early", Registered: []string{"after_schedule"}},
		{Package: "sample", Type: "Live", Field: "Code", Namespace: "live", Registered: []string{"after_schedule", "entry"}},
		{Package: "sample", Type: "Copy", Field: "Code", Namespace: "copy", Registered: []string{"entry"}},
	})
	want := map[string][]string{"early": {"after_schedule"}, "live": {"after_schedule", "entry"}, "copy": {"entry"}}
	if err != nil || !reflect.DeepEqual(got.Codes, want) || len(got.Diagnostics) != 0 {
		t.Fatalf("got %v (%v), want %v and no diagnostics", got, err, want)
	}
}
