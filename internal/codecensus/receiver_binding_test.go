package codecensus

import (
	"fmt"
	"go/token"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestQualifiedReceiverBindingsAgainstRuntime(t *testing.T) {
	const owner = `package a
type Scalar struct{ Code string }
type Error struct{ Code string }
type Notice struct{ Code string }
type Isolated struct{ Code string }
var Text = "good"
var Default = Refuse
var Last string
var Other = "isolated"
func Refuse(s string) { Last = "refusal/" + (Error{Code: s}).Code }
func Note(s string) { Last = "notice/" + (Notice{Code: s}).Code }
`
	const forwarding = `package b
import "sample/a"
func Run() string {
 a.Refuse("good")
 a.Note("notice_only")
 (*setter[bool]).Apply(nil,false,"good",a.Refuse)
 CHANGE
 a.Default("good")
 return (a.Scalar{Code:a.Text}).Code+"/"+a.Last+"/"+(a.Isolated{Code:a.Other}).Code
}
type setter[T any] struct{}
func (*setter[T]) Apply(_ T,s string,f func(string)) { a.Text,a.Default=s,f }
`
	const outer = `package b
import "sample/a"
type setter[T any] struct{}
func (*setter[T]) Apply(_ T,s string,f func(string)) { a.Text,a.Default=s,f }
type Action[T any] interface{ Apply(T, string, func(string)) }
func hold[T any,R Action[T]]() Action[T] { var z R; return z }
func build[T any]() Action[T] { return hold[T,*setter[T]]() }

type concreteWrapper struct{ Action[int] }
func (concreteWrapper) Extra() {}
type Outer interface{ Action[int]; Extra() }
func outer() Outer { return concreteWrapper{build[int]()} }
func Run() string {
 a.Refuse("good")
 a.Note("notice_only")
 (*setter[int])(nil).Apply(0,"good",a.Refuse)
 CHANGE
 a.Default("good")
 return (a.Scalar{Code:a.Text}).Code+"/"+a.Last
}
`
	const boxing = `package b
import "sample/a"
type Scalar struct{ Code string }
type Writer[T any] struct{}
func (Writer[T]) Set(_ T, s string, f func(string)) { a.Text, a.Default = s, f }
type API[T any] interface{ Set(T, string, func(string)) }
func Run() string {
 a.Refuse("good")
 a.Note("notice_only")
 Writer[bool]{}.Set(false, "good", a.Refuse)
 CHANGE
 a.Default("good")
 return (Scalar{Code: a.Text}).Code + "/" + a.Last + "/" + (a.Isolated{Code: a.Other}).Code
}
`
	const extra = `package b
import "sample/a"
func Run() string {
 a.Refuse("good")
 a.Note("notice_only")
 (*setter[bool]).Apply(nil, "good", a.Refuse)
 mismatch{}.Apply("isolated", a.Refuse)
 missing{}.Apply("isolated", a.Refuse)
 (*pointerOnly[bool]).Apply(nil, "isolated", a.Refuse)
 witness[int]()
 CHANGE
 a.Default("good")
 return (a.Scalar{Code:a.Text}).Code+"/"+a.Last+"/"+(a.Isolated{Code:a.Other}).Code
}
type setter[T any] struct{}
func (*setter[T]) Apply(s string, f func(string)) { a.Text, a.Default = s, f }
func (*setter[T]) Extra(T) {}
type mismatch struct{}
func (mismatch) Apply(s string, _ func(string)) { a.Other = s }
func (mismatch) Extra(string) {}
type missing struct{}
func (missing) Apply(s string, _ func(string)) { a.Other = s }
type pointerOnly[T any] struct{}
func (*pointerOnly[T]) Apply(s string, _ func(string)) { a.Other = s }
func (*pointerOnly[T]) Extra(T) {}
func witness[T any]() {
 type wrapper struct{ pointerOnly[T] }
 _ = wrapper{}
}
`
	const action = `
type Action[T any] interface{ Apply(T, string, func(string)) }
`
	const typedNil = action + `
func hold[T any,R Action[T]]() Action[T] { var z R; return z }
func build[T any]() Action[T] { return hold[T,*setter[T]]() }
`
	const runtime = `package b
import "testing"
func TestRuntime(t *testing.T) {
 if got := Run(); got != "bad/notice/good/isolated" {
  t.Fatalf("Run() = %q, want bad/notice/good/isolated", got)
 }
}
`
	for _, tc := range []struct {
		name, consumer, call, definitions string
		exact                             bool
	}{
		{"outer_promoted_interface", outer, `outer().Apply(0,/*write*/"bad",a.Note)`, "", false},
		{"outer_embedded_field_control", outer, `concreteWrapper{build[int]()}.Action.Apply(0,/*write*/"bad",a.Note)`, "", false},
		{"saved_bound_interface", forwarding, `apply := build[int]().Apply; apply(0, /*write*/"bad", a.Note)`, typedNil, false},
		{"saved_method_expression_control", forwarding, `apply := Action[int].Apply; apply(build[int](), 0, /*write*/"bad", a.Note)`, typedNil, false},
		{"local_promoted_interface_extra", extra, `relay(0, "bad", a.Note)`, `
func relay[T any](_ T, s string, f func(string)) {
 type Local interface{ Apply(string, func(string)); Extra(T) }
 type wrapper struct{ Local }
 r := wrapper{(*setter[T])(nil)}
 r.Apply(/*write*/s, f)
}
`, false},
		{"local_embedded_field_extra_control", extra, `relay(0, "bad", a.Note)`, `
func relay[T any](_ T, s string, f func(string)) {
 type Local interface{ Apply(string, func(string)); Extra(T) }
 type wrapper struct{ Local }
 r := wrapper{(*setter[T])(nil)}
 r.Local.Apply(/*write*/s, f)
}
`, false},
		{"saved_bound_interface_extra", extra, `relay(0, "bad", a.Note)`, `
func relay[T any](_ T, s string, f func(string)) {
 type Local interface{ Apply(string, func(string)); Extra(T) }
 var r Local = (*setter[T])(nil)
 apply := r.Apply
 apply(/*write*/s, f)
}
`, false},
		{"saved_method_expression_extra_control", extra, `relay(0, "bad", a.Note)`, `
func relay[T any](_ T, s string, f func(string)) {
 type Local interface{ Apply(string, func(string)); Extra(T) }
 var r Local = (*setter[T])(nil)
 apply := Local.Apply
 apply(r, /*write*/s, f)
}
`, false},
		{"typed_nil_forwarding", forwarding, `Action[int].Apply(build[int](),0,/*write*/"bad",a.Note)`, typedNil, false},
		{"symbolic_argument_forwarding", forwarding, `Action.Apply(build[int](),0,/*write*/"bad",a.Note)`, `
type Action interface{Apply(int,string,func(string))}
func hold[R any]() Action { var z R; return any(z).(Action) }
func build[T any]() Action { return hold[*setter[T]]() }
`, false},
		{"pointer_from_type_argument", forwarding, `Action.Apply(build[setter[int]](),0,/*write*/"bad",a.Note)`, `
type Action interface{Apply(int,string,func(string))}
func build[R any]() Action { var z R; return any(&z).(Action) }
`, false},
		{"local_named_interface", forwarding, `relay(0, "bad", a.Note)`, `
func relay[T any](tag T, s string, f func(string)) {
 type Local interface{ Apply(T, string, func(string)) }
 Local.Apply((*setter[T])(nil), tag, /*write*/s, f)
}
`, false},
		{"local_alias_interface", forwarding, `relay(0, "bad", a.Note)`, `
func relay[T any](tag T, s string, f func(string)) {
 type Local = interface{ Apply(T, string, func(string)) }
 Local.Apply((*setter[T])(nil), tag, /*write*/s, f)
}
`, false},
		{"saved_local_method_expression", forwarding, `relay(0, "bad", a.Note)`, `
func relay[T any](tag T, s string, f func(string)) {
 type Local interface{ Apply(T, string, func(string)) }
 apply := Local.Apply
 apply((*setter[T])(nil), tag, /*write*/s, f)
}
`, false},
		{"local_named_extra_only", extra, `relay(0, "bad", a.Note)`, `
func relay[T any](_ T, s string, f func(string)) {
 type Local interface{ Apply(string, func(string)); Extra(T) }
 Local.Apply((*setter[T])(nil), /*write*/s, f)
}
`, false},
		{"local_alias_extra_only", extra, `relay(0, "bad", a.Note)`, `
func relay[T any](_ T, s string, f func(string)) {
 type Local = interface{ Apply(string, func(string)); Extra(T) }
 Local.Apply((*setter[T])(nil), /*write*/s, f)
}
`, false},
		{"local_promoted_pointer", forwarding, `Action[int].Apply(build[int](), 0, /*write*/"bad", a.Note)`, action + `
func build[T any]() Action[T] {
 type wrapper struct{ setter[T] }
 return &wrapper{}
}
`, false},
		{"local_promoted_value", forwarding, `Action[int].Apply(build[int](), 0, /*write*/"bad", a.Note)`, action + `
func build[T any]() Action[T] {
 type wrapper struct{ *setter[T]; next *wrapper }
 return wrapper{}
}
`, false},
		{"local_promoted_tuple", forwarding, `Action[int].Apply(/*write*/args(0))`, action + `
func args[T any](tag T) (Action[T], T, string, func(string)) {
 type wrapper struct{ setter[T] }
 return &wrapper{}, tag, "bad", a.Note
}
`, false},
		{"anonymous_promoted_pointer", forwarding, `Action[int].Apply(&struct{ setter[int] }{}, 0, /*write*/"bad", a.Note)`, action, false},
		{"anonymous_generic_promoted_pointer", forwarding, `Action[int].Apply(build[int](), 0, /*write*/"bad", a.Note)`, action + `
func build[T any]() Action[T] { return &struct{ setter[T] }{} }
`, false},
		{"bound_interface", forwarding, `build[int]().Apply(0, /*write*/"bad", a.Note)`, typedNil, false},
		{"bound_interface_tuple", forwarding, `build[int]().Apply(/*write*/args(0))`, typedNil + `
func args[T any](tag T) (T, string, func(string)) { return tag, "bad", a.Note }
`, false},
		{"bound_interface_extra_only", extra, `relay(0, "bad", a.Note)`, `
func relay[T any](_ T, s string, f func(string)) {
 type Local interface{ Apply(string, func(string)); Extra(T) }
 var r Local = (*setter[T])(nil)
 r.Apply(/*write*/s, f)
}
// No witnessed source receiver has Extra(float64). The selected signature
// is identical to relay's, so falling back to it would contaminate a target.
func unobserved(r interface{ Apply(string, func(string)); Extra(float64) }) {
 r.Apply("unrelated", a.Refuse)
}
`, false},
		{"interface_factory", boxing, `API[int].Set(factory[int](), 0, /*write*/"bad", a.Note)`, `
func factory[U any]() API[U] { return Writer[U]{} }
`, false},
		{"interface_first_tuple", boxing, `API[int].Set(/*write*/args(0))`, `
func args[U any](u U) (API[U], U, string, func(string)) {
 return Writer[U]{}, u, "bad", a.Note
}
`, false},
		{"promoted_method_factory", boxing, `API[int].Set((&wrapper[int, string]{}).build(), 0, /*write*/"bad", a.Note)`, `
type maker[A, U any] struct{}
type wrapper[L, R any] struct{ maker[R, L] }
func (*maker[Ignored, U]) build() API[U] { return Writer[U]{} }
`, false},
		{"concrete_factory", boxing, `factory[int]().Set(0, /*write*/"bad", a.Note)`, `
func factory[U any]() Writer[U] { return Writer[U]{} }
`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			consumer := strings.Replace(tc.consumer, "CHANGE", tc.call, 1) + tc.definitions
			writeOffset := strings.Index(consumer, "/*write*/")
			if writeOffset < 0 || strings.Count(consumer, "/*write*/") != 1 {
				t.Fatal("fixture must mark one write operand")
			}
			consumer = strings.Replace(consumer, "/*write*/", "", 1)
			root := t.TempDir()
			writeAssignmentFixture(t, filepath.Join(root, "go.mod"), "module sample\n\ngo 1.27\n")
			writeAssignmentFixture(t, filepath.Join(root, "a/a.go"), owner)
			writeAssignmentFixture(t, filepath.Join(root, "b/b.go"), consumer)
			runtimeTest := runtime
			if tc.consumer == outer {
				runtimeTest = strings.ReplaceAll(runtime, "/isolated", "")
			}
			writeAssignmentFixture(t, filepath.Join(root, "b/runtime_test.go"), runtimeTest)
			cmd := exec.Command("go", "test", "-count=1", "./b")
			cmd.Dir = root
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("runtime: %v\n%s", err, out)
			}

			sources := []Source{
				{Package: "sample/a", Filename: "a/a.go", Content: []byte(owner)},
				{Package: "sample/b", Filename: "b/b.go", Content: []byte(consumer)},
			}
			scalarPkg := "sample/a"
			if tc.consumer == boxing {
				scalarPkg = "sample/b"
			}
			targets := []Target{
				{Package: scalarPkg, Type: "Scalar", Field: "Code", Namespace: "scalar", Registered: []string{"good"}},
				{Package: "sample/a", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"good"}},
				{Package: "sample/a", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"notice_only"}},
				{Package: "sample/a", Type: "Isolated", Field: "Code", Namespace: "isolated", Registered: []string{"isolated"}},
			}
			diagnostic := func(offset int, namespace, message string) Diagnostic {
				before := consumer[:offset]
				return Diagnostic{
					Position: token.Position{
						Filename: "b/b.go", Offset: offset,
						Line: strings.Count(before, "\n") + 1, Column: offset - strings.LastIndexByte(before, '\n'),
					},
					Namespace: namespace, Message: message,
				}
			}
			callbackOffset := strings.Index(consumer, `a.Default("good")`) + len("a.Default(")
			codes := map[string][]string{"scalar": {"good"}, "refusal": {"good"}, "notice": {"notice_only"}, "isolated": {"isolated"}}
			diagnostics := []Diagnostic{
				diagnostic(writeOffset, "scalar", qualifiedUnknown),
				diagnostic(callbackOffset, "notice", qualifiedUnknown),
				diagnostic(callbackOffset, "refusal", qualifiedUnknown),
			}
			if tc.exact {
				codes["scalar"], codes["notice"] = []string{"bad", "good"}, []string{"good", "notice_only"}
				diagnostics = []Diagnostic{
					diagnostic(writeOffset, "scalar", `unregistered code "bad"`),
					diagnostic(callbackOffset, "notice", `unregistered code "good"`),
				}
			} else if writeOffset > callbackOffset {
				diagnostics[0], diagnostics[1], diagnostics[2] = diagnostics[1], diagnostics[2], diagnostics[0]
			}
			if tc.consumer == outer {
				targets = targets[:3]
				delete(codes, "isolated")
			}
			want := Result{Codes: codes, Diagnostics: diagnostics}
			for _, order := range []string{"owner first", "consumer first"} {
				got, err := Analyze(sources, nil, targets)
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("%s: got %#v, want %#v", order, got, want)
				}
				slices.Reverse(sources)
			}
		})
	}
}

