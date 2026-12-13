//go:build linux

package resource

import (
	"os"
	"syscall"
)

// OpenFiles reports the process's open file descriptors and its soft limit,
// read from /proc/self/fd and RLIMIT_NOFILE.
func OpenFiles() (open, limit uint64, ok bool) {
	d, e := os.Open("/proc/self/fd")
	if e != nil {
		return 0, 0, false
	}
	names, e := d.Readdirnames(-1)
	d.Close()
	if e != nil || len(names) == 0 {
		return 0, 0, false
	}
	var rl syscall.Rlimit
	if syscall.Getrlimit(syscall.RLIMIT_NOFILE, &rl) != nil {
		return 0, 0, false
	}
	// The listing includes the descriptor used to read the directory.
	return uint64(len(names) - 1), rl.Cur, true
}
