package skillquality

import "os"

func openSkill(root *os.Root, path string) (*os.File, error) {
	return root.Open(path)
}
