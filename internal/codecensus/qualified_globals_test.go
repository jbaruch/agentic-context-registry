package codecensus

import (
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

const qualifiedUnknown = "cannot prove code expression; use a constant or a supported assignment flow"

func TestQualifiedGlobalScalarReads(t *testing.T) {
	for _, tc := range []struct {
		name, owner, consumer string
		codes, diagnostics    []string
	}{
		{"initializer and body", "", "", []string{"first"}, nil},
		{"owner write", `func Set() { Default = "second" }`, "", []string{"first", "second"}, nil},
		{"importer write", "", `func set() { cfg.Default = "second" }`, []string{"first", "second"}, nil},
		{"shadowed import", "", `func set() {
 cfg := struct{ Default string }{Default: "shadow_only"}
 cfg.Default = "shadow_write"
 _ = Error{Code: cfg.Default}
}`, []string{"first", "shadow_only", "shadow_write"}, []string{
			`b/b.go:8: refusal: unregistered code "shadow_only"`,
			`b/b.go:9: refusal: unregistered code "shadow_write"`,
		}},
		{"unregistered write", "", `func set() { cfg.Default = "bad" }`, []string{"bad", "first"},
			[]string{`b/b.go:7: refusal: unregistered code "bad"`}},
		{"computed write", `func Compute() string { return "bad" }`, `func set() { cfg.Default = cfg.Compute() }`, []string{"first"},
			[]string{"b/b.go:7: refusal: " + qualifiedUnknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sources := []Source{
				{Package: "sample/a", Filename: "a/a.go", Content: []byte(`package a
var Default = "first"
` + tc.owner + "\n")},
				{Package: "sample/b", Filename: "b/b.go", Content: []byte(`package b
import cfg "sample/a"
type Error struct{ Code string }
type Notice struct{ Code string }
var _ = Error{Code: cfg.Default}
func emit() Error { return Error{Code: cfg.Default} }
` + tc.consumer + `
var _ = Notice{Code: "notice_only"}
`)},
			}
			for range 2 {
				got, err := Analyze(sources, nil, []Target{
					{Package: "sample/b", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"first", "second"}},
					{Package: "sample/b", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"notice_only"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got.Codes["refusal"], tc.codes) || !reflect.DeepEqual(diagnosticStrings(got), tc.diagnostics) {
					t.Errorf("codes=%v diagnostics=%v, want refusal=%v diagnostics=%v", got.Codes, got.Diagnostics, tc.codes, tc.diagnostics)
				}
				assertNoticeIsolated(t, got, []string{"notice_only"})
				slices.Reverse(sources)
			}
		})
	}
}

func TestQualifiedGlobalRebindsAgainstRuntime(t *testing.T) {
	const owner = `package a
type Error struct{ Code string }
type Notice struct{ Code string }
var Text = "first"
var Default = Refuse
var Last string
func Refuse(s string) { Last = "refusal/" + (Error{Code: s}).Code }
func Note(s string) { Last = "notice/" + (Notice{Code: s}).Code }
`
	root := t.TempDir()
	for _, tc := range []struct {
		name, seed, change string
		opaque             bool
	}{
		{"generic_direct", `set(0, "first", cfg.Refuse)`, `set[int](0, "bad", cfg.Note)`, false},
		{"generic_opaque", `set(false, "first", cfg.Refuse)`, `[]func(int, string, func(string)){set[int]}[0](0, "bad", cfg.Note)`, true},
		{"constrained_direct", `set(0, "first", cfg.Refuse)`, `through(setterFunc(set[int]))`, false},
		{"constrained_opaque", `set(false, "first", cfg.Refuse)`, `through(map[int]setterFunc{0: set[int]}[0])`, true},
		{"generic_callback_direct", `set("first", cfg.Refuse)`, `set[func(string)]("bad", cfg.Note)`, false},
		{"generic_callback_opaque", `set("first", cfg.Refuse)`, `[]func(string, func(string)){set[func(string)]}[0]("bad", cfg.Note)`, true},
		{"generic_callback_forwarded", `set("first", cfg.Refuse)`, `forward("bad", cfg.Note)`, true},
		{"qualified_generic_direct", `cfg.Set(0, "", "first", cfg.Refuse)`, `cfg.Set[int, string](0, "", "bad", cfg.Note)`, false},
		{"qualified_generic_opaque", `cfg.Set(false, 0, "first", cfg.Refuse)`, `[]func(int, string, string, func(string)){cfg.Set[int, string]}[0](0, "", "bad", cfg.Note)`, true},
		{"generic_bound_direct", `setter[func(string)]{}.Set("first", cfg.Refuse)`, `f := setter[func(string)]{}.Set; f("bad", cfg.Note)`, false},
		{"generic_pointer_forwarded", `setter[func(string)]{}.Set("first", cfg.Refuse)`, `forward("bad", cfg.Note)`, true},
		{"pointer_expression_direct", `setter{}.Set("first", cfg.Refuse)`, `(*setter).Set(&setter{}, "bad", cfg.Note)`, false},
		{"pointer_expression_opaque", `setter{}.Set("first", cfg.Refuse)`, `[]func(*setter, string, func(string)){(*setter).Set}[0](&setter{}, "bad", cfg.Note)`, true},
		{"interface_expression", `setter{}.Set("first", cfg.Refuse)`, `API.Set(setter{}, "bad", cfg.Note)`, true},
		{"interface_promoted_pointer", `(&setter[int]{}).Set("first", cfg.Refuse)`, `API.Set(&wrapper{}, "bad", cfg.Note)`, true},
		{"interface_generic_relay", `(&setter[int]{}).Set(0, "first", cfg.Refuse)`, `relay[int](&setter[int]{}, 0, "bad", cfg.Note)`, true},
		{"interface_tuple_operands", `setter[bool]{}.Set(false, "first", cfg.Refuse)`, `API.Set(operands(1))`, true},
		{"interface_type_argument", `setter[bool]{}.Set(false, "first", cfg.Refuse)`, `relay[int, setter[int]](0)`, true},
		{"interface_factory_type_argument", `(*setter[bool]).Set(nil, false, "first", cfg.Refuse)`, `relay(makeAPI[int, *setter[int]](), 0, "bad", cfg.Note)`, true},
		{"concrete_factory_type_argument", `(*setter[bool]).Set(nil, false, "first", cfg.Refuse)`, `makeReceiver[int, *setter[int]]().Set(0, "bad", cfg.Note)`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			consumer := `package b
import cfg "sample/a"
type Scalar struct{ Code string }
func Run() (string, string) {
 cfg.Refuse("first")
 cfg.Note("notice_only")
 ` + tc.seed + `
 ` + tc.change + `
 cfg.Default("first")
 return (Scalar{Code: cfg.Text}).Code, cfg.Last
}
`
			// Define only the local setter this case uses. An uncalled setter
			// contributes unrelated uncertainty to the global being tested.
			ownerSource := owner
			switch tc.name {
			case "generic_direct", "generic_opaque":
				consumer += "func set[T any](_ T, s string, f func(string)) { cfg.Text, cfg.Default = s, f }\n"
			case "constrained_direct", "constrained_opaque":
				consumer += `func set[T any](_ T, s string, f func(string)) { cfg.Text, cfg.Default = s, f }
type setterFunc func(int, string, func(string))
func through[F interface{ ~func(int, bool) | ~func(int, string, func(string)); setterFunc }](f F) {
 f(0, "bad", cfg.Note)
}
`
			case "generic_callback_direct", "generic_callback_opaque":
				consumer += "func set[T ~func(string)](s string, f T) { cfg.Text, cfg.Default = s, f }\n"
			case "generic_callback_forwarded":
				consumer += `func set[T ~func(string)](s string, f T) { cfg.Text, cfg.Default = s, f }
func forward[U ~func(string)](s string, f U) { []func(string, U){set[U]}[0](s, f) }
`
			case "qualified_generic_direct", "qualified_generic_opaque":
				ownerSource += "func Set[T, U any](_ T, _ U, s string, f func(string)) { Text, Default = s, f }\n"
			case "pointer_expression_direct", "pointer_expression_opaque", "interface_expression":
				consumer += "type setter struct{}\nfunc (setter) Set(s string, f func(string)) { cfg.Text, cfg.Default = s, f }\n"
				if tc.name == "interface_expression" {
					consumer += "type API interface{ Set(string, func(string)) }\n"
				}
			case "generic_bound_direct", "generic_pointer_forwarded":
				consumer += `type setter[T ~func(string)] struct{}
func (setter[T]) Set(s string, f T) { cfg.Text, cfg.Default = s, f }
`
				if tc.name == "generic_pointer_forwarded" {
					consumer += `
func invoke[U ~func(string)](set func(*setter[U], string, U), s string, f U) {
 set(
  &setter[U]{},
  s,
  f,
 )
}
func forward[T ~func(string)](s string, f T) {
 invoke([]func(*setter[T], string, T){(*setter[T]).Set}[0], s, f)
}
type Isolated struct{ Code string }
type other[T any] struct{}
func (other[T]) Set(s string, _ T) { _ = Isolated{Code: s} }
func wrongFixed[T ~func(string)](_ *setter[T], _ bool, s string) { _ = Isolated{Code: s} }
func wrongVariadic[T ~func(string)](_ *setter[T], s string, _ ...T) { _ = Isolated{Code: s} }
func wrongArity[T ~func(string)](_ *setter[T], s string, _ T, _ bool) { _ = Isolated{Code: s} }
func controls[T ~func(string)](f T) {
 _ = (*other[T]).Set
 other[T]{}.Set("isolated", f)
 wrongFixed[T](nil, false, "isolated")
 wrongVariadic[T](nil, "isolated", f)
 wrongArity[T](nil, "isolated", f, false)
}
`
				}
			case "interface_promoted_pointer":
				consumer += `type API interface{ Set(string, func(string)); Extra() }
type setter[T any] struct{}
func (*setter[T]) Set(s string, f func(string)) { cfg.Text, cfg.Default = s, f }
type wrapper struct{ setter[int] }
func (*wrapper) Extra() {}
type Isolated struct{ Code string }
type noExtra struct{}
func (noExtra) Set(s string, _ func(string)) { _ = Isolated{Code: s} }
func controls() { noExtra{}.Set("isolated", cfg.Refuse) }
`
			case "interface_generic_relay":
				consumer += `type API[U any] interface {
 Set(U, string, func(string))
 Extra(int)
}
type setter[T any] struct{}
func (*setter[T]) Set(_ T, s string, f func(string)) { cfg.Text, cfg.Default = s, f }
func (*setter[T]) Extra(int) {}
func relay[U any](r API[U], tag U, s string, f func(string)) {
 API[U].Set(
  r,
  tag,
  s,
  f,
 )
}
type Isolated struct{ Code string }
type other struct{}
func (other) Set(_ int, s string, _ func(string)) { _ = Isolated{Code: s} }
func (other) Extra(bool) {}
func controls() { other{}.Set(0, "isolated", cfg.Refuse) }
`
			case "interface_tuple_operands":
				consumer += `type API interface{ Set(int, string, func(string)) }
type setter[T any] struct{}
func (setter[T]) Set(_ T, s string, f func(string)) { cfg.Text, cfg.Default = s, f }
func operands[T any](tag T) (r setter[T], id T, s string, f func(string)) {
 id, s, f = tag, "bad", cfg.Note
 return
}
type Isolated struct{ Code string }
type other[T any] struct{}
func (other[T]) Set(_ T, s string, _ func(string)) { _ = Isolated{Code: s} }
func witness[T any]() {}
func forward[T any]() { witness[other[T]]() }
func controls() { other[string]{}.Set("", "isolated", cfg.Refuse); forward[string]() }
`
			case "interface_type_argument":
				consumer += `type API[U any] interface{ Set(U, string, func(string)); Extra(int) }
type setter[T any] struct{}
func (setter[T]) Set(_ T, s string, f func(string)) { cfg.Text, cfg.Default = s, f }
func (setter[T]) Extra(T) {}
func relay[U any, R API[U]](tag U) {
 var r R
 API[U].Set(r, tag, "bad", cfg.Note)
}
`
			case "interface_factory_type_argument", "concrete_factory_type_argument":
				consumer += `type API[U any] interface{ Set(U, string, func(string)); Extra(int) }
type setter[T any] struct{}
func (*setter[T]) Set(_ T, s string, f func(string)) { cfg.Text, cfg.Default = s, f }
func (*setter[T]) Extra(int) {}
`
				if tc.name == "interface_factory_type_argument" {
					consumer += `func makeAPI[U any, S API[U]]() API[U] { var zero S; return zero }
func relay[U any](r API[U], tag U, s string, f func(string)) {
 API[U].Set(r, tag, s, f)
}
type Isolated struct{ Code string }
type other[T any] struct{}
func (*other[T]) Set(_ T, s string, _ func(string)) { _ = Isolated{Code: s} }
func (other[T]) Extra(T) {}
func witness[T any]() {}
func controls() { (*other[bool]).Set(nil, false, "isolated", cfg.Refuse); witness[other[int]]() }
`
				} else {
					consumer += `func makeReceiver[U any, S API[U]]() S { var zero S; return zero }
`
				}
			}
			dir := filepath.Join(root, tc.name)
			writeAssignmentFixture(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.27\n")
			writeAssignmentFixture(t, filepath.Join(dir, "a/a.go"), ownerSource)
			writeAssignmentFixture(t, filepath.Join(dir, "b/b.go"), consumer)
			writeAssignmentFixture(t, filepath.Join(dir, "b/runtime_test.go"), `package b
import "testing"
func TestRuntime(t *testing.T) {
 scalar, callback := Run()
 if scalar != "bad" || callback != "notice/first" {
  t.Fatalf("scalar=%q callback=%q", scalar, callback)
 }
}
`)
			sources := []Source{
				{Package: "sample/a", Filename: "a/a.go", Content: []byte(ownerSource)},
				{Package: "sample/b", Filename: "b/b.go", Content: []byte(consumer)},
			}
			targets := []Target{
				{Package: "sample/b", Type: "Scalar", Field: "Code", Namespace: "scalar", Registered: []string{"first"}},
				{Package: "sample/a", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"first"}},
				{Package: "sample/a", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"notice_only"}},
			}
			codes := map[string][]string{"scalar": {"bad", "first"}, "refusal": {"first"}, "notice": {"first", "notice_only"}}
			switch tc.name {
			case "generic_pointer_forwarded", "interface_promoted_pointer", "interface_generic_relay", "interface_tuple_operands", "interface_factory_type_argument":
				targets = append(targets, Target{Package: "sample/b", Type: "Isolated", Field: "Code", Namespace: "isolated", Registered: []string{"isolated"}})
				codes["isolated"] = []string{"isolated"}
			}
			diagnostics := []string{`b/b.go:8: scalar: unregistered code "bad"`, `b/b.go:9: notice: unregistered code "first"`}
			if tc.name == "constrained_direct" {
				diagnostics = []string{diagnostics[1], `b/b.go:15: scalar: unregistered code "bad"`}
			}
			if tc.opaque {
				codes["scalar"], codes["notice"] = []string{"first"}, []string{"notice_only"}
				diagnostics = []string{"b/b.go:8: scalar: " + qualifiedUnknown, "b/b.go:9: notice: " + qualifiedUnknown, "b/b.go:9: refusal: " + qualifiedUnknown}
				switch tc.name {
				case "constrained_opaque":
					diagnostics = append(diagnostics[1:], "b/b.go:15: scalar: "+qualifiedUnknown)
				case "generic_callback_forwarded":
					diagnostics = append(diagnostics[1:], "b/b.go:13: scalar: "+qualifiedUnknown)
				case "generic_pointer_forwarded":
					diagnostics = append(diagnostics[1:], "b/b.go:18: scalar: "+qualifiedUnknown)
				case "interface_generic_relay":
					scalarArg := sourceLine(consumer, "  s,")
					diagnostics = append(diagnostics[1:], fmt.Sprintf("b/b.go:%d: scalar: %s", scalarArg, qualifiedUnknown))
				case "interface_type_argument", "interface_factory_type_argument":
					scalarArg := sourceLine(consumer, " API[U].Set(")
					diagnostics = append(diagnostics[1:], fmt.Sprintf("b/b.go:%d: scalar: %s", scalarArg, qualifiedUnknown))
				}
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
			cmd := exec.Command("go", "test", "-count=1", "./b")
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("runtime: %v\n%s", err, out)
			}
		})
	}
}

