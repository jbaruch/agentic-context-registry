//go:build !darwin && !linux

package realize

import "os"

func inspectOwnedDirectory(*os.Root, string) directoryIdentity { return directoryIdentity{} }
func removeOwnedDirectory(*os.Root, directoryBinding) error    { return nil }
