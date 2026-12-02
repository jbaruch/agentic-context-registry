package selectflow

func Siblings(first, second chan int) (early EarlierRead, sibling SiblingRead) {
	state := "entry"
	observe := func() { early = EarlierRead{Code: state} }
	select {
	case <-func() chan int {
		observe()
		return first
	}():
		state = "first"
	case <-second:
		sibling = SiblingRead{Code: state}
	}
	return
}

func Stop(ch chan int, finished chan struct{}) PanicExit {
	state := "entry"
	select {
	case <-ch:
		state = "stopped"
		func() {
			defer func() { close(finished) }()
			panic("stop")
		}()
	default:
		state = "continued"
	}
	return PanicExit{Code: state}
}
