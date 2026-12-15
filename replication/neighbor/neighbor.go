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
	"errors"
	"fmt"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

var (
	// ErrUnavailable marks neighbor data that is not obtainable yet: timeout,
	// 404, missing page, source not synced. Retry later or elsewhere; never
	// reject a block because of it.
	ErrUnavailable = shardcap.ErrUnavailable
	// ErrProvider marks a response contradicting verified commitments. The
	// response is dropped and the provider demoted; the block itself is not
	// judged by it.
	ErrProvider = errors.New("neighbor provider returned invalid data")
	// ErrSafetyHalt reports two conflicting finality checkpoints of one
	// neighbor (consensus.md §6.2 SafetyHalt): that shard broke its fault
	// bound and nothing depending on it may proceed.
	ErrSafetyHalt = errors.New("neighbor finality conflict")
)

// Header and Score are the cap/shard neighbor contract types.
type (
	Header   = shardcap.NeighborHeader
	Score    = shardcap.NeighborScore
	Verifier = shardcap.NeighborVerifier
)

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
	// on one chain. finalBy is the header whose finality record proved it.
	final, finalBy Header
	halted         error
	// conflict holds the two headers whose finality records contradict each
	// other once halted (consensus.md §6.2 SafetyHalt evidence).
	conflict [2]Header
	// leaves are the known headers without known children.
	leaves map[core.ID]bool
	// deps are the dependency-evidence chains (S5.6): verified headers of
	// shards this neighbor references, learned through this neighbor. Above
	// the finality checkpoint, a header whose reference into a dependency
	// chain is not canonical there, and every descendant, is dependency
	// invalid and never selected. Without such evidence the choice is the
	// plain score (no unproven switch to a lower head). valid memoizes it
	// until a dependency chain changes its canonical chain.
	deps  map[uint32]*chain
	valid map[core.ID]bool
	// via is the neighbor whose choice this dependency chain feeds; it is
	// set only on dependency chains.
	via *chain
	// self and local are the local shard and its canonical block IDs by
	// local height, refreshed each prefetch round (Sync.SetLocal): a header
	// whose reference to self differs from the local canonical block at the
	// referenced height is dependency invalid too (the local chain is the
	// strongest evidence about itself). refHeight maps a header to the
	// local height it references.
	self      uint32
	local     map[uint64]core.ID
	refHeight func(Header) (uint64, bool)
	// clash is the lowest finalized header found referencing a local block
	// other than the local canonical one (Sync.Conflicts).
	clash *DependencyConflict
}

func newChain(g Header) *chain {
	return &chain{shard: g.Shard, genesis: g, headers: map[core.ID]Header{g.ID: g}, best: g.ID, final: g, finalBy: g,
		leaves: map[core.ID]bool{g.ID: true}}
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
	c.leaves[h.ID] = true
	delete(c.leaves, h.Parent)
	if h.Finalized > 0 || h.FinalizedID != "" {
		f, ok := c.ancestor(h.ID, h.Finalized)
		if !ok || f.ID != h.FinalizedID {
			delete(c.headers, h.ID)
			delete(c.leaves, h.ID)
			c.leaves[h.Parent] = true
			return false, fmt.Errorf("neighbor %d: header %x finalizes a block outside its chain", c.shard, h.ID)
		}
		switch {
		case f.Height > c.final.Height:
			if !c.descends(f.ID, c.final) {
				return false, c.halt(h, f)
			}
			// Validity is judged above the checkpoint only.
			c.final, c.finalBy, c.valid = f, h, nil
		case !c.descends(c.final.ID, f):
			return false, c.halt(h, f)
		}
	}
	return c.choose(h), nil
}

// halt records that header by finalizes f, contradicting the checkpoint
// proved earlier, and stops the chain: nothing may depend on it any more.
func (c *chain) halt(by, f Header) error {
	c.halted = fmt.Errorf("%w: shard %d finalized %x at %d and %x at %d", ErrSafetyHalt, c.shard, c.final.ID, c.final.Height, f.ID, f.Height)
	c.conflict = [2]Header{c.finalBy.Clone(), by.Clone()}
	return c.halted
}

func better(a, b Header) bool {
	return b.Score.Less(a.Score) || (a.Score == b.Score && a.ID < b.ID)
}

