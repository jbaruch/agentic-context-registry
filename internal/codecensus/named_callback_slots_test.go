package codecensus

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// The same named callback type reaches two physical result slots. Making only
// the last value opaque must not affect the first invocation or either finite set.
func TestNamedPhysicalCallbackSlotsAgainstRuntime(t *testing.T) {
	const owner = `package a
type Error struct{ Code string }
type Notice struct{ Code string }
var Left, Right string
func Refuse(s string) { Left=(Error{Code:s}).Code }
func Note(s string) { Right=(Notice{Code:s}).Code }
`
	const consumer = `package b
import "probe/a"
type callback func(string)
func pair[V ~func(string)](left,right V) (V,bool,V) { return left,true,right }
func opaque[P any](x P) P { return x }
func bridge[U ~func(string)](left,right U, useOpaque bool) (U,bool,U) {
 left,ok,right := pair(left,right)
 BRANCH
 return left,ok,right
}
func Run(useOpaque bool) (string,string) {
 a.Refuse("left_seed")
 a.Note("right_seed")
 left,_,right := bridge(callback(a.Refuse),callback(a.Note),useOpaque)
 left("left_bad")
 right("right_bad")
 return a.Left,a.Right
}
`
	const runtime = `package b
import "testing"
func TestRuntime(t *testing.T) {
 for _, opaque := range []bool{false,true} {
  if a,b := Run(opaque); a!="left_bad" || b!="right_bad" { t.Fatalf("Run(%t) = (%q,%q)",opaque,a,b) }
 }
}
`
	for _, tc := range []struct {
		name, branch string
		diagnostics  []string
	}{
		{"exact", "", []string{
			`b/b.go:15:7: refusal: unregistered code "left_bad"`,
			`b/b.go:16:8: notice: unregistered code "right_bad"`,
		}},
		{"mixed", "if useOpaque { right = opaque(right) }", []string{
			`b/b.go:15:7: refusal: unregistered code "left_bad"`,
			"b/b.go:16:8: notice: " + qualifiedUnknown,
			`b/b.go:16:8: notice: unregistered code "right_bad"`,
			"b/b.go:16:8: refusal: " + qualifiedUnknown,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := strings.Replace(consumer, "BRANCH", tc.branch, 1)
			dir := t.TempDir()
			writeAssignmentFixture(t, filepath.Join(dir, "go.mod"), "module probe\n\ngo 1.27\n")
			writeAssignmentFixture(t, filepath.Join(dir, "a/a.go"), owner)
			writeAssignmentFixture(t, filepath.Join(dir, "b/b.go"), b)
			writeAssignmentFixture(t, filepath.Join(dir, "b/runtime_test.go"), runtime)
			cmd := exec.Command("go", "test", "-race", "-count=1", "./b")
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("fixture runtime: %v\n%s", err, out)
			}
			sources := []Source{
				{Package: "probe/a", Filename: "a/a.go", Content: []byte(owner)},
				{Package: "probe/b", Filename: "b/b.go", Content: []byte(b)},
			}
			targets := []Target{
				{Package: "probe/a", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"left_seed"}},
				{Package: "probe/a", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"right_seed"}},
			}
			codes := map[string][]string{"refusal": {"left_bad", "left_seed"}, "notice": {"right_bad", "right_seed"}}
			for _, order := range []string{"owner first", "consumer first"} {
				got, err := Analyze(sources, nil, targets)
				if err != nil {
					t.Fatal(err)
				}
				var diagnostics []string
				for _, d := range got.Diagnostics {
					diagnostics = append(diagnostics, fmt.Sprintf("%s: %s: %s", d.Position, d.Namespace, d.Message))
				}
				if !reflect.DeepEqual(got.Codes, codes) || !slices.Equal(diagnostics, tc.diagnostics) {
					t.Errorf("%s: codes=%v diagnostics=%q, want codes=%v diagnostics=%q", order, got.Codes, diagnostics, codes, tc.diagnostics)
				}
				slices.Reverse(sources)
			}
		})
	}
}
