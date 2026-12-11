//go:build !linux

package resource

// OpenFiles is only implemented on linux.
func OpenFiles() (open, limit uint64, ok bool) { return 0, 0, false }
