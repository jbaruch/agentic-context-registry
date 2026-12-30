package agentexec

import (
	"errors"
	"os"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// XNU's PROC_PIDUNIQIDENTIFIERINFO retains the original parent's kernel-assigned PID version
// across reparenting. Platform executables can hide their entire environment.
type procIdentity struct {
	UUID                   [16]byte
	ID, Parent             uint64
	Version, ParentVersion int32
	Reserved               [2]uint64
}

func identity(pid int) (procIdentity, bool) {
	var id procIdentity
	// proc_info(PROC_INFO_CALL_PIDINFO, pid, PROC_PIDUNIQIDENTIFIERINFO, ...)
	n, _, errno := syscall.Syscall6(unix.SYS_PROC_INFO, 2, uintptr(pid), 17, 0, uintptr(unsafe.Pointer(&id)), unsafe.Sizeof(id))
	return id, errno == 0 && n == unsafe.Sizeof(id) && id.ID != 0
}

type darwinTracker struct {
	marker         string
	group          int
	since          int64
	owned          map[int32]bool
	done           chan struct{}
	monitor        sync.WaitGroup
	mu             sync.Mutex
	observationErr error
}

func newTracker(marker string, group int) *darwinTracker {
	return &darwinTracker{marker: marker, group: group, since: time.Now().Truncate(time.Second).UnixNano(), owned: map[int32]bool{}, done: make(chan struct{})}
}
func (t *darwinTracker) start(pid int) error {
	if id, ok := identity(pid); ok {
		t.owned[id.Version] = true
	} else {
		return errors.New("cannot identify invocation process")
	}
	t.monitor.Go(func() {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-t.done:
				return
			case <-tick.C:
				if _, err := t.collect(false); err != nil {
					t.mu.Lock()
					t.observationErr = err
					t.mu.Unlock()
					return
				}
			}
		}
	})
	return nil
}
func (t *darwinTracker) close()              { close(t.done); t.monitor.Wait() }
func (t *darwinTracker) sweep() (int, error) { return t.collect(true) }
func (t *darwinTracker) collect(stop bool) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.uid", os.Geteuid())
	if err != nil {
		return 0, err
	}
	ids := map[int]procIdentity{}
	for _, p := range procs {
		const zombie = 5 // SZOMB in sys/proc.h
		if p.Proc.P_starttime.Nano() < t.since || p.Proc.P_stat == zombie {
			continue
		}
		pid := int(p.Proc.P_pid)
		id, ok := identity(pid)
		if !ok {
			continue
		}
		ids[pid] = id
		if int(p.Eproc.Pgid) == t.group {
			t.owned[id.Version] = true
		}
		if !t.owned[id.Version] && !t.owned[id.ParentVersion] {
			data, err := unix.SysctlRaw("kern.procargs2", pid)
			if err == nil && containsMarker(data, t.marker) {
				t.owned[id.Version] = true
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, id := range ids {
			if !t.owned[id.Version] && t.owned[id.ParentVersion] {
				t.owned[id.Version] = true
				changed = true
			}
		}
	}
	count := 0
	if stop {
		for pid, id := range ids {
			if !t.owned[id.Version] {
				continue
			}
			if current, ok := identity(pid); !ok || current.ID != id.ID {
				continue
			}
			count++
			if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
				return count, err
			}
		}
	}
	if count == 0 && stop {
		return 0, t.observationErr
	}
	return count, nil
}
