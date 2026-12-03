package codecensus

import (
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jbaruch/agentic-context-registry/internal/codecensus/testdata/selectflow"
)

func TestSelectTrace(t *testing.T) {
	if got := selectflow.SaveArgument(); got.Code != "entry" {
		t.Errorf("channel argument = %q, want entry", got.Code)
	}
	if got := selectflow.ReceiveOnce(); got.Code != "once" {
		t.Errorf("receive channel calls: got %q, want once", got.Code)
	}
	for arm, test := range []struct {
		bodyTrace   []string
		body, after string
	}{
		{[]string{"send body"}, "dispatch", "send exit"},
		{[]string{"destination", "receive body"}, "assigned", "assigned"},
		{[]string{"bare body"}, "dispatch", "dispatch"},
		{[]string{"short body"}, "dispatch", "dispatch"},
		{[]string{"return"}, "", ""},
		{[]string{"default"}, "dispatch", "dispatch"},
	} {
		trace, before, body, after := selectflow.Run(arm)
		want := append([]string{"send", "value", "receive", "bare", "short", "stop"}, test.bodyTrace...)
		if !slices.Equal(trace, want) || before.Code != "channel" || body.Code != test.body || after.Code != test.after {
			t.Errorf("arm %d: trace %q, before %q, body %q, after %q", arm, trace, before.Code, body.Code, after.Code)
		}
	}
	for _, leave := range []bool{false, true} {
		first := make(chan int, 1)
		first <- 0
		want := "fall"
		if leave {
			want = "break"
		}
		if got := selectflow.Continue(first, nil, nil, leave); got.Code != want {
			t.Errorf("leave=%v: got %q, want %q", leave, got.Code, want)
		}
	}
	for arm, want := range [][]string{{"next", "break"}, {"entry", "break"}, nil} {
		var channels [3]chan int
		channels[arm] = make(chan int, 1)
		channels[arm] <- 1
		var got []string
		for _, v := range selectflow.Loop(channels[0], channels[1], channels[2]) {
			got = append(got, v.Code)
		}
		if !slices.Equal(got, want) {
			t.Errorf("loop arm %d: got %q, want %q", arm, got, want)
		}
	}
}

func TestSelectConditionalOperands(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		and, or := selectflow.Tones(enabled)
		wantAnd, wantOr := "quiet", "ring"
		if enabled {
			wantAnd, wantOr = "ring", "quiet"
		}
		if and.Code != wantAnd || or.Code != wantOr {
			t.Errorf("enabled=%v: got (%q, %q), want (%q, %q)", enabled, and.Code, or.Code, wantAnd, wantOr)
		}
	}
}

var selectVariants = []struct {
	file     string
	siblings func(chan int, chan int) (selectflow.EarlierRead, selectflow.SiblingRead)
	stop     func(chan int, chan struct{}) selectflow.PanicExit
}{
	{"inline.go", selectflow.Siblings, selectflow.Stop},
	{"wrapper.go", selectflow.WrappedObserver, selectflow.StopWithPackageCleanup},
	{"named.go", selectflow.NamedChannel, selectflow.StopWithLocalCleanup},
}

func TestSelectCaseBindings(t *testing.T) {
	ready := make(chan int)
	close(ready)
	for i, want := range []string{"first", "second"} {
		var ch [2]chan int
		ch[i] = ready
		label, observed := selectflow.NamedExit(ch[0], ch[1])
		if label != want || observed.Code != want {
			t.Errorf("arm %d: result %q, observed %q, want %q", i, label, observed.Code, want)
		}
		before, body := selectflow.Captured(ch[0])
		wantBody, wantSibling := "", "entry"
		if i == 0 {
			wantBody, wantSibling = "dispatch", ""
		}
		if before.Code != "entry" || body.Code != wantBody {
			t.Errorf("arm %d: operand %q, receive %q", i, before.Code, body.Code)
		}
		for _, variant := range selectVariants {
			early, sibling := variant.siblings(ch[0], ch[1])
			if early.Code != "entry" || sibling.Code != wantSibling {
				t.Errorf("%s arm %d: earlier %q, sibling %q", variant.file, i, early.Code, sibling.Code)
			}
		}
	}
}

func TestSelectPanicExit(t *testing.T) {
	ready := make(chan int)
	close(ready)
	if got := selectflow.RecoverDuringSend(ready); got.Code != "ring" {
		t.Errorf("recovered send: got %q, want ring", got.Code)
	}
	t.Run("sibling without a handler", func(t *testing.T) {
		defer func() {
			if got := recover(); got != "no handler" {
				t.Errorf("panic = %v, want no handler", got)
			}
		}()
		selectflow.RecoverDuringSend(nil)
	})
	for _, variant := range selectVariants {
		t.Run(variant.file, func(t *testing.T) {
			if got := variant.stop(nil, nil); got.Code != "continued" {
				t.Errorf("default: got %q, want continued", got.Code)
			}
			finished := make(chan struct{})
			defer func() {
				if got := recover(); got != "stop" {
					t.Errorf("receive: panic = %v, want stop", got)
				}
				select {
				case <-finished:
				default:
					t.Error("panicking call did not run its deferred cleanup")
				}
			}()
			variant.stop(ready, finished)
		})
	}
}

var recoveryFixtures = []struct {
	file string
	run  func(chan int, chan int, bool) selectflow.NestedReturn
}{
	{"nested_var.go", selectflow.NestedRecovery},
	{"nested_short.go", selectflow.NestedRecoveryShort},
}

