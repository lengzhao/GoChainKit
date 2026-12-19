//go:build linux || darwin

package resource

import "syscall"

// Filesystem reports the filesystem holding path (linux and darwin).
func Filesystem(path string) (FilesystemUsage, bool) {
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return FilesystemUsage{}, false
	}
	// Field widths differ between platforms; the conversions are portable.
	block := uint64(st.Bsize)
	return FilesystemUsage{Available: uint64(st.Bavail) * block, Size: uint64(st.Blocks) * block}, true
}
