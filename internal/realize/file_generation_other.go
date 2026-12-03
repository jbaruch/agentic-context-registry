//go:build !darwin && !linux && !windows

package realize

import "os"

func fileChangeTime(os.FileInfo) int64 { return 0 }
