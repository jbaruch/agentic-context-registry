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
