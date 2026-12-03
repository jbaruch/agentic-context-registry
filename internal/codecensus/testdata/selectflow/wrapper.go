package selectflow

func WrappedObserver(first, second chan int) (early EarlierRead, sibling SiblingRead) {
	state := "entry"
	observe := func() { early = EarlierRead{Code: state} }
	readEarlier := func() { observe() }
	select {
	case <-func() chan int {
		readEarlier()
		return first
	}():
		state = "first"
	case <-second:
		sibling = SiblingRead{Code: state}
	}
	return
}

func StopWithPackageCleanup(ch chan int, finished chan struct{}) PanicExit {
	state := "entry"
	select {
	case <-ch:
		state = "stopped"
		func() {
			defer finishSelect(finished)
			panic("stop")
		}()
	default:
		state = "continued"
	}
	return PanicExit{Code: state}
}

func finishSelect(finished chan struct{}) { close(finished) }
