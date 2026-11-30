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
