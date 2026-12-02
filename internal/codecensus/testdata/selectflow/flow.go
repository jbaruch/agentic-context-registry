// Package selectflow provides the same select statements to Go and the census.
package selectflow

type Before struct{ Code string }
type Sent struct{ Code string }
type Body struct{ Code string }
type Sibling struct{ Code string }
type After struct{ Code string }

func Run(arm int) (trace []string, before Before, body Body, after After) {
	var send, receive, bare, short, stop chan int
	ready := make(chan int, 1)
	switch arm {
	case 0:
		send = ready
	case 1:
		receive = ready
	case 2:
		bare = ready
	case 3:
		short = ready
	case 4:
		stop = ready
	}
	if arm != 0 {
		ready <- 19
	}

	channel := func(name string, ch chan int) chan int {
		trace = append(trace, name)
		return ch
	}
	state := "entry"
	var values [1]int
	select {
	case func() chan int {
		state = "channel"
		return channel("send", send)
	}() <- func() int {
		trace = append(trace, "value")
		before = Before{Code: state}
		state = "sent"
		return 23
	}():
		trace = append(trace, "send body")
		body = Body{Code: state}
		state = "send exit"
		break
	case values[func() int {
		if len(ready) != 0 {
			panic("destination preceded receive")
		}
		trace = append(trace, "destination")
		state = "assigned"
		return 0
	}()] = (<-func() chan int {
		_ = Sent{Code: state}
		return channel("receive", receive)
	}()):
		if values[0] != 19 {
			panic("body preceded assignment")
		}
		trace = append(trace, "receive body")
		body = Body{Code: state}
	case (<-channel("bare", bare)):
		trace = append(trace, "bare body")
		_ = Sibling{Code: state}
		body = Body{Code: state}
	case value, ok := <-channel("short", short):
		if !ok || value != 19 {
			panic("short receive assignment")
		}
		trace = append(trace, "short body")
		body = Body{Code: state}
	case <-func() chan int {
		state = "dispatch"
		return channel("stop", stop)
	}():
		trace = append(trace, "return")
		state = "stopped"
		return
	default:
		trace = append(trace, "default")
		body = Body{Code: state}
	}
	after = After{Code: state}
	return
}

type Continuation struct{ Code string }

func Continue(first, second, third chan int, leave bool) Continuation {
	state := "entry"
	select {
	case <-first:
		state = "break"
		if leave {
			break
		}
		state = "fall"
	case <-second:
		state = "return"
		return Continuation{Code: "early"}
	case <-third:
		select {}
	}
	return Continuation{Code: state}
}

type OnExit struct{ Code string }

// The same closure observes the continuing state after a break or a loop back edge.
func Loop(first, second, stop chan int) (trace []OnExit) {
	state := "entry"
	observe := func() { trace = append(trace, OnExit{Code: state}) }
	for {
		select {
		case <-first:
			state = "next"
			first = nil
			second = make(chan int, 1)
			second <- 1
			continue
		case <-stop:
			state = "stopped"
			return
		case <-second:
			observe()
			state = "break"
		}
		break
	}
	observe()
	return
}

type Once struct{ Code string }

func ReceiveOnce() Once {
	current, next := "entry", "once"
	ready := make(chan int, 1)
	ready <- 1
	channel := func() chan int {
		current, next = next, "twice"
		return ready
	}
	select {
	case value, ok := <-channel():
		if !ok || value != 1 {
			panic("receive failed")
		}
		return Once{Code: current}
	}
}

type Argument struct{ Code string }

func SaveArgument() (out Argument) {
	state := "entry"
	select {
	case <-func(saved string) chan int {
		state = "dispatch"
		out = Argument{Code: saved}
		return nil
	}(state):
	default:
	}
	return
}
