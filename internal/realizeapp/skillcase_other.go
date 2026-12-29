//go:build !darwin

package realizeapp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Compare two spellings of an existing entry without creating a probe file.
func skillDirectoryFoldsCase(dir string) (bool, error) {
	for {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false, err
		}
		for _, entry := range entries {
			name := entry.Name()
			alias := strings.ToUpper(name)
			if alias == name {
				alias = strings.ToLower(name)
			}
			if alias == name {
				continue
			}
			if slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == alias }) {
				return false, nil
			}
			other, err := os.Lstat(filepath.Join(dir, alias))
			if errors.Is(err, fs.ErrNotExist) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			info, err := entry.Info()
			if err != nil {
				return false, err
			}
			return os.SameFile(info, other), nil
		}
		if filepath.Dir(dir) == dir {
			return false, fmt.Errorf("cannot determine filename casing in %s; use the planned skill path's exact spelling", dir)
		}
		dir = filepath.Dir(dir)
	}
}
