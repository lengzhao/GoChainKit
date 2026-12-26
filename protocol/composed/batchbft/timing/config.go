package timing

import (
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/shard"
)

const (
	DefaultCheckpointSlots = shard.LegacyCheckpointSlots
	DefaultTermSlots       = 480
	// The candidate journal has room for at most this many trial blocks.
	MaxCheckpointSlots = shard.MaxCheckpointSlots
)

// Config is shared by platform validation and the finality plugin.
// Delay is supplied separately by the shard layout, in slots.
type Config struct {
	CheckpointSlots uint64 `json:"checkpointSlots"`
	TermSlots       uint64 `json:"termSlots"`
}

// ValidateBatch checks constraints independent of the bound layout.
func (t Config) ValidateBatch() error {
	b := t.CheckpointSlots
	if b < 2 || b > MaxCheckpointSlots {
		return fmt.Errorf("BatchBFT checkpointSlots must be 2..%d", MaxCheckpointSlots)
	}
	if t.TermSlots%b != 0 || t.TermSlots/2 <= b {
		return fmt.Errorf("BatchBFT termSlots must be a multiple of %d with termSlots/2 above the batch size", b)
	}
	// Plugin graphs pass through JSON numbers before typed assembly.
	if t.TermSlots > 1<<53-1 {
		return fmt.Errorf("BatchBFT termSlots exceeds the exact JSON integer range")
	}
	return nil
}

func (t Config) Validate(k uint64) error {
	if err := t.ValidateBatch(); err != nil {
		return err
	}
	b := t.CheckpointSlots
	if k < b {
		return fmt.Errorf("BatchBFT delay K=%d must cover at least one checkpoint (%d slots)", k, b)
	}
	if t.TermSlots/2 <= k {
		return fmt.Errorf("BatchBFT termSlots/2 must exceed K (%d)", k)
	}
	return nil
}

// Defaults applies only to omitted settings. CLI callers reject explicit zeroes.
func (t Config) Defaults() Config {
	if t.CheckpointSlots == 0 {
		t.CheckpointSlots = DefaultCheckpointSlots
	}
	if t.TermSlots == 0 {
		t.TermSlots = DefaultTermSlots
	}
	return t
}
