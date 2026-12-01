package codecensus

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSelectOperandTimingAgainstRuntime(t *testing.T) {
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selecttiming\n\ngo 1.25\n")
	targets := []Target{
		{Package: "sample", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"first", "second"}},
		{Package: "sample", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"notice_only"}},
	}
	const header = `package sample
type Error struct{ Code string }
type Notice struct{ Code string }
func notice() Notice { return Notice{Code: "notice_only"} }
func compute() string { return "select_unregistered" }
func emit() Error {
 c := "first"
 ready := make(chan int, 1)
`
	const operand = `func() %s {
  c = %s
  return %s
 }()`
	const body = `select {
 case ready <- 1:
  return Error{Code: c}
 case %s:
 }
 panic("unreachable")
}
`
	for _, tc := range []struct {
		name, expression, actual, diagnostic string
		codes                                []string
	}{
		{"registered", `"second"`, "second", "", []string{"first", "second"}},
		{"unregistered", `"select_unregistered"`, "select_unregistered", `unregistered code "select_unregistered"`, []string{"first", "select_unregistered"}},
		{"computed", `compute()`, "select_unregistered", "cannot prove code expression; use a constant or a supported assignment flow", []string{"first"}},
	} {
		for _, layout := range []string{"inline", "moved", "hoisted", "send_channel", "send_value", "receive_assignment"} {
			t.Run(tc.name+"/"+layout, func(t *testing.T) {
				channel := fmt.Sprintf(operand, "chan int", tc.expression, "nil")
				source := header + fmt.Sprintf(body, "<-"+channel)
				filename, local := "select.go", "c"
				switch layout {
				case "hoisted":
					source = header + " disabled := " + channel + "\n" + fmt.Sprintf(body, "<-disabled")
				case "moved":
					source = "// Relocated select fixture.\n\n" + renameAssignmentLocal(source)
					filename, local = "relocated/emit.go", "candidate"
				case "send_channel":
					source = header + fmt.Sprintf(body, channel+" <- 1")
				case "send_value":
					source = header + " var disabled chan int\n" + fmt.Sprintf(body, "disabled <- "+fmt.Sprintf(operand, "int", tc.expression, "1"))
				case "receive_assignment":
					source = header + fmt.Sprintf(body, "_, _ = (<-"+channel+")")
				}
				dir := filepath.Join(root, tc.name, layout)
				writeAssignmentFixture(t, filepath.Join(dir, "source.go"), source)
				writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), fmt.Sprintf(`package sample
import "testing"
func TestRuntime(t *testing.T) {
 if got := emit().Code; got != %q { t.Fatalf("runtime code = %%q", got) }
}
`, tc.actual))
				result, err := Analyze([]Source{{Package: "sample", Filename: filename, Content: []byte(source)}}, nil, targets)
				if err != nil {
					t.Fatal(err)
				}
				wantCodes := map[string][]string{"refusal": tc.codes, "notice": {"notice_only"}}
				if !reflect.DeepEqual(result.Codes, wantCodes) {
					t.Errorf("codes = %v, want %v", result.Codes, wantCodes)
				}
				var want []string
				if tc.diagnostic != "" {
					offset := strings.Index(source, local+" = "+tc.expression)
					if offset < 0 {
						t.Fatal("missing operand assignment in fixture")
					}
					want = []string{fmt.Sprintf("%s:%d: refusal: %s", filename, 1+strings.Count(source[:offset], "\n"), tc.diagnostic)}
				}
				var diagnostics []string
				for _, d := range result.Diagnostics {
					diagnostics = append(diagnostics, d.String())
				}
				if !reflect.DeepEqual(diagnostics, want) {
					t.Errorf("diagnostics = %v, want %v", diagnostics, want)
				}
			})
		}
	}
	cmd := exec.Command("go", "test", "-count=1", "./...")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("same-source runtime: %v\n%s", err, out)
	}
}

