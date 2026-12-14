// Package neighbor fetches, verifies and archives the neighbor-shard data a
// shard needs for its fixed-delay references (docs/sharding/cross-shard.md
// D10, consensus.md §7): verified neighbor headers, the neighbor's canonical
// chain chosen locally by score, finality evidence, and the complete message
// list each referenced block sends to this shard.
//
// The package never trusts a single response. Heights only discover
// candidates; blocks are then read by hash, verified against their verified
// parent and selected by the protocol's score. Lists are reassembled from
// pages bound to one block and direction and recomputed against the out root
// of that block before they are cached, archived or handed to execution. A
// missing or late answer is ErrUnavailable (wait and retry), never an empty
// list. The sync module does not sign, send transactions or decide credits.
package neighbor

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/core"
)

var (
	// ErrUnavailable marks neighbor data that is not obtainable yet: timeout,
	// 404, missing page, source not synced. Retry later or elsewhere; never
	// reject a block because of it.
	ErrUnavailable = errors.New("neighbor data unavailable")
	// ErrProvider marks a response contradicting verified commitments. The
	// response is dropped and the provider demoted; the block itself is not
	// judged by it.
	ErrProvider = errors.New("neighbor provider returned invalid data")
	// ErrSafetyHalt reports two conflicting finality checkpoints of one
	// neighbor (consensus.md §6.2 SafetyHalt): that shard broke its fault
	// bound and nothing depending on it may proceed.
	ErrSafetyHalt = errors.New("neighbor finality conflict")
)

// Score orders competing neighbor heads (consensus.md §4): justified height,
// then view, then height; equal scores prefer the smaller block ID.
type Score struct {
	Justified, View, Height uint64
}

func (s Score) less(o Score) bool {
	if s.Justified != o.Justified {
		return s.Justified < o.Justified
	}
	if s.View != o.View {
		return s.View < o.View
	}
	return s.Height < o.Height
}

// Header is the protocol-neutral view of one verified neighbor block header.
// Raw is the material the Verifier accepted; it is what the archive keeps and
// what an archive node serves again.
type Header struct {
	Shard  uint32
	ID     core.ID
	Parent core.ID
	Height uint64 // local height of Shard
	Score  Score
	// Finalized is the checkpoint this header's (verified) finality record
	// claims; zero height and empty ID when it claims none.
	Finalized   uint64
	FinalizedID core.ID
	// Out maps each next hop this block commits a message list to onto the
	// list's out root. A next hop missing here has no list in this block.
	Out map[uint32][]byte
	Raw []byte
}

func (h Header) clone() Header {
	out := h
	out.Raw = bytes.Clone(h.Raw)
	out.Out = make(map[uint32][]byte, len(h.Out))
	for k, v := range h.Out {
		out.Out[k] = bytes.Clone(v)
	}
	return out
}

// Verifier is the protocol side: it decodes and checks neighbor material
// against the platform manifest only (consensus.md §7). Implementations live
// with the protocol's rules.
type Verifier interface {
	// Genesis returns the trusted genesis header of shard.
	Genesis(shard uint32) (Header, error)
	// Verify decodes raw as a header of shard and checks it against its
	// verified parent: identity binding, height and parent link, proposer
	// signature, timeout certificate, timestamp, finality certificate and
	// the protocol's reference rules. The caller finds parent through Link.
	Verify(ctx context.Context, shard uint32, raw []byte, parent Header) (Header, error)
	// Link decodes raw only far enough to return its block ID and claimed
	// parent ID, without verifying anything.
	Link(shard uint32, raw []byte) (id, parent core.ID, err error)
	// OutRoot validates every encoded envelope of the list h sends to
	// nextHop and returns the list's root.
	OutRoot(h Header, nextHop uint32, items [][]byte) ([]byte, error)
}

