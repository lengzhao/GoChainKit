package shard

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/lengzhao/GoChainKit/core"
)

// Neighbor data contract (cross-shard.md D10, consensus.md §7): protocols
// verify and serve neighbor headers and lists; replication/neighbor fetches,
// selects, caches and archives them without knowing the encoding.

// NeighborScore orders competing neighbor heads (consensus.md §4): justified
// height, then view, then signed (non-empty) blocks since genesis, then
// height; equal scores prefer the smaller block ID.
type NeighborScore struct {
	Justified, View, Height, Signed uint64
}

// Less reports s < o.
func (s NeighborScore) Less(o NeighborScore) bool {
	if s.Justified != o.Justified {
		return s.Justified < o.Justified
	}
	if s.View != o.View {
		return s.View < o.View
	}
	if s.Signed != o.Signed {
		return s.Signed < o.Signed
	}
	return s.Height < o.Height
}

// NeighborHeader is the protocol-neutral view of one verified neighbor block
// header. Raw is the material the verifier accepted; archives keep and serve
// exactly these bytes.
type NeighborHeader struct {
	Shard  uint64
	ID     core.ID
	Parent core.ID
	Height uint64 // local height of Shard
	Score  NeighborScore
	// Finalized is the checkpoint this header's verified finality record
	// claims; zero height and empty ID when it claims none.
	Finalized   uint64
	FinalizedID core.ID
	// Out maps each next hop this block commits a list to onto the list's
	// out root. A next hop missing here has no list in this block.
	Out map[uint64][]byte
	// Refs maps each neighbor this block references onto the referenced
	// block ID (protocol.md 双向校验 reads it back).
	Refs map[uint64]core.ID
	// Empty marks an unsigned deterministic empty block.
	Empty bool
	// Faults counts the consecutive empty blocks ending at this block
	// (0 for a signed block): how long the shard has not produced.
	Faults uint64
	// Members is verifier-specific state carried along the header chain:
	// the encoded member set signing the next block.
	Members []byte
	Raw     []byte
}

// Clone deep-copies h.
func (h NeighborHeader) Clone() NeighborHeader {
	out := h
	out.Raw = bytes.Clone(h.Raw)
	out.Members = bytes.Clone(h.Members)
	out.Out = make(map[uint64][]byte, len(h.Out))
	for k, v := range h.Out {
		out.Out[k] = bytes.Clone(v)
	}
	if h.Refs != nil {
		out.Refs = make(map[uint64]core.ID, len(h.Refs))
		for k, v := range h.Refs {
			out.Refs[k] = v
		}
	}
	return out
}

// NeighborVerifier decodes and checks neighbor material against the platform
// manifest only; it holds no neighbor state.
type NeighborVerifier interface {
	// Genesis returns the trusted genesis header of shard.
	Genesis(shard uint64) (NeighborHeader, error)
	// Link decodes raw only far enough to return its block ID and claimed
	// parent ID, without verifying anything.
	Link(shard uint64, raw []byte) (id, parent core.ID, err error)
	// Verify decodes raw as a header of shard and checks it against its
	// verified parent: identity binding, height and parent link, proposer
	// signature and schedule, view and timeout rules, finality certificate
	// and link structure.
	Verify(ctx context.Context, shard uint64, raw []byte, parent NeighborHeader) (NeighborHeader, error)
	// OutRoot validates every encoded envelope of the list h sends to
	// nextHop and returns the list's root.
	OutRoot(h NeighborHeader, nextHop uint64, items [][]byte) ([]byte, error)
}

// NeighborCodec is implemented by protocols that serve their own blocks to
// neighbor shards: the raw header material a NeighborVerifier accepts and the
// complete encoded list a block sends to nextHop.
type NeighborCodec interface {
	NeighborHeader(b core.Block) (raw []byte, height uint64, err error)
	// NeighborList wraps core.ErrNotFound when the block has no edge to
	// nextHop.
	NeighborList(ctx context.Context, chain core.ChainStore, b core.Block, nextHop uint64) ([][]byte, error)
}

// layoutJSON is the plugin-configuration form of a Layout: IDs in hex,
// chains in ascending shard order.
type layoutJSON struct {
	Platform     string      `json:"platform"`
	Shard        uint64      `json:"shard"`
	Delay        uint64      `json:"delay"`
	PairMessages uint64      `json:"pairMessages"`
	Chains       []chainJSON `json:"chains"`
}

type chainJSON struct {
	ID         uint64 `json:"id"`
	Activation uint64 `json:"activation"`
	Genesis    string `json:"genesis"`
}

// MarshalJSON encodes l with hex platform and genesis IDs.
func (l Layout) MarshalJSON() ([]byte, error) {
	w := layoutJSON{Platform: hex.EncodeToString(l.Platform[:]), Shard: l.Shard, Delay: l.Delay, PairMessages: l.PairMessages, Chains: []chainJSON{}}
	for _, id := range slices.Sorted(maps.Keys(l.Chains)) {
		c := l.Chains[id]
		w.Chains = append(w.Chains, chainJSON{ID: id, Activation: c.Activation, Genesis: hex.EncodeToString([]byte(c.Genesis))})
	}
	return json.Marshal(w)
}

// UnmarshalJSON inverts MarshalJSON and validates the result.
func (l *Layout) UnmarshalJSON(b []byte) error {
	var w layoutJSON
	if e := json.Unmarshal(b, &w); e != nil {
		return e
	}
	p, e := hex.DecodeString(w.Platform)
	if e != nil || len(p) != HashSize {
		return fmt.Errorf("shard layout: platform must be %d hex bytes", HashSize)
	}
	out := Layout{Shard: w.Shard, Delay: w.Delay, PairMessages: w.PairMessages, Chains: map[uint64]Chain{}}
	copy(out.Platform[:], p)
	for _, c := range w.Chains {
		id, e := hex.DecodeString(c.Genesis)
		if e != nil {
			return fmt.Errorf("shard layout: genesis must be hex")
		}
		if _, dup := out.Chains[c.ID]; dup {
			return fmt.Errorf("shard layout: shard %d listed twice", c.ID)
		}
		out.Chains[c.ID] = Chain{Activation: c.Activation, Genesis: core.ID(id)}
	}
	if e := out.Validate(); e != nil {
		return e
	}
	*l = out
	return nil
}
