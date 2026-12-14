//go:build !windows

package realize

import (
	"os"
	"path/filepath"

	"strings"
	"syscall"
	"time"
)

// ArmVendorMigrationCrash is visible only to the external test package.
func ArmVendorMigrationCrash(point string) {
	kill := func() {
		if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
			panic(err)
		}
		time.Sleep(time.Second)
		panic("SIGKILL did not terminate the child")
	}
	transactionRenameHook = func(target string) {
		if point == target {
			kill()
		}
	}
	vendorTreeSnapshotAfterOpen = func(target string) {
		if point == "stage" && strings.HasPrefix(target, "vendor-000000/") {
			kill()
		}
	}
	ownershipRenamed := false
	rootedJournalRename = func(root *os.Root, from, to string) error {
		if err := root.Rename(from, to); err != nil {
			return err
		}
		ownershipRenamed = strings.HasPrefix(to, committedVendorPrefix)
		if point == "publish" && strings.HasPrefix(from, ".staging-") ||
			point == "retire" && strings.HasPrefix(to, ".staging-complete-") {
			kill()
		}
		return nil
	}
	if point == "vendor-ownership-commit" {
		rootedJournalDirectorySync = func(directory *os.File) error {
			if err := directory.Sync(); err != nil {
				return err
			}
			if ownershipRenamed {
				kill()
			}
			return nil
		}
	}
	if point == "rollback-vendor" {
		rootedJournalDirectorySync = func(directory *os.File) error {
			if strings.HasPrefix(filepath.Base(filepath.Clean(directory.Name())), ".acr-recovered-vendors-") {
				kill()
			}
			return directory.Sync()
		}
	}
}
