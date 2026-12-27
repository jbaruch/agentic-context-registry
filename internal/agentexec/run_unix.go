//go:build darwin || linux

package agentexec

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

// OwnGroup prepares a private process group for Run. Its leader stays
// unreaped until all signals and the CLI wait have completed.
func OwnGroup(cmd *exec.Cmd) (func() error, func(), error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, nil, ErrPipe
	}
	// Use the system cat, never a program selected by the project PATH.
	anchor := exec.Command("/bin/cat")
	anchor.Stdin = r
	anchor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = anchor.Start()
	r.Close()
	if err != nil {
		w.Close()
		return nil, nil, ErrStart
	}
	release := func() {
		w.Close()
		_ = anchor.Wait() // The anchor normally exits on EOF or our group signal.
	}
	pgid := anchor.Process.Pid
	if pgid <= 1 {
		release()
		return nil, nil, ErrStart
	}
	stop := func() error {
		err := syscall.Kill(-pgid, syscall.SIGKILL)
		if err != nil && !errors.Is(err, syscall.ESRCH) {
			return ErrCleanup
		}
		return nil
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	cmd.Cancel = stop
	return stop, release, nil
}
