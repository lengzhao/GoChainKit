package transferapi

import (
	"encoding/hex"
	"strings"
)

// Finality reports a trusted node's installed checkpoint, not a portable proof.
// An empty checkpoint means the ledger has no external finality.
type Finality struct {
	Shard            uint64 `json:"shard"`
	Height           uint64 `json:"height,string"`
	Block            string `json:"block"`
	CheckpointHeight uint64 `json:"checkpointHeight,string"`
	Checkpoint       string `json:"checkpoint"`
	Final            bool   `json:"final"`
}

func validID(s string) bool {
	_, err := hex.DecodeString(s)
	return len(s) == 64 && err == nil && strings.ToLower(s) == s
}

// Matches checks both the query identity and consistency of the returned cursor.
func (f Finality) Matches(shard, height uint64, block string) bool {
	if f.Shard != shard || f.Height != height || f.Block != block || !validID(block) {
		return false
	}
	if f.Checkpoint == "" {
		return !f.Final && f.CheckpointHeight == 0
	}
	return validID(f.Checkpoint) && (f.CheckpointHeight == height) == (f.Checkpoint == block) && f.Final == (height <= f.CheckpointHeight)
}
