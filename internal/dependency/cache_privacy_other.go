//go:build !darwin

package dependency

import (
	"os"
	"runtime"
)

// On Linux the group mode bits mask permissions for named POSIX ACL entries.
// The caller has already required owner-only permissions on the opened object.
func cacheAccessIsPrivate(*os.File) bool {
	return runtime.GOOS == "linux"
}
