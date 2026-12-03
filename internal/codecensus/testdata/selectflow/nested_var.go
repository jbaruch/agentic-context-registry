package selectflow

func NestedRecovery(always, optional chan int, local bool) NestedReturn {
	state := "entry"
	func() {
		defer func() { recover() }()
		func() {
			select {
			case <-always:
				state = "first"
				if local {
					defer func() {
						var caught = recover()
						_ = caught
					}()
				} else {
					defer catchStop()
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

func catchStop() bool {
	var caught = recover()
	return caught != nil
}