func TestQualifiedGlobalReadWithoutSource(t *testing.T) {
	// Provide type information through the fallback, not through Analyze's sources.
	external, err := parse([]Source{{Package: "sample/a", Filename: "a/a.go", Content: []byte(`package a
var Default = "first"
`)}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Analyze([]Source{{Package: "sample/b", Filename: "b/b.go", Content: []byte(`package b
import cfg "sample/a"
type Error struct{ Code string }
func set() { cfg.Default = "second" }
var _ = Error{Code: cfg.Default}
`)}}, external, []Target{
		{Package: "sample/b", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"first", "second"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"b/b.go:5: refusal: " + qualifiedUnknown}; len(got.Codes["refusal"]) != 0 || !reflect.DeepEqual(diagnosticStrings(got), want) {
		t.Errorf("codes=%v diagnostics=%v, want no codes and %v", got.Codes, got.Diagnostics, want)
	}
}

func TestQualifiedCallableResultCoverageAgainstRuntime(t *testing.T) {
	const owner = `package a
type Error struct{ Code string }
type Notice struct{ Code string }
type Sibling struct{ Code string }
var Default = Refuse
var Last, Other string
func Refuse(s string) { Last = "refusal/" + (Error{Code: s}).Code }
func Note(s string) { Last = "notice/" + (Notice{Code: s}).Code }
func Record(s string) bool { Other = (Sibling{Code: s}).Code; return true }
`
	for _, tc := range []struct {
		name, decl, bind string
		mixed            bool
	}{
		{"single", `func carry[T ~func(string)](f T) T { var chosen T; chosen = f; return chosen }`, `cfg.Default = carry[func(string)](cfg.Note)`, false},
		{"first", `func carry[T ~func(string)](f T) (T, bool) { return f, true }`, `cfg.Default, _ = carry[func(string)](cfg.Note)`, false},
		{"second", `func carry[T ~func(string)](f T) (bool, T) { return true, f }`, `_, cfg.Default = carry[func(string)](cfg.Note)`, false},
		{"mixed", `func carry[T any](f T) (func(string) bool, T) { return cfg.Record, f }
func known(f func(string)) (func(string) bool, func(string)) { return cfg.Record, f }`, `producer := known
 if useGeneric { producer = carry[func(string)] }
 sibling, chosen := producer(cfg.Note)
 sibling("sibling_only")
 cfg.Default = chosen`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			consumer := `package b
import cfg "sample/a"
func run(useGeneric bool) string {
 cfg.Refuse("first")
 cfg.Note("notice_only")
 cfg.Record("sibling_only")
 ` + tc.bind + `
 cfg.Default("first")
 return cfg.Last
}
` + tc.decl + "\n"
			dir := t.TempDir()
			writeAssignmentFixture(t, filepath.Join(dir, "go.mod"), "module sample\n\ngo 1.27\n")
			writeAssignmentFixture(t, filepath.Join(dir, "a/a.go"), owner)
			writeAssignmentFixture(t, filepath.Join(dir, "b/b.go"), consumer)
			writeAssignmentFixture(t, filepath.Join(dir, "b/runtime_test.go"), `package b
import (
 "testing"
 cfg "sample/a"
)
func TestRuntime(t *testing.T) {
 for _, generic := range []bool{true, false} {
  if got := run(generic); got != "notice/first" || cfg.Other != "sibling_only" {
   t.Fatalf("callback=%q sibling=%q", got, cfg.Other)
  }
 }
}
`)
			sources := []Source{
				{Package: "sample/a", Filename: "a/a.go", Content: []byte(owner)},
				{Package: "sample/b", Filename: "b/b.go", Content: []byte(consumer)},
			}
			pos := fmt.Sprintf("b/b.go:%d", sourceLine(consumer, `cfg.Default("first")`))
			codes := map[string][]string{"refusal": {"first"}, "notice": {"first", "notice_only"}, "sibling": {"sibling_only"}}
			diagnostics := []string{pos + `: notice: unregistered code "first"`}
			if tc.mixed {
				diagnostics = []string{pos + ": notice: " + qualifiedUnknown, diagnostics[0], pos + ": refusal: " + qualifiedUnknown}
			}
			for range 2 {
				got, err := Analyze(sources, nil, []Target{
					{Package: "sample/a", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"first"}},
					{Package: "sample/a", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"notice_only"}},
					{Package: "sample/a", Type: "Sibling", Field: "Code", Namespace: "sibling", Registered: []string{"sibling_only"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if !reflect.DeepEqual(got.Codes, codes) || !reflect.DeepEqual(diagnosticStrings(got), diagnostics) {
					t.Errorf("codes=%v diagnostics=%v, want codes=%v diagnostics=%v", got.Codes, got.Diagnostics, codes, diagnostics)
				}
				slices.Reverse(sources)
			}
			cmd := exec.Command("go", "test", "-count=1", "./b")
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("runtime: %v\n%s", err, out)
			}
		})
	}
}

func TestQualifiedGlobalCallableReads(t *testing.T) {
	const callDefault = "\nfunc readDefault() { cfg.Default(\"first\") }"
	for _, tc := range []struct {
		name, owner, consumer        string
		refusal, notice, diagnostics []string
	}{
		{"ordinary read", "", `func emit() { cfg.Default("second") }`, []string{"first", "second"}, []string{"notice_only"}, nil},
		{"importer initializer", "", "var choose = cfg.Default\nfunc emit() { choose(\"second\") }", []string{"first", "second"}, []string{"notice_only"}, nil},
		{"unregistered argument", "", `func emit() { cfg.Default("bad") }`, []string{"bad", "first"}, []string{"notice_only"},
			[]string{`b/b.go:4: refusal: unregistered code "bad"`}},
		{"direct and alias controls", `func Wrap(s string) { Default(s) }`, `func emit() { cfg.Refuse("second"); chosen := cfg.Refuse; chosen("second"); cfg.Wrap("second") }`,
			[]string{"first", "second"}, []string{"notice_only"}, nil},
		{"qualified rebind", "", "func emit() {\n cfg.Default = cfg.Note\n cfg.Default(\"second\")\n}", []string{"first", "second"}, []string{"notice_only", "second"},
			[]string{`b/b.go:6: notice: unregistered code "second"`}},
		{"separate result slots", "", `func pair() (func(string), bool, func(string)) { return cfg.Default, true, cfg.Note }
func emit() {
 refuse, _, note := pair()
 refuse("bad")
 note("notice_only")
}`, []string{"bad", "first"}, []string{"notice_only"}, []string{`b/b.go:7: refusal: unregistered code "bad"`}},
		{"indexed rebind", "", `func mutate() { cfg.Default = []func(string){cfg.Note}[0] }` + callDefault, []string{"first"}, []string{"notice_only"},
			[]string{"b/b.go:5: notice: " + qualifiedUnknown, "b/b.go:5: refusal: " + qualifiedUnknown}},
		{"qualified address escape", "", `func mutate() { p := &cfg.Default; *p = cfg.Note }` + callDefault, []string{"first"}, []string{"notice_only"},
			[]string{"b/b.go:5: notice: " + qualifiedUnknown, "b/b.go:5: refusal: " + qualifiedUnknown}},
		{"owner address escape", `func Mutate() { p := &Default; *p = Note }`, callDefault, []string{"first"}, []string{"notice_only"},
			[]string{"b/b.go:5: notice: " + qualifiedUnknown, "b/b.go:5: refusal: " + qualifiedUnknown}},
		{"escaped local forwarded to global", "", `func mutate() { f := cfg.Refuse; p := &f; *p = cfg.Note; cfg.Default = f }` + callDefault, []string{"first"}, []string{"notice_only"},
			[]string{"b/b.go:5: notice: " + qualifiedUnknown, "b/b.go:5: refusal: " + qualifiedUnknown}},
		{"opaque call to seeded setter", "", `func set(f func(string)) { cfg.Default = f }
func mutate() { set(cfg.Refuse); []func(func(string)){set}[0](cfg.Note) }` + callDefault, []string{"first"}, []string{"notice_only"},
			[]string{"b/b.go:6: notice: " + qualifiedUnknown, "b/b.go:6: refusal: " + qualifiedUnknown}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Analyze([]Source{
				{Package: "sample/a", Filename: "a/a.go", Content: []byte(`package a
type Error struct{ Code string }
type Notice struct{ Code string }
func Refuse(s string) { _ = Error{Code: s} }
func Note(s string) { _ = Notice{Code: s} }
var Default = Refuse
` + tc.owner + "\n")},
				{Package: "sample/b", Filename: "b/b.go", Content: []byte(`package b
import cfg "sample/a"
func seed() { cfg.Refuse("first"); cfg.Note("notice_only") }
` + tc.consumer + "\n")},
			}, nil, []Target{
				{Package: "sample/a", Type: "Error", Field: "Code", Namespace: "refusal", Registered: []string{"first", "second"}},
				{Package: "sample/a", Type: "Notice", Field: "Code", Namespace: "notice", Registered: []string{"notice_only"}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Codes["refusal"], tc.refusal) || !reflect.DeepEqual(got.Codes["notice"], tc.notice) || !reflect.DeepEqual(diagnosticStrings(got), tc.diagnostics) {
				t.Errorf("codes=%v diagnostics=%v, want refusal=%v notice=%v diagnostics=%v", got.Codes, got.Diagnostics, tc.refusal, tc.notice, tc.diagnostics)
			}
		})
	}
}
