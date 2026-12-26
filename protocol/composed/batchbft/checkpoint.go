package batchbft

import (
	"fmt"
	"math"
)

// schedule is immutable for one chain. Initial shards have no handoff.
type schedule struct {
	ChoiceConfig
	handoff uint64
}

func (s schedule) version(f uint64) string {
	v := fmt.Sprintf("batchbft/v1/21/15/%d/%d", s.CheckpointSlots, s.TermSlots)
	if s.handoff == 0 {
		return v
	}
	if f < s.handoff {
		return v + "/r2/startup"
	}
	return v + "/r2/regular"
}

func (s schedule) isCheckpoint(h uint64) bool {
	return h != 0 && (h%s.CheckpointSlots == s.CheckpointSlots-1 || h == s.handoff)
}

// Split only the batch containing the handoff. Resume the original grid
// afterwards, including when the handoff itself is already a batch end.
func (s schedule) next(f uint64) (uint64, bool) {
	if f != 0 && !s.isCheckpoint(f) {
		return 0, false
	}
	b := s.CheckpointSlots
	step := b - 1 - f%b
	if step == 0 {
		step = b
	}
	if s.handoff > f && s.handoff-f < step {
		step = s.handoff - f
	}
	if f > math.MaxUint64-step {
		return 0, false
	}
	return f + step, true
}
