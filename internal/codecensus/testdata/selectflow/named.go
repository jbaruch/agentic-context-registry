package selectflow

func NamedChannel(first, second chan int) (early EarlierRead, sibling SiblingRead) {
	state := "entry"
	observe := func() { early = EarlierRead{Code: state} }
	channel := func() chan int {
		observe()
		return first
	}
	select {
	case <-channel():
		state = "first"
	case <-second:
		sibling = SiblingRead{Code: state}
	}
	return
}

func StopWithLocalCleanup(ch chan int, finished chan struct{}) PanicExit {
	state := "entry"
	select {
	case <-ch:
		state = "stopped"
		func() {
			cleanup := func() { close(finished) }
			defer cleanup()
			panic("stop")
		}()
	default:
		state = "continued"
	}
	return PanicExit{Code: state}
}
