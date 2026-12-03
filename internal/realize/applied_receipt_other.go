//go:build !darwin && !linux

package realize

import "os"

// Unsupported metadata supplies no receipt evidence; committed comparison
// remains available on these platforms.
// AppliedFileMetadata captures the file incarnation stored in a receipt.
func AppliedFileMetadata(os.FileInfo) (appliedFile, bool) {
	return appliedFile{}, false
}