func TestSelectReceiveDestinationAgainstRuntime(t *testing.T) {
	// The send and receive cases are each exercised with no competing ready
	// channel. The trace detects early destinations, operand replays, and order.
	const source = `package sample
type Error struct{ Code string }
type Notice struct{ Code string }
var trace string
func sendChannel(ch chan int) chan int { trace += "channel "; return ch }
func sendValue() int { trace += "value "; return 1 }
func recvChannel(ch chan string) chan string { trace += "receive "; return ch }
func destination(n Notice, ch chan string) int {
 if len(ch) != 0 { panic("destination evaluated before communication") }
 trace += n.Code + " "
 return 0
}
func emit(receive bool) Error {
 c := "first"
 after := "stale"
 statuses := []bool{false}
 send := make(chan int, 1)
 recv := make(chan string, 1)
 if receive { recv <- "third"; send = nil }
 select {
 case sendChannel(send) <- sendValue():
  trace += "sent"
  _ = Error{Code: c}
  c = "sibling_only"
  after = "second"
 case c, statuses[destination(Notice{Code: c}, recv)] = (<-recvChannel(recv)):
  trace += "received"
  if c != "third" || !statuses[0] { panic("receive assignment lost") }
  after = "third"
 }
 return Error{Code: after}
}
func receiveCode(ch chan string) Error {
 select {
 case text, ok := (<-ch):
  if !ok { panic("channel closed") }
  return Error{Code: text}
 }
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectdest\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(root, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(root, "source_test.go"), `package sample
import "testing"
func TestRuntime(t *testing.T) {
 for _, tc := range []struct{ receive bool; code, trace string }{
  {false, "second", "channel value receive sent"},
  {true, "third", "channel value receive first received"},
 } {
  trace = ""
  if code := emit(tc.receive).Code; code != tc.code || trace != tc.trace {
   t.Fatalf("receive = %t: code = %q, trace = %q", tc.receive, code, trace)
  }
 }
 ch := make(chan string, 1)
 ch <- "from_channel"
 if got := receiveCode(ch).Code; got != "from_channel" { t.Fatalf("received %q", got) }
}
`)
	cmd := exec.Command("go", "test", "-count=1", ".")
	cmd.Dir = root
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("same-source runtime: %v\n%s", err, out)
	}
	result, err := Analyze([]Source{{Package: "sample", Filename: "select.go", Content: []byte(source)}}, nil, []Target{
		{Package: "sample", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"first", "second", "third"}},
		{Package: "sample", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"first"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	wantCodes := map[string][]string{"refusal": {"first", "second", "third"}, "notice": {"first"}}
	if !reflect.DeepEqual(result.Codes, wantCodes) {
		t.Errorf("codes = %v, want %v", result.Codes, wantCodes)
	}
	line := 1 + strings.Count(source[:strings.Index(source, "case text, ok")], "\n")
	want := fmt.Sprintf("select.go:%d: refusal: cannot prove code expression; use a constant or a supported assignment flow", line)
	if len(result.Diagnostics) != 1 || result.Diagnostics[0].String() != want {
		t.Errorf("diagnostics = %v, want %s", result.Diagnostics, want)
	}
}

func TestSelectCaseIsolationAgainstRuntime(t *testing.T) {
	const header = `package sample
type Error struct{ Code string }
type Notice struct{ Code string }
type Joined struct{ Code string }
type Operand struct{ Code string }
type Observe func() int
var observed Operand
func observe(value Operand) int { observed = value; return 0 }
func emit(selected bool) (Error, Notice, Joined) {
 code := "first"
 %[1]s
 dst := []int{0}
 send := make(chan int, 1)
 var recv chan int
 if selected { recv = make(chan int, 1); recv <- 1; send = nil }
 var refusal Error
 var notice Notice
 select {
%[2]s%[3]s }
 return refusal, notice, Joined{Code: code}
}
func jump(takeJump bool) Error {
 var disabled chan int
 select {
%[4]s%[5]s }
 return Error{Code: "ordinary"}
}
func branchReturn(selected bool) Error {
 code := "before"
 ready := make(chan int, 1)
 if !selected { ready = nil }
 select {
 case ready <- 1:
  code = "never_forwarded"
  return Error{Code: "early"}
 default:
  code = "after"
 }
 return Error{Code: code}
}
func closureAfterSelect(selected bool) Error {
 code := "closure_entry"
 %[1]s
 ready := make(chan int, 1)
 if !selected { ready = nil }
 read := func() Error { return Error{Code: "idle_closure"} }
 select {
 case ready <- 1:
  read = func() Error { return Error{Code: code} }
 default:
 }
 code = "after_capture"
 return read()
}
`
	const receive = ` case dst[func() int { code = "only_on_receive"; return 0 }()] = <-recv:
  if dst[0] != 1 { panic("receive assignment lost") }
  refusal, notice = Error{Code: "received"}, Notice{Code: code}
`
	const send = ` case send <- %s:
  refusal, notice = Error{Code: code}, Notice{Code: "idle"}
`
	const jump = ` default:
  if takeJump { goto Emit }
  break
 Emit:
  return Error{Code: "labeled_unregistered"}
`
	const disabled = ` case <-disabled:
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectisolation\n\ngo 1.25\n")
	direct := fmt.Sprintf(send, `observe(Operand{Code: code})`)
	immediate := fmt.Sprintf(send, `func() int { return observe(Operand{Code: code}) }()`)
	converted := fmt.Sprintf(send, `Observe(func() int { return observe(Operand{Code: code}) })()`)
	const existing = `_ = func() string { return code }`
	const ifJoin = `if selected { func() { _ = code }() }`
	const selectJoin = `{
  var prior chan int
  if selected { prior = make(chan int, 1) }
  select {
  case prior <- 1:
   func() { _ = code }()
  default:
  }
 }`
	for _, tc := range []struct{ name, send, setup string }{
		{"new_capture/direct", direct, ""},
		{"new_capture/immediate", immediate, ""},
		{"existing_capture/direct", direct, existing},
		{"existing_capture/immediate", immediate, existing},
		{"if_join/direct", direct, ifJoin},
		{"select_join/direct", direct, selectJoin},
		{"converted/immediate", converted, ""},
	} {
		for _, order := range []struct{ name, first, second, jumpFirst, jumpSecond string }{
			{"receive_first", receive, tc.send, jump, disabled},
			{"send_first", tc.send, receive, disabled, jump},
		} {
			t.Run(tc.name+"/"+order.name, func(t *testing.T) {
				source := fmt.Sprintf(header, tc.setup, order.first, order.second, order.jumpFirst, order.jumpSecond)
				dir := filepath.Join(root, tc.name, order.name)
				writeAssignmentFixture(t, filepath.Join(dir, "source.go"), source)
				writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), `package sample
import "testing"
func TestRuntime(t *testing.T) {
 for _, tc := range []struct{ selected bool; refusal, notice, joined, jumped, returned, captured string }{
  {false, "first", "idle", "first", "ordinary", "after", "idle_closure"},
  {true, "received", "only_on_receive", "only_on_receive", "labeled_unregistered", "early", "after_capture"},
 } {
  refusal, notice, joined := emit(tc.selected)
  if refusal.Code != tc.refusal || notice.Code != tc.notice || joined.Code != tc.joined || observed.Code != "first" || jump(tc.selected).Code != tc.jumped {
   t.Fatalf("selected = %t: operand = %q, refusal = %q, notice = %q, joined = %q, jump = %q", tc.selected, observed.Code, refusal.Code, notice.Code, joined.Code, jump(tc.selected).Code)
  }
  if got := branchReturn(tc.selected).Code; got != tc.returned { t.Fatalf("selected = %t: branchReturn = %q", tc.selected, got) }
  if got := closureAfterSelect(tc.selected).Code; got != tc.captured { t.Fatalf("selected = %t: closureAfterSelect = %q", tc.selected, got) }
 }
}
`)
				const filename = "nested/select.go"
				result, err := Analyze([]Source{{Package: "sample", Filename: filename, Content: []byte(source)}}, nil, []Target{
					{Package: "sample", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"after", "after_capture", "closure_entry", "early", "first", "idle_closure", "ordinary", "received"}},
					{Package: "sample", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"first", "idle", "only_on_receive"}},
					{Package: "sample", Type: "Joined", Field: "Code", Namespace: "joined", Registered: []string{"first", "only_on_receive"}},
					{Package: "sample", Type: "Operand", Field: "Code", Namespace: "operand", Registered: []string{"first"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				wantCodes := map[string][]string{
					"refusal": {"after", "after_capture", "closure_entry", "early", "first", "idle_closure", "labeled_unregistered", "ordinary", "received"},
					"notice":  {"first", "idle", "only_on_receive"}, // lexical captures conservatively retain entry values
					"joined":  {"first", "only_on_receive"},
					"operand": {"first"},
				}
				if !reflect.DeepEqual(result.Codes, wantCodes) {
					t.Errorf("codes = %v, want %v", result.Codes, wantCodes)
				}
				line := 1 + strings.Count(source[:strings.Index(source, `return Error{Code: "labeled_unregistered"}`)], "\n")
				want := fmt.Sprintf(`%s:%d: refusal: unregistered code "labeled_unregistered"`, filename, line)
				if len(result.Diagnostics) != 1 || result.Diagnostics[0].String() != want {
					t.Errorf("diagnostics = %v, want %s", result.Diagnostics, want)
				}
			})
		}
	}
	pendingWriteRuntime(t, root)
}

