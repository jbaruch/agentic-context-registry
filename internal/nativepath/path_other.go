//go:build !windows

package nativepath

// Validate preserves native path behavior on non-Windows hosts.
func Validate(name, kind string) error { return nil }
