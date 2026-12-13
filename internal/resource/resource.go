// Package resource reads process and filesystem resource usage for metrics.
// Each reader reports ok=false on platforms where it is not implemented, so
// callers omit the metric instead of exporting a misleading zero.
package resource

// FilesystemUsage is the space of the filesystem holding a path.
type FilesystemUsage struct {
	// Available is the space usable by unprivileged processes; Size is the
	// filesystem's total size. Both are bytes.
	Available, Size uint64
}
