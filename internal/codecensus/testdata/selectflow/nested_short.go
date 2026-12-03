package selectflow

func NestedRecoveryShort(always, optional chan int, local bool) NestedReturn {
	state := "entry"
	func() {
		defer func() { recover() }()
		func() {
			select {
			case <-always:
				state = "first"
				if local {
					defer func() {
						caught := recover()
						_ = caught
					}()
				} else {
					defer catchStopShort()
				}
				panic("stop")
			case <-optional:
				state = "second"
				if local {
					defer func() { recover() }()
				}
				panic("stop")
			default:
				state = "default"
				defer func() {
					if !local {
						return
					}
					recover()
				}()
			}
			panic("stop")
		}()
		state = "continued"
	}()
	return NestedReturn{Code: state}
}

func catchStopShort() bool {
	caught := recover()
	return caught != nil
}
