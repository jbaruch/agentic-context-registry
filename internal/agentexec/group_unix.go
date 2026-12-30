//go:build darwin || linux

package agentexec

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
)

// OwnGroup prepares a private process group for Run. Its leader stays
// unreaped until all signals and the CLI wait have completed.
func OwnGroup(cmd *exec.Cmd) (*group, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, ErrPipe
	}
	// Use the system cat, never a program selected by the project PATH.
	anchor := exec.Command("/bin/cat")
	anchor.Stdin = r
	anchor.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	err = anchor.Start()
	r.Close()
	if err != nil {
		w.Close()
		return nil, ErrStart
	}
	release := func() {
		w.Close()
		_ = anchor.Wait() // The anchor normally exits on EOF or our group signal.
	}
	pgid := anchor.Process.Pid
	if pgid <= 1 {
		release()
		return nil, ErrStart
	}
	marker := "ACR_EVAL_INVOCATION=" + rand.Text()
	cmd.Env = append(cmd.Environ(), marker)
	tracker := newTracker(marker, pgid)
	stop := sync.OnceValue(func() error {
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return errors.Join(ErrCleanup, err)
		}
		return nil
	})
	finish := func() (err error) {
		groupErr := stop()
		defer func() { err = errors.Join(err, groupErr) }()
		deadline := time.Now().Add(2 * time.Second)
		for {
			count, err := tracker.sweep()
			if err != nil {
				return errors.Join(ErrCleanup, err)
			}
			if count == 0 {
				return nil
			}
			if time.Now().After(deadline) {
				return ErrCleanup
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pgid: pgid}
	cmd.Cancel = stop
	return &group{started: tracker.start, stop: stop, finish: finish, release: func() { tracker.close(); release() }}, nil
}

func containsMarker(data []byte, marker string) bool {
	return bytes.Contains(data, []byte("\x00"+marker+"\x00"))
}
