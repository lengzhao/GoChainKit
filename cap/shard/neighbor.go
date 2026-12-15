package shard

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/lengzhao/GoChainKit/core"
)

// Neighbor data contract (cross-shard.md D10, consensus.md §7): protocols
// verify and serve neighbor headers and lists; replication/neighbor fetches,
// selects, caches and archives them without knowing the encoding.

// NeighborScore orders competing neighbor heads (consensus.md §4): justified
// height, then view, then height; equal scores prefer the smaller block ID.
type NeighborScore struct {
	Justified, View, Height uint64
}

// Less reports s < o.
func (s NeighborScore) Less(o NeighborScore) bool {
	if s.Justified != o.Justified {
		return s.Justified < o.Justified
	}
	if s.View != o.View {
		return s.View < o.View
	}
	return s.Height < o.Height
}

// NeighborHeader is the protocol-neutral view of one verified neighbor block
// header. Raw is the material the verifier accepted; archives keep and serve
// exactly these bytes.
type NeighborHeader struct {
	Shard  uint32
	ID     core.ID
	Parent core.ID
	Height uint64 // local height of Shard
	Score  NeighborScore
	// Finalized is the checkpoint this header's verified finality record
	// claims; zero height and empty ID when it claims none.
	Finalized   uint64
	FinalizedID core.ID
	// Signer is the member that signed (produced) this block; empty for an
	// unsigned block. Non-root finality counts distinct signers (S5x).
	Signer core.ID
	// Epoch is the pre-authorized member-set epoch that produced this
	// height (S5x handover; 0 without a schedule). Support never mixes
	// signers of different epochs.
	Epoch uint32
	// Claim and ClaimID are the signer's declaration of this shard's final
	// prefix (S5.9): a strict ancestor on this header's chain. A child
	// confirms its parent anchor only from enough same-epoch declarations;
	// a single one proves nothing. Zero when the header declares none.
	Claim   uint64
	ClaimID core.ID
	// Out maps each next hop this block commits a list to onto the list's
	// out root. A next hop missing here has no list in this block.
	Out map[uint32][]byte
	// Refs maps each neighbor this block references onto the referenced
	// block ID (protocol.md 双向校验 reads it back).
	Refs map[uint32]core.ID
	Raw  []byte
}

// Clone deep-copies h.
func (h NeighborHeader) Clone() NeighborHeader {
	out := h
	out.Raw = bytes.Clone(h.Raw)
	out.Out = make(map[uint32][]byte, len(h.Out))
	for k, v := range h.Out {
		out.Out[k] = bytes.Clone(v)
	}
	if h.Refs != nil {
		out.Refs = make(map[uint32]core.ID, len(h.Refs))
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
	Genesis(shard uint32) (NeighborHeader, error)
	// Link decodes raw only far enough to return its block ID and claimed
	// parent ID, without verifying anything.
	Link(shard uint32, raw []byte) (id, parent core.ID, err error)
	// Verify decodes raw as a header of shard and checks it against its
	// verified parent: identity binding, height and parent link, proposer
	// signature and schedule, view and timeout rules, finality certificate
	// and link structure.
	Verify(ctx context.Context, shard uint32, raw []byte, parent NeighborHeader) (NeighborHeader, error)
	// OutRoot validates every encoded envelope of the list h sends to
	// nextHop and returns the list's root.
	OutRoot(h NeighborHeader, nextHop uint32, items [][]byte) ([]byte, error)
}

// NeighborCodec is implemented by protocols that serve their own blocks to
// neighbor shards: the raw header material a NeighborVerifier accepts and the
// complete encoded list a block sends to nextHop.
type NeighborCodec interface {
	NeighborHeader(b core.Block) (raw []byte, height uint64, err error)
	// NeighborList wraps core.ErrNotFound when the block has no edge to
	// nextHop.
	NeighborList(ctx context.Context, chain core.ChainStore, b core.Block, nextHop uint32) ([][]byte, error)
}

// layoutJSON is the plugin-configuration form of a Layout: IDs in hex.
type layoutJSON struct {
	Platform     string   `json:"platform"`
	Shard        uint32   `json:"shard"`
	Delay        uint64   `json:"delay"`
	PairMessages uint64   `json:"pairMessages"`
	Activation   []uint64 `json:"activation"`
	Genesis      []string `json:"genesis"`
}

// MarshalJSON encodes l with hex platform and genesis IDs.
func (l Layout) MarshalJSON() ([]byte, error) {
	w := layoutJSON{Platform: hex.EncodeToString(l.Platform[:]), Shard: l.Shard, Delay: l.Delay, PairMessages: l.PairMessages, Activation: l.Activation, Genesis: []string{}}
	for _, g := range l.Genesis {
		w.Genesis = append(w.Genesis, hex.EncodeToString([]byte(g)))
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
	out := Layout{Shard: w.Shard, Delay: w.Delay, PairMessages: w.PairMessages, Activation: w.Activation}
	copy(out.Platform[:], p)
	for _, g := range w.Genesis {
		id, e := hex.DecodeString(g)
		if e != nil {
			return fmt.Errorf("shard layout: genesis must be hex")
		}
		out.Genesis = append(out.Genesis, core.ID(id))
	}
	if e := out.Validate(); e != nil {
		return e
	}
	*l = out
	return nil
}

// Support accumulates the distinct signers of a block and its same-branch
// descendants, kept apart per member-set epoch (S5x non-root finality).
type Support map[uint32]map[core.ID]bool

// Add records a signer of the given epoch; unsigned blocks add nothing.
func (s Support) Add(epoch uint32, signer core.ID) {
	if signer == "" {
		return
	}
	if s[epoch] == nil {
		s[epoch] = map[core.ID]bool{}
	}
	s[epoch][signer] = true
}

// Met reports whether a block produced in epoch is supported: a single epoch
// at or after it holds need distinct signers. need is one majority for all
// epochs, so the member-set schedule must keep every set the same size. Epochs are never summed, so an
// old and a new member set cannot pool signatures, and a later
// pre-authorized set may cover the old set's tail.
func (s Support) Met(epoch uint32, need int) bool {
	for e, signers := range s {
		if e >= epoch && len(signers) >= need {
			return true
		}
	}
	return false
}
