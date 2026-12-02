package codecensus

import (
	"go/token"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestProjectedReceiverEffectComposition(t *testing.T) {
	const owner = `package a
type Scalar struct{ Code string }
type Second struct{ Code string }
type Isolated struct{ Code string }
var Text = "good"
var Another = "second"
var Other = "isolated"
var Apply = noop
func noop(int, string) {}
`
	const read = `
func snapshot() string {
 return (a.Scalar{Code:a.Text}).Code + "/" + (a.Second{Code:a.Another}).Code + "/" + (a.Isolated{Code:a.Other}).Code
}
`
	const witnesses = `
type API[T any] interface{ Apply(string); Extra(T) }
type setter struct{}
func (setter) Apply(s string) { a.Text = s }
func (setter) Extra(int) {}
type missing struct{}
func (missing) Apply(s string) { a.Other = s }
type wrong struct{}
func (wrong) Apply(s string) { a.Other = s }
func (wrong) Extra(string) {}
type pointerOnly[T any] struct{}
func (*pointerOnly[T]) Apply(s string) { a.Another = s }
func (*pointerOnly[T]) Extra(T) {}
func valueWitness[T any]() {
 type wrapper struct{ pointerOnly[T] }
 _ = wrapper{}
}
func Run() {
 setter{}.Apply("good")
 missing{}.Apply("isolated")
 wrong{}.Apply("isolated")
 (*pointerOnly[bool]).Apply(nil, "second")
 valueWitness[int]()
 RECEIVER
 apply := r.Apply
 apply(/*write*/"new")
}
`
	const cycle = `
type Action interface{ Apply(string); Extra(int) }
type wrap struct{ Action }
type link struct{ wrap }
type exit struct{}
func (exit) Apply(s string) { a.Text = s }
func (exit) Extra(int) {}
func unrelated(s string) { a.Other = s }
func Run() {
 exit{}.Apply("good")
 unrelated("isolated")
 r := wrap{link{wrap{exit{}}}}
 apply := r.Apply
 apply(/*write*/"cycle")
}
`
	const forwarded = `
type Action interface{ Apply(int, string); Extra(int) }
type wrap struct{ Action }
type setter struct{}
func (setter) Apply(_ int, s string) { a.Text = s }
func (setter) Extra(int) {}
type callback func(int, string)
func pass(f callback) callback { return f }
func pair() (int, string) { return 0, "new" }
func unrelated(_ int, s string) { a.Other = s }
func Run() {
 setter{}.Apply(0, "good")
 unrelated(0, "isolated")
 r := wrap{setter{}}
 saved := r.Apply
 capture := func() callback { return callback(saved) }
 a.Apply = pass(capture())
 a.Apply(/*write*/pair())
}
`
	const joined = `
type First interface{ Apply(string); Extra(int) }
type Second interface{ Apply(string); Extra(bool) }
type first struct{}
func (first) Apply(s string) { a.Text = s }
func (first) Extra(int) {}
type second struct{}
func (second) Apply(s string) { a.Another = s }
func (second) Extra(bool) {}
type wrong struct{}
func (wrong) Apply(s string) { a.Other = s }
func (wrong) Extra(string) {}
func Run(swap bool) {
 first{}.Apply("good")
 second{}.Apply("second")
 wrong{}.Apply("isolated")
 var x First = first{}
 var y Second = second{}
 apply := x.Apply
 if swap { apply = y.Apply }
 apply(/*write*/"joined")
}
`
	const lateOpaque = `
type Action interface{ Apply(string); Extra(int) }
type setter[T any] struct{}
func (setter[T]) Apply(s string) { a.Text = s }
func (setter[T]) Extra(T) {}
func opaque(s string) { a.Other = s }
func Run(swap bool) {
 setter[bool].Apply(setter[bool]{}, "good")
 opaque("isolated")
 var r Action = setter[int]{}
 apply := r.Apply
 if swap { apply = later() }
 apply(/*write*/"mixed")
}
type Builder interface{ Build() func(string) }
type maker struct{}
func (maker) Build() func(string) { return opaque }
// The uncertain result flows through later's already-connected summary only
// after the earlier graph consumer has seen the constrained selector.
func later() func(string) {
 var r Builder = maker{}
 return r.Build()
}
`
	const callableResult = `
type Builder interface{ Build() func(string); Extra(int) }
type maker struct{}
func (maker) Build() func(string) { return chosen }
func (maker) Extra(int) {}
func chosen(s string) { a.Other = s }
func Run() {
 maker{}.Build()("isolated")
 var r Builder = maker{}
 build := r.Build
 f := build()
 f(/*write*/"dynamic")
}
`
	const constraint = `
type Action interface{ Apply(string); Extra(int) }
type inner struct{}
func (inner) Apply(s string) { a.Text = s }
func (inner) Extra(int) {}
type outer struct{ inner }
func relay[R Action](r R) {
 apply := r.Apply
 apply(/*write*/"bound")
}
func Run() {
 inner{}.Apply("good")
 relay(outer{})
}
`
	targets := []Target{
		{Package: "sample/a", Type: "Scalar", Field: "Code", Namespace: "scalar", Registered: []string{"good"}},
		{Package: "sample/a", Type: "Second", Field: "Code", Namespace: "second", Registered: []string{"second"}},
		{Package: "sample/a", Type: "Isolated", Field: "Code", Namespace: "isolated", Registered: []string{"isolated"}},
	}
	for _, tc := range []struct {
		name, source string
		namespaces   []string
	}{
		{"only_full_set_value_compatible", strings.Replace(witnesses, "RECEIVER", "var r API[int] = setter{}", 1), []string{"scalar"}},
		{"witnessed_pointer", strings.Replace(witnesses, "RECEIVER", "var r API[int] = (*pointerOnly[int])(nil)", 1), []string{"scalar", "second"}},
		{"witnessed_promoted_pointer", strings.Replace(witnesses, "RECEIVER", "type promoted struct{ *pointerOnly[int] }; var r API[int] = promoted{}", 1), []string{"scalar", "second"}},
		{"closed_without_witness", strings.Replace(witnesses, "RECEIVER", "var r API[float64]; if r == nil { return }", 1), nil},
		{"cycle_with_concrete_exit", cycle, []string{"scalar"}},
		{"forwarded_saved_promotion_and_tuple", forwarded, []string{"scalar"}},
		{"join_of_same_bound_shape_with_different_constraints", joined, []string{"scalar", "second"}},
		{"late_opaque_branch", lateOpaque, []string{"isolated", "scalar"}},
		{"dynamic_return_does_not_become_exact", callableResult, []string{"isolated"}},
		{"projected_concrete_constraint_receiver", constraint, []string{"scalar"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			consumer := "package b\nimport \"sample/a\"\n" + tc.source + read
			sources := []Source{
				{Package: "sample/a", Filename: "a/a.go", Content: []byte(owner)},
				{Package: "sample/b", Filename: "b/b.go", Content: []byte(consumer)},
			}
			want := Result{Codes: map[string][]string{"scalar": {"good"}, "second": {"second"}, "isolated": {"isolated"}}}
			const marker = "/*write*/"
			offset := strings.Index(consumer, marker)
			if offset < 0 {
				t.Fatal("fixture is missing its operative operand marker")
			}
			offset += len(marker)
			pos := token.Position{
				Filename: "b/b.go", Offset: offset,
				Line: strings.Count(consumer[:offset], "\n") + 1, Column: offset - strings.LastIndexByte(consumer[:offset], '\n'),
			}
			for _, ns := range tc.namespaces {
				want.Diagnostics = append(want.Diagnostics, Diagnostic{Position: pos, Namespace: ns, Message: qualifiedUnknown})
			}
			for _, order := range []string{"owner first", "consumer first"} {
				got, err := Analyze(sources, nil, targets)
				if err != nil {
					t.Fatalf("%s: %v", order, err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s: got %#v, want %#v", order, got, want)
				}
				slices.Reverse(sources)
			}
		})
	}
}
