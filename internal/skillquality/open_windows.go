package skillquality

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/windows"
)

func openSkill(root *os.Root, path string) (*os.File, error) {
	return root.Open(path)
}

func configureReviewGroup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		system, err := windows.GetSystemDirectory()
		if err == nil {
			err = exec.Command(filepath.Join(system, "taskkill.exe"), "/F", "/T", "/PID", strconv.Itoa(cmd.Process.Pid)).Run()
		}
		if err != nil {
			return errors.Join(err, cmd.Process.Kill())
		}
		return nil
	}
}