func TestSelectNestedRecovery(t *testing.T) {
	ready := make(chan int)
	close(ready)
	for _, test := range []struct {
		always, optional chan int
		local            bool
		want             string
	}{
		{ready, nil, false, "continued"},
		{ready, nil, true, "continued"},
		{nil, ready, true, "continued"},
		{nil, ready, false, "second"},
		{nil, nil, true, "continued"},
		{nil, nil, false, "default"},
	} {
		for _, fixture := range recoveryFixtures {
			if got := fixture.run(test.always, test.optional, test.local); got.Code != test.want {
				t.Errorf("%s always=%t optional=%t local=%t: got %q, want %q", fixture.file, test.always != nil, test.optional != nil, test.local, got.Code, test.want)
			}
		}
	}
}

func TestSelectCallbackBindings(t *testing.T) {
	ready := make(chan int)
	close(ready)
	run := func(observe func()) { observe() }
	if got := selectflow.PassObserver(ready, run); got.Code != "first" {
		t.Errorf("passed observer read %q, want first", got.Code)
	}
	if got := selectflow.PassObserver(nil, run); got.Code != "entry" {
		t.Errorf("local observer read %q, want entry", got.Code)
	}
	if got := selectflow.ChooseHandler(ready, func() { recover() }); got.Code != "stopped" {
		t.Errorf("replacement handler returned %q, want stopped", got.Code)
	}
	if got := selectflow.ChooseHandler(nil, nil); got.Code != "continued" {
		t.Errorf("default returned %q, want continued", got.Code)
	}
}

func TestSelectCensus(t *testing.T) {
	data, err := os.ReadFile("testdata/selectflow/flow.go")
	if err != nil {
		t.Fatal(err)
	}
	labels := []string{"channel", "entry", "sent", "dispatch", "assigned", "send exit", "stopped", "break", "fall", "return", "early", "notice", "next", "once", "twice", "first", "second", "quiet", "ring", "continued", "default"}
	want := map[string][]string{
		"NestedReturn": {"continued", "default", "second"},
		"CallbackRead": {"entry", "first"}, "HandlerExit": {"continued", "stopped"},
		"AndTone": {"quiet", "ring"}, "OrTone": {"quiet", "ring"}, "Named": {"first", "second"},
		"OperandRead": {"entry"}, "ReceiveRead": {"dispatch"}, "EarlierRead": {"entry"}, "SiblingRead": {"entry"}, "PanicExit": {"continued"}, "Recovered": {"ring"},
		"Before": {"channel"}, "Sent": {"sent"}, "Body": {"assigned", "dispatch"}, "After": {"assigned", "dispatch", "send exit"},
		"Continuation": {"break", "early", "fall"}, "Notice": {"notice"}, "OnExit": {"break", "entry", "next"}, "Sibling": {"dispatch"}, "Once": {"once"}, "Argument": {"entry"},
	}
	var targets []Target
	for name := range want {
		targets = append(targets, Target{Package: "selectflow", Type: name, Field: "Code", Namespace: name, Registered: labels})
	}
	for _, variant := range selectVariants {
		variantData, err := os.ReadFile("testdata/selectflow/" + variant.file)
		if err != nil {
			t.Fatal(err)
		}

		for _, fixture := range recoveryFixtures {
			nestedData, err := os.ReadFile("testdata/selectflow/" + fixture.file)
			if err != nil {
				t.Fatal(err)
			}
			for _, layout := range []string{"original", "moved"} {
				t.Run(fixture.file+"/"+variant.file+"/"+layout, func(t *testing.T) {
					sources := []Source{
						{Package: "selectflow", Filename: "flow.go", Content: data},
						{Package: "selectflow", Filename: fixture.file, Content: nestedData},
						{Package: "selectflow", Filename: variant.file, Content: variantData},
						{Package: "selectflow", Filename: "notice.go", Content: []byte("package selectflow\ntype Notice struct{Code string}; var n=Notice{Code:\"notice\"}")},
					}
					if layout == "moved" {
						for i := range sources {
							sources[i].Filename = "moved/renamed-" + sources[i].Filename
							sources[i].Content = []byte("// relocated\n" + strings.ReplaceAll(string(sources[i].Content), "state", "phase"))
						}
						slices.Reverse(sources)
					}
					got, err := Analyze(sources, nil, targets)
					if err != nil || len(got.Diagnostics) != 0 {
						t.Fatalf("analyze: %v, diagnostics %v", err, got.Diagnostics)
					}
					for name, codes := range want {
						if !slices.Equal(got.Codes[name], codes) {
							t.Errorf("%s = %q, want %q", name, got.Codes[name], codes)
						}
					}
				})
			}
		}
	}
}

func TestSelectReceivedValuePosition(t *testing.T) {
	const source = `package sample
type Event struct{Code string}
func Read(ch chan string) Event {
	select {
	case value, ok := (
		<-ch):
		if ok { return Event{Code: value} }
	}
	return Event{Code: "closed"}
}
`
	target := Target{Package: "sample", Type: "Event", Field: "Code", Namespace: "event", Registered: []string{"ready", "closed"}}
	for _, prefix := range []string{"", "// moved\n\n"} {
		got, err := Analyze([]Source{{Package: "sample", Filename: "receive.go", Content: []byte(prefix + source)}}, nil, []Target{target})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.Codes["event"], []string{"closed"}) || len(got.Diagnostics) != 1 {
			t.Fatalf("received string: %+v", got)
		}
		d := got.Diagnostics[0]
		if d.Position.Filename != "receive.go" || d.Position.Line != 6+strings.Count(prefix, "\n") ||
			d.Namespace != "event" || !strings.HasPrefix(d.Message, "cannot prove code expression") {
			t.Errorf("received string diagnostic: %v", d)
		}
	}
}
