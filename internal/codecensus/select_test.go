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

func TestSelectCensus(t *testing.T) {
	data, err := os.ReadFile("testdata/selectflow/flow.go")
	if err != nil {
		t.Fatal(err)
	}
	labels := []string{"channel", "entry", "sent", "dispatch", "assigned", "send exit", "stopped", "break", "fall", "return", "early", "notice", "next", "once", "twice"}
	want := map[string][]string{
		"Before": {"channel"}, "Sent": {"sent"}, "Body": {"assigned", "dispatch"}, "After": {"assigned", "dispatch", "send exit"},
		"Continuation": {"break", "early", "fall"}, "Notice": {"notice"}, "OnExit": {"break", "entry", "next"}, "Sibling": {"dispatch"}, "Once": {"once"}, "Argument": {"entry"},
	}
	var targets []Target
	for name := range want {
		targets = append(targets, Target{Package: "selectflow", Type: name, Field: "Code", Namespace: name, Registered: labels})
	}
	sources := []Source{
		{Package: "selectflow", Filename: "flow.go", Content: data},
		{Package: "selectflow", Filename: "notice.go", Content: []byte("package selectflow\ntype Notice struct{Code string}; var n=Notice{Code:\"notice\"}")},
	}
	for _, layout := range []string{"original", "moved"} {
		t.Run(layout, func(t *testing.T) {
			if layout == "moved" {
				sources[0].Filename = "moved/renamed.go"
				sources[0].Content = []byte("// relocated\n" + strings.ReplaceAll(string(data), "state", "phase"))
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
