// Package packagemode defines canonical permissions for package files.
package packagemode

import "io/fs"

// Normalize preserves executability and drops other mode differences so that
// publishing and consuming the same package agree on its identity.
func Normalize(mode fs.FileMode) fs.FileMode {
	if mode.Perm()&0o111 != 0 {
		return 0o755
	}
	return 0o644
}
