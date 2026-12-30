package agentexec

import (
	"errors"
	"os"
	"strconv"
)

// The environment tag survives setsid and reparenting. FindProcess obtains a
// pidfd on supported Linux kernels before the tag is rechecked for signaling.
type linuxTracker struct{ marker string }

func newTracker(marker string, _ int) linuxTracker { return linuxTracker{marker} }
func (linuxTracker) start(int) error               { return nil }
func (linuxTracker) close()                        {}
func (t linuxTracker) sweep() (int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return 0, err
	}
	count := 0
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !t.matches(pid) {
			continue
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			return count, err
		}
		if t.matches(pid) {
			count++
			err = proc.Kill()
		}
		proc.Release()
		if err != nil && !errors.Is(err, os.ErrProcessDone) {
			return count, err
		}
	}
	return count, nil
}
func (t linuxTracker) matches(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/environ")
	return err == nil && containsMarker(append([]byte{0}, data...), t.marker)
}
