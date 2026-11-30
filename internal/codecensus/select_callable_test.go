package codecensus

import (
	"fmt"
	"path/filepath"
	"reflect"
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
  change = %[4]s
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
		t.Run(tc.name, func(t *testing.T) {
			input := fmt.Sprintf(source, tc.setup, tc.loop, tc.selection, tc.writer)
			dir := filepath.Join(root, tc.name)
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
			file := "moved/" + tc.name + ".go"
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