// choose re-selects the best head among headers descending from the final
// checkpoint (a canonical chain never drops a finalized block). Only the new
// header can beat a best head that still descends from the checkpoint.
func (c *chain) choose(added Header) bool {
	if c.evidenced() {
		return c.rechoose()
	}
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

// rechoose selects the best dependency-valid head descending from the
// finality checkpoint, from scratch: on every leaf, the highest valid
// ancestor (invalidity is inherited, so it is the first valid one going
// down). It is a function of the header sets only, so arrival order,
// duplicates and a replay give the same choice.
func (c *chain) rechoose() bool {
	best := c.final
	for id := range c.leaves {
		h := c.headers[id]
		for h.Height > c.final.Height && !c.depValid(h) {
			h = c.headers[h.Parent]
		}
		if c.descends(h.ID, c.final) && better(h, best) {
			best = h
		}
	}
	if best.ID == c.best {
		return false
	}
	c.best, c.canon = best.ID, nil
	return true
}

// depValid reports whether no header from the finality checkpoint up to h
// references a block its dependency chain has verified as non-canonical.
// The checkpoint and everything below it are never judged: evidence does
// not lower finality.
func (c *chain) depValid(h Header) bool {
	if !c.evidenced() || h.Height <= c.final.Height {
		return true
	}
	if c.valid == nil {
		c.valid = map[core.ID]bool{}
	}
	var path []Header
	ok := true
	for x := h; ; {
		if x.Height <= c.final.Height {
			break
		}
		if v, known := c.valid[x.ID]; known {
			ok = v
			break
		}
		path = append(path, x)
		p, known := c.headers[x.Parent]
		if !known {
			break
		}
		x = p
	}
	for i := len(path) - 1; i >= 0; i-- {
		ok = ok && c.refsCanonical(path[i])
		c.valid[path[i].ID] = ok
	}
	return ok
}

// evidenced reports whether the choice uses dependency evidence (S5.6).
func (c *chain) evidenced() bool { return len(c.deps) > 0 || c.local != nil }

// refsCanonical reports whether every reference of h into a dependency
// chain or the local chain is canonical there or unknown (no evidence).
func (c *chain) refsCanonical(h Header) bool {
	if r, ok := h.Refs[c.self]; ok && c.local != nil {
		if lh, ok := c.refHeight(h); ok {
			if id, has := c.local[lh]; has && id != r {
				return false
			}
		}
	}
	for shard, d := range c.deps {
		r, ok := h.Refs[shard]
		if !ok {
			continue
		}
		rh, known := d.headers[r]
		if !known {
			continue
		}
		if got, ok := d.canonical(rh.Height); !ok || got != r {
			return false
		}
	}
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

// fork returns the height of the lowest ancestor of known header id that is
// not canonical; false when id itself is canonical. Genesis always is.
func (c *chain) fork(id core.ID) (uint64, bool) {
	h := c.headers[id]
	if got, ok := c.canonical(h.Height); ok && got == id {
		return 0, false
	}
	for {
		p := c.headers[h.Parent]
		if got, ok := c.canonical(p.Height); ok && got == p.ID {
			return h.Height, true
		}
		h = p
	}
}

// support counts the distinct signers of the canonical blocks from id up to
// the canonical head (S5x non-root finality: id and its same-branch
// descendants). A block off the canonical chain has no support.
func (c *chain) support(id core.ID) int {
	h, ok := c.headers[id]
	if !ok {
		return 0
	}
	if got, ok := c.canonical(h.Height); !ok || got != id {
		return 0
	}
	seen := map[core.ID]bool{}
	for x := c.headers[c.best]; ; x = c.headers[x.Parent] {
		if x.Signer != "" {
			seen[x.Signer] = true
		}
		if x.ID == id || x.Height == 0 {
			break
		}
	}
	return len(seen)
}

// replaceable reports whether a known header that is not canonical may still
// become canonical: only blocks descending from the finality checkpoint can.
// Others are permanently invalid as references (consensus.md §4).
func (c *chain) replaceable(id core.ID) bool {
	return c.descends(id, c.final)
}

// finalized reports whether id is at or below the highest finality
// checkpoint: a verified header chain from id to a header whose verified
// finality record covers id (consensus.md §7).
func (c *chain) finalized(id core.ID) bool {
	h, ok := c.headers[id]
	return ok && c.descends(c.final.ID, h)
}