// chain is the verified header tree of one neighbor shard with its locally
// selected canonical chain. Contents are keyed by block ID; only the
// canonical mapping changes on a reorg.
type chain struct {
	shard   uint32
	genesis Header
	headers map[core.ID]Header
	best    core.ID
	canon   []core.ID // canon[i] is the canonical ID at height i; nil when stale
	// final is the highest finality checkpoint seen; all checkpoints must lie
	// on one chain.
	final  Header
	halted error
}

func newChain(g Header) *chain {
	return &chain{shard: g.Shard, genesis: g, headers: map[core.ID]Header{g.ID: g}, best: g.ID, final: g}
}

// ancestor returns the ancestor of id at height, false if unknown.
func (c *chain) ancestor(id core.ID, height uint64) (Header, bool) {
	h, ok := c.headers[id]
	for ok && h.Height > height {
		h, ok = c.headers[h.Parent]
	}
	return h, ok && h.Height == height
}

func (c *chain) descends(id core.ID, from Header) bool {
	a, ok := c.ancestor(id, from.Height)
	return ok && a.ID == from.ID
}

// add inserts a header whose parent is already known. It reports whether the
// canonical head changed.
func (c *chain) add(h Header) (bool, error) {
	if c.halted != nil {
		return false, c.halted
	}
	if _, dup := c.headers[h.ID]; dup {
		return false, nil
	}
	p, ok := c.headers[h.Parent]
	if !ok || p.Height+1 != h.Height {
		return false, fmt.Errorf("neighbor %d: header %x does not extend a known parent", c.shard, h.ID)
	}
	c.headers[h.ID] = h
	if h.Finalized > 0 || h.FinalizedID != "" {
		f, ok := c.ancestor(h.ID, h.Finalized)
		if !ok || f.ID != h.FinalizedID {
			delete(c.headers, h.ID)
			return false, fmt.Errorf("neighbor %d: header %x finalizes a block outside its chain", c.shard, h.ID)
		}
		switch {
		case f.Height > c.final.Height:
			if !c.descends(f.ID, c.final) {
				c.halted = fmt.Errorf("%w: shard %d finalized %x at %d and %x at %d", ErrSafetyHalt, c.shard, c.final.ID, c.final.Height, f.ID, f.Height)
				return false, c.halted
			}
			c.final = f
		case !c.descends(c.final.ID, f):
			c.halted = fmt.Errorf("%w: shard %d finalized %x at %d and %x at %d", ErrSafetyHalt, c.shard, c.final.ID, c.final.Height, f.ID, f.Height)
			return false, c.halted
		}
	}
	return c.choose(h), nil
}

func better(a, b Header) bool {
	return b.Score.less(a.Score) || (a.Score == b.Score && a.ID < b.ID)
}

// choose re-selects the best head among headers descending from the final
// checkpoint (a canonical chain never drops a finalized block). Only the new
// header can beat a best head that still descends from the checkpoint.
func (c *chain) choose(added Header) bool {
	best := c.headers[c.best]
	if c.descends(best.ID, c.final) {
		if c.descends(added.ID, c.final) && better(added, best) {
			best = added
		}
	} else {
		best = c.final
		for _, h := range c.headers {
			if c.descends(h.ID, c.final) && better(h, best) {
				best = h
			}
		}
	}
	if best.ID == c.best {
		return false
	}
	c.best, c.canon = best.ID, nil
	return true
}

func (c *chain) head() Header { return c.headers[c.best] }

// canonical returns the canonical ID at local height, false above the head.
func (c *chain) canonical(height uint64) (core.ID, bool) {
	if c.canon == nil {
		h := c.headers[c.best]
		c.canon = make([]core.ID, h.Height+1)
		for {
			c.canon[h.Height] = h.ID
			if h.Height == 0 {
				break
			}
			h = c.headers[h.Parent]
		}
	}
	if height >= uint64(len(c.canon)) {
		return "", false
	}
	return c.canon[height], true
}

// finalized reports whether id is at or below the highest finality
// checkpoint: a verified header chain from id to a header whose verified
// finality record covers id (consensus.md §7).
func (c *chain) finalized(id core.ID) bool {
	h, ok := c.headers[id]
	return ok && c.descends(c.final.ID, h)
}
