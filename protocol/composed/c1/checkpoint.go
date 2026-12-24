package c1

import "math"

const (
	handoffHeight  = 120
	startupVersion = version + "/r2/startup"
	regularVersion = version + "/r2/regular"
)

func (p Checkpoint) dynamic() bool { return p.Version == startupVersion || p.Version == regularVersion }

func checkpointVersion(f uint64, dynamic bool) string {
	if !dynamic {
		return version
	}
	if f < handoffHeight {
		return startupVersion
	}
	return regularVersion
}

func isCheckpoint(h uint64, dynamic bool) bool {
	return h%interval == interval-1 || dynamic && h == handoffHeight
}

// nextCheckpoint splits the ordinary 120..143 batch at the installed handoff.
func nextCheckpoint(f uint64, dynamic bool) (uint64, bool) {
	if f == 0 {
		return interval - 1, true
	}
	if !isCheckpoint(f, dynamic) || f > math.MaxUint64-interval {
		return 0, false
	}
	if dynamic {
		switch f {
		case handoffHeight - 1:
			return handoffHeight, true
		case handoffHeight:
			return handoffHeight + interval - 1, true
		}
	}
	return f + interval, true
}
