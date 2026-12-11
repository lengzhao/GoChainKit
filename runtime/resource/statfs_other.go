//go:build !linux && !darwin

package resource

// Filesystem is not implemented on this platform.
func Filesystem(string) (FilesystemUsage, bool) { return FilesystemUsage{}, false }