func TestSelectOperandSweepAgainstRuntime(t *testing.T) {
	// The inner selects expose the value at each observation point. The early
	// namespace must not gain values from a second sweep, and the late one
	// must see the send RHS effect before the receive-channel effect.
	const source = `package sample
type Early struct{ Code string }
type Late struct{ Code string }
type Error struct{ Code string }
var early Early
var late Late
func emit() Error {
 code := "initial"
 ready := make(chan int, 1)
 select {
 case func() chan int {
  select { default: early = Early{Code: code} }
  return ready
 }() <- func() int { code = "send_value"; return 1 }():
  return Error{Code: code}
 case <-func() chan int {
  select { default: late = Late{Code: code} }
  code = "receive_channel"
  return nil
 }():
 }
 panic("unreachable")
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectsweep\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(root, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(root, "source_test.go"), `package sample
import "testing"
func TestRuntime(t *testing.T) {
 if got := emit().Code; early.Code != "initial" || late.Code != "send_value" || got != "receive_channel" {
  t.Fatalf("early = %q, late = %q, selected = %q", early.Code, late.Code, got)
 }
}
`)
	pendingWriteRuntime(t, root)
	result, err := Analyze([]Source{{Package: "sample", Filename: "sweep.go", Content: []byte(source)}}, nil, []Target{
		{Package: "sample", Type: "Early", Field: "Code", Namespace: "early", Registered: []string{"initial"}},
		{Package: "sample", Type: "Late", Field: "Code", Namespace: "late", Registered: []string{"initial", "send_value"}},
		{Package: "sample", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"initial", "receive_channel", "send_value"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"early": {"initial"}, "late": {"initial", "send_value"}, "refusal": {"initial", "receive_channel", "send_value"},
	}
	if !reflect.DeepEqual(result.Codes, want) || len(result.Diagnostics) != 0 {
		t.Errorf("codes = %v, want %v, diagnostics = %v", result.Codes, want, result.Diagnostics)
	}
}

func TestSelectLogicalOperandAgainstRuntime(t *testing.T) {
	const source = `package sample
type Error struct{ Code string }
type Notice struct{ Code string }
var trace string
func emit(flag bool) Error {
 code := "initial"
 writer := func() chan int { trace += "W"; code = "skipped_rebind_unregistered"; _ = Notice{Code: "writer_notice"}; return nil }
 replace := func() bool { trace += "X"; writer = func() chan int { _ = Notice{Code: "replacement_notice"}; return nil }; return true }
 %s
 var disabled chan bool
 select {
 case disabled <- %s:
 case <-writer():
 %s
 default: return Error{Code: code}
 }
 panic("unreachable")
}
`
	const left = `left := func() bool {
  trace += "L"
  writer = func() chan int { trace += "I"; _ = Notice{Code: "intermediate_notice"}; return nil }
  return true
 }`
	const later = `case <-func() chan int { trace += "T"; return nil }():`
	const bad = "skipped_rebind_unregistered"
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectlogical\n\ngo 1.25\n")
	for _, tc := range []struct {
		name, expr            string
		falseTrace, trueTrace string
	}{
		{"false_and", "false && replace()", "W", "W"},
		{"true_or", "true || replace()", "W", "W"},
		{"true_and", "true && replace()", "X", "X"},
		{"false_or", "false || replace()", "X", "X"},
		{"unknown_and", "flag && replace()", "W", "X"},
		{"unknown_or", "flag || replace()", "X", "W"},
		{"nested", "(!flag || (left() && false)) || replace()", "WT", "LXT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var decl, tail string
			if tc.name == "nested" {
				decl, tail = left, later
			}
			src := fmt.Sprintf(source, decl, tc.expr, tail)
			dir := filepath.Join(root, tc.name)
			writeAssignmentFixture(t, filepath.Join(dir, "source.go"), src)
			codeFor := func(trace string) string {
				if strings.Contains(trace, "W") {
					return bad
				}
				return "initial"
			}
			writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), fmt.Sprintf(`package sample
import "testing"
func TestRuntime(t *testing.T) {
 for _, tc := range []struct { flag bool; code, wantTrace string }{
  {false, %q, %q}, {true, %q, %q},
 } {
  trace = ""
  if got := emit(tc.flag).Code; got != tc.code || trace != tc.wantTrace {
   t.Errorf("emit(%%t) = %%q trace %%q, want %%q trace %%q", tc.flag, got, trace, tc.code, tc.wantTrace)
  }
 }
}
`, codeFor(tc.falseTrace), tc.falseTrace, codeFor(tc.trueTrace), tc.trueTrace))
			const filename = "logical.go"
			got, err := Analyze([]Source{{Package: "sample", Filename: filename, Content: []byte(src)}}, nil, []Target{
				{Package: "sample", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"initial"}},
				{Package: "sample", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"intermediate_notice", "replacement_notice", "writer_notice"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string][]string{"refusal": {"initial"}}
			paths := tc.falseTrace + tc.trueTrace
			if strings.Contains(paths, "X") {
				want["notice"] = append(want["notice"], "replacement_notice")
			}
			var diagnostics []string
			if strings.Contains(paths, "W") {
				want["refusal"] = append(want["refusal"], bad)
				want["notice"] = append(want["notice"], "writer_notice")
				line := 1 + strings.Count(src[:strings.Index(src, `code = "`+bad+`"`)], "\n")
				diagnostics = []string{fmt.Sprintf(`%s:%d: refusal: unregistered code %q`, filename, line, bad)}
			}
			var actualDiagnostics []string
			for _, d := range got.Diagnostics {
				actualDiagnostics = append(actualDiagnostics, d.String())
			}
			if !reflect.DeepEqual(got.Codes, want) || !reflect.DeepEqual(actualDiagnostics, diagnostics) {
				t.Errorf("codes = %v, want %v; diagnostics = %v, want %v", got.Codes, want, actualDiagnostics, diagnostics)
			}
		})
	}
	pendingWriteRuntime(t, root)
}

func TestSelectCallKeepsEarlierObservation(t *testing.T) {
	const source = `package sample
type Early struct{ Code string }
type Live struct{ Code string }
type Observe func() int
type Deferred func() Live
var early Early
var escaped func() Live
func observe(value Early) int { early = value; return 1 }
func emit() {
 code := "entry"
 ready := make(chan int, 1)
 select {
 case ready <- %s:
 case <-func() chan int {
  escaped = Deferred(func() Live { return Live{Code: code} })
  code = "later_operand"
  return nil
 }():
 }
 code = "after_select"
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectcallobservation\n\ngo 1.25\n")
	const runtime = `package sample
import "testing"
func TestRuntime(t *testing.T) {
 emit()
 if early.Code != "entry" || escaped().Code != "after_select" {
  t.Fatalf("early = %q, escaped = %q", early.Code, escaped().Code)
 }
}
`
	for _, tc := range []struct{ name, rhs string }{
		{"plain", `observe(Early{Code: code})`},
		{"converted", `(Observe((Observe(func() int { return observe(Early{Code: code}) }))))()`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fmt.Sprintf(source, tc.rhs)
			dir := filepath.Join(root, tc.name)
			writeAssignmentFixture(t, filepath.Join(dir, "source.go"), input)
			writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), runtime)
			result, err := Analyze([]Source{{Package: "sample", Filename: "moved/order.go", Content: []byte(input)}}, nil, []Target{
				{Package: "sample", Type: "Early", Field: "Code", Namespace: "early", Registered: []string{"entry"}},
				{Package: "sample", Type: "Live", Field: "Code", Namespace: "live", Registered: []string{"after_select", "entry", "later_operand"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string][]string{"early": {"entry"}, "live": {"after_select", "entry", "later_operand"}}
			if !reflect.DeepEqual(result.Codes, want) || len(result.Diagnostics) != 0 {
				t.Errorf("codes = %v, want %v, diagnostics = %v", result.Codes, want, result.Diagnostics)
			}
		})
	}
	pendingWriteRuntime(t, root)
}

func TestSelectCopiedValueAfterJoinAgainstRuntime(t *testing.T) {
	const source = `package sample
type Operand struct{ Code string }
type Body struct{ Code string }
type Live struct{ Code string }
var observed string
var escaped func() Live
func record(o Operand) int { observed = o.Code; return 1 }
func emit(flag bool) Body {
 code := "initial"
 if flag { escaped = func() Live { return Live{Code: code} } }
 saved := code
 select {
 %s
 %s
 }
 panic("unreachable")
}
`
	const send = `case make(chan int, 1) <- record(Operand{Code: saved}):
  return Body{Code: saved}`
	const receive = `case <-func() chan int {
  code = "later_operand"
  return nil
 }():`
	const runtime = `package sample
import "testing"
func TestRuntime(t *testing.T) {
 for _, flag := range []bool{false, true} {
  if out := emit(flag).Code; out != "initial" || observed != "initial" {
   t.Fatalf("flag=%t, sent=%q, body=%q", flag, observed, out)
  }
 }
 if got := escaped().Code; got != "later_operand" { t.Fatal(got) }
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectcopy\n\ngo 1.25\n")
	for _, tc := range []struct{ name, first, second string }{
		{"send_first", send, receive},
		{"receive_first", receive, send},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fmt.Sprintf(source, tc.first, tc.second)
			dir := filepath.Join(root, tc.name)
			writeAssignmentFixture(t, filepath.Join(dir, "source.go"), input)
			writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), runtime)
			result, err := Analyze([]Source{{Package: "sample", Filename: "moved/copy.go", Content: []byte(input)}}, nil, []Target{
				{Package: "sample", Type: "Operand", Field: "Code", Namespace: "operand", Registered: []string{"initial"}},
				{Package: "sample", Type: "Body", Field: "Code", Namespace: "body", Registered: []string{"initial"}},
				{Package: "sample", Type: "Live", Field: "Code", Namespace: "live", Registered: []string{"initial", "later_operand"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string][]string{"operand": {"initial"}, "body": {"initial"}, "live": {"initial", "later_operand"}}
			if !reflect.DeepEqual(result.Codes, want) || len(result.Diagnostics) != 0 {
				t.Errorf("codes = %v, want %v, diagnostics = %v", result.Codes, want, result.Diagnostics)
			}
		})
	}
	pendingWriteRuntime(t, root)
}

func TestSelectCapturedLoopValuesAgainstRuntime(t *testing.T) {
	const source = `package sample
type Operand struct{ Code string }
type Body struct{ Code string }
type Live struct{ Code string }
type Convert func() int
var sent, selected []string
var escaped func() Live
func record(o Operand) int { sent = append(sent, o.Code); return 1 }
func emit() {
 code := "initial"
 escaped = func() Live { return Live{Code: code} }
 for i := 0; i < 2; i++ {
  %[1]s
  select {
  case make(chan int, 1) <- (Convert(func() int { return record(Operand{Code: %[2]s}) }))():
   body := Body{Code: %[2]s}
   selected = append(selected, body.Code)
  }
  code = "loop_next"
 }
 code = "after_loop"
}
`
	const runtime = `package sample
import ("slices"; "testing")
func TestRuntime(t *testing.T) {
 emit()
 want := []string{"initial", "loop_next"}
 if !slices.Equal(sent, want) || !slices.Equal(selected, want) || escaped().Code != "after_loop" {
  t.Fatalf("sent=%v, selected=%v, live=%q", sent, selected, escaped().Code)
 }
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectloop\n\ngo 1.25\n")
	for _, tc := range []struct{ name, setup, value string }{
		{"direct", "", "code"},
		{"copy", "saved := code", "saved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := fmt.Sprintf(source, tc.setup, tc.value)
			dir := filepath.Join(root, tc.name)
			writeAssignmentFixture(t, filepath.Join(dir, "source.go"), input)
			writeAssignmentFixture(t, filepath.Join(dir, "source_test.go"), runtime)
			const file = "moved/loop.go"
			result, err := Analyze([]Source{{Package: "sample", Filename: file, Content: []byte(input)}}, nil, []Target{
				{Package: "sample", Type: "Operand", Field: "Code", Namespace: "operand", Registered: []string{"initial"}},
				{Package: "sample", Type: "Body", Field: "Code", Namespace: "body", Registered: []string{"initial"}},
				{Package: "sample", Type: "Live", Field: "Code", Namespace: "live", Registered: []string{"initial", "loop_next", "after_loop"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			want := map[string][]string{"operand": {"initial", "loop_next"}, "body": {"initial", "loop_next"}, "live": {"after_loop", "initial", "loop_next"}}
			if !reflect.DeepEqual(result.Codes, want) {
				t.Errorf("codes = %v, want %v", result.Codes, want)
			}
			line := sourceLine(input, `code = "loop_next"`)
			wantDiagnostics := []string{
				fmt.Sprintf(`%s:%d: body: unregistered code "loop_next"`, file, line),
				fmt.Sprintf(`%s:%d: operand: unregistered code "loop_next"`, file, line),
			}
			if got := diagnosticStrings(result); !reflect.DeepEqual(got, wantDiagnostics) {
				t.Errorf("diagnostics = %v, want %v", got, wantDiagnostics)
			}
		})
	}
	pendingWriteRuntime(t, root)
}

func TestSelectConvertedCallArgumentsAgainstRuntime(t *testing.T) {
	const source = `package sample
type Argument struct{ Code string }
type Body struct{ Code string }
type After struct{ Code string }
type Convert func(Argument, int) int
var argument, body, after string
func emit() {
 code := "initial"
 ready := make(chan int, 1)
 select {
 case ready <- (Convert(func(arg Argument, _ int) int {
  var disabled chan int
  select {
  case <-disabled:
  default:
   value := Body{Code: code}
   body = value.Code
  }
  argument = arg.Code
  code = "body_write"
  return 1
 }))(Argument{Code: code}, func() int { code = "arg_write"; return 0 }()):
 case <-func() chan int {
  value := After{Code: code}
  after = value.Code
  return nil
 }():
 }
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectargs\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(root, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(root, "source_test.go"), `package sample
import "testing"
func TestRuntime(t *testing.T) {
 emit()
 if (argument != "initial" && argument != "arg_write") || body != "arg_write" || after != "body_write" {
  t.Fatalf("argument=%q, body=%q, after=%q", argument, body, after)
 }
}
`)
	const file = "select_args.go"
	result, err := Analyze([]Source{{Package: "sample", Filename: file, Content: []byte(source)}}, nil, []Target{
		{Package: "sample", Type: "Argument", Field: "Code", Namespace: "argument", Registered: []string{"initial", "arg_write"}},
		{Package: "sample", Type: "Body", Field: "Code", Namespace: "body", Registered: []string{"initial"}},
		{Package: "sample", Type: "After", Field: "Code", Namespace: "after", Registered: []string{"initial", "arg_write", "body_write"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"argument": {"arg_write", "initial"},
		"body":     {"arg_write", "initial"},
		"after":    {"arg_write", "body_write", "initial"},
	}
	if !reflect.DeepEqual(result.Codes, want) {
		t.Errorf("codes = %v, want %v", result.Codes, want)
	}
	line := sourceLine(source, `code = "arg_write"`)
	wantDiagnostics := []string{fmt.Sprintf(`%s:%d: body: unregistered code "arg_write"`, file, line)}
	if got := diagnosticStrings(result); !reflect.DeepEqual(got, wantDiagnostics) {
		t.Errorf("diagnostics = %v, want %v", got, wantDiagnostics)
	}
	pendingWriteRuntime(t, root)
}

func TestSelectLiveReadersFollowCaseExits(t *testing.T) {
	const source = `package sample
type Before struct{ Code string }
type Kept struct{ Code string }
type Dropped struct{ Code string }
type After struct{ Code string }
type Post struct{ Code string }
var before func() Before
var kept func() Kept
var dropped func() Dropped
var post Post
func emit(pick int) After {
 code := "entry"
 before = func() Before { return Before{Code: code} }
 var a, b chan int
 if pick == 1 { a = make(chan int, 1) }
 if pick == 2 { b = make(chan int, 1) }
 select {
 case a <- 1:
  kept = func() Kept { return Kept{Code: code} }
  break
 case b <- 1:
  dropped = func() Dropped { return Dropped{Code: code} }
  {
   code = "return_only"
   return After{Code: "returned"}
  }
 default:
  code = "sibling"
 }
 out := After{Code: code}
 code = "after"
 return out
}
func loop() {
 code := "entry"
 for i := 0; i < 1; func() { post = Post{Code: code}; i++ }() {
  select {
  default:
   code = "continue_only"
   continue
  }
  code = "unreachable"
 }
}
`
	root := t.TempDir()
	writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module selectexits\n\ngo 1.25\n")
	writeAssignmentFixture(t, filepath.Join(root, "source.go"), source)
	writeAssignmentFixture(t, filepath.Join(root, "source_test.go"), `package sample
import "testing"
func TestRuntime(t *testing.T) {
 if got := emit(0).Code; got != "sibling" || before().Code != "after" { t.Fatal(got, before()) }
 if got := emit(1).Code; got != "entry" || kept().Code != "after" { t.Fatal(got, kept()) }
 if got := emit(2).Code; got != "returned" || dropped().Code != "return_only" || before().Code != "return_only" {
  t.Fatal(got, dropped(), before())
 }
 loop()
 if post.Code != "continue_only" { t.Fatal(post) }
}
`)
	targets := []Target{
		{Package: "sample", Type: "Before", Field: "Code", Namespace: "before", Registered: []string{"after", "entry", "return_only", "sibling"}},
		{Package: "sample", Type: "Kept", Field: "Code", Namespace: "kept", Registered: []string{"after", "entry"}},
		{Package: "sample", Type: "Dropped", Field: "Code", Namespace: "dropped", Registered: []string{"entry", "return_only"}},
		{Package: "sample", Type: "After", Field: "Code", Namespace: "after", Registered: []string{"entry", "returned", "sibling"}},
		{Package: "sample", Type: "Post", Field: "Code", Namespace: "post", Registered: []string{"continue_only"}},
	}
	result, err := Analyze([]Source{{Package: "sample", Filename: "select_exits.go", Content: []byte(source)}}, nil, targets)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]string{
		"before":  {"after", "entry", "return_only", "sibling"},
		"kept":    {"after", "entry"},
		"dropped": {"entry", "return_only"},
		"after":   {"entry", "returned", "sibling"},
		"post":    {"continue_only"},
	}
	if !reflect.DeepEqual(result.Codes, want) || len(result.Diagnostics) != 0 {
		t.Errorf("codes = %v, want %v, diagnostics = %v", result.Codes, want, result.Diagnostics)
	}
	pendingWriteRuntime(t, root)
}