func TestBoundInterfaceEffectDoesNotHideReturnedCallback(t *testing.T) {
	const source = `package p
type Notice struct{ Code string }
func note(s string) { _ = Notice{Code: s} }
type maker struct{}
func (maker) Build() func(string) { return note }
func run(r interface{ Build() func(string) }) {
 note("seed")
 r.Build()("unproved")
}
`
	src := Source{Package: "sample/p", Filename: "p.go", Content: []byte(source)}
	target := Target{Package: src.Package, Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"seed"}}
	got, err := Analyze([]Source{src}, nil, []Target{target})
	if err != nil {
		t.Fatal(err)
	}
	want := Result{
		Codes: map[string][]string{"notice": {"seed"}},
		Diagnostics: []Diagnostic{{
			Position:  token.Position{Filename: src.Filename, Offset: strings.Index(source, `"unproved"`), Line: 8, Column: 12},
			Namespace: "notice", Message: qualifiedUnknown,
		}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v, want %#v", got, want)
	}
}

// The same symbolic shape in two declarations must not share the unrelated
// effective method sets, including when a method expression is saved first.
func TestQualifiedReceiverBindingsKeepCallContextsSeparate(t *testing.T) {
	const owner = `package a
type Scalar struct{ Code string }
type Isolated struct{ Code string }
var Text, Other string
`
	const consumer = `package b
import "sample/a"
type API[T any] interface{ Set(T, string) }
type IntSetter struct{}
func (IntSetter) Set(_ int, s string) { a.Text = s }
type StringSetter struct{}
func (StringSetter) Set(_ string, s string) { a.Other = s }
func first[T any](r API[T], tag T) {
 set := API[T].Set
 set(r, tag, "int_operand")
}
func second[T any](r API[T], tag T) {
 set := API[T].Set
 set(r, tag, "string_operand")
}
func Run() {
 IntSetter{}.Set(0, "good")
 StringSetter{}.Set("", "isolated")
 first(IntSetter{}, 0)
 second(StringSetter{}, "")
 _, _ = a.Scalar{Code: a.Text}, a.Isolated{Code: a.Other}
}
`
	sources := []Source{
		{Package: "sample/a", Filename: "a/a.go", Content: []byte(owner)},
		{Package: "sample/b", Filename: "b/b.go", Content: []byte(consumer)},
	}
	targets := []Target{
		{Package: "sample/a", Type: "Scalar", Field: "Code", Namespace: "scalar", Registered: []string{"good"}, AllowEmpty: true},
		{Package: "sample/a", Type: "Isolated", Field: "Code", Namespace: "isolated", Registered: []string{"isolated"}, AllowEmpty: true},
	}
	codes := map[string][]string{"scalar": {"good"}, "isolated": {"isolated"}}
	diagnostics := []string{
		fmt.Sprintf("b/b.go:%d: scalar: %s", sourceLine(consumer, " set(r, tag, \"int_operand\")"), qualifiedUnknown),
		fmt.Sprintf("b/b.go:%d: isolated: %s", sourceLine(consumer, " set(r, tag, \"string_operand\")"), qualifiedUnknown),
	}
	for range 2 {
		got, err := Analyze(sources, nil, targets)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got.Codes, codes) || !reflect.DeepEqual(diagnosticStrings(got), diagnostics) {
			t.Errorf("codes=%v diagnostics=%v, want codes=%v diagnostics=%v", got.Codes, got.Diagnostics, codes, diagnostics)
		}
		slices.Reverse(sources)
	}
}
