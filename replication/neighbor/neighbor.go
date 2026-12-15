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
	"slices"
	"strings"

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

	// S5.6 experiment (off unless majority > 0 or local is set): the choice
	// above the finality checkpoint uses only the neighbor's own signatures
	// and the local chain, never a third shard. See rechoose.
	majority int
	// descent (S5.10) replaces the pairwise preference with the candidate
	// set descent shared with the shard's own fork choice
	// (shard.MajorityDescent); majority 0 then means score only.
	descent bool
	leaves  map[core.ID]bool // known headers without known children
	valid   map[core.ID]bool // memo of localValid, reset when local changes
	// self and local are the local shard and its canonical block IDs by
	// local height (Sync.SetLocal); refHeight maps a header to the local
	// height it references.
	self      uint32
	local     map[uint64]core.ID
	refHeight func(Header) (uint64, bool)
	// anchor is the block of this neighbor that the local finalized chain
	// references (Sync.SetAnchors): when self is the neighbor's direct
	// parent, its finalized reference is the neighbor's anchor and the
	// choice obeys it like a checkpoint. Empty without one.
	anchor core.ID
	// clash, split and astray are the current alerts (Sync.Conflicts).
	clash, split, astray *DependencyConflict
}

// Conflict kinds (Sync.Conflicts).
const (
	// FinalizedDroppedRef: a header at or below the neighbor's checkpoint
	// references a local block the local chain no longer has.
	FinalizedDroppedRef = "finalized-dropped-ref"
	// DoubleMajority: two branches of the neighbor above its checkpoint each
	// carry a signer majority; the one whose blocks reach it at the lower
	// height is selected (a property of the headers, not of arrival order).
	DoubleMajority = "double-majority"
	// AnchorConflict: the local finalized chain references a block of the
	// neighbor that is not on the neighbor's verified finalized chain.
	AnchorConflict = "anchor-conflict"
)

// DependencyConflict is an S5.6 alert about one neighbor. Header is the
// selected (or finalized) side, Other the competing branch head, Local the
// local canonical block a finalized reference contradicts.
type DependencyConflict struct {
	Shard  uint32
	Kind   string
	Header Header
	Other  Header
	Local  core.ID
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
	if h.ClaimID != "" {
		// A declaration names a strict ancestor on the header's own chain
		// (S5.9); anything else is not a valid header of that shard.
		if a, ok := c.ancestor(h.Parent, h.Claim); h.Claim == 0 || h.Claim >= h.Height || !ok || a.ID != h.ClaimID {
			return false, fmt.Errorf("neighbor %d: header %x declares a block outside its chain", c.shard, h.ID)
		}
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

// evidenced reports whether the S5.6 choice is on.
func (c *chain) evidenced() bool {
	return c.descent || c.majority > 0 || c.local != nil || c.anchor != ""
}

// rechoose is the S5.6 choice, from scratch over the header set (so arrival
// order, duplicates and a replay give the same result):
//   - local evidence: above the checkpoint, a header referencing a local
//     block other than the local canonical one at that height is invalid
//     with its descendants; each leaf contributes its highest valid
//     ancestor;
//   - anchor: when the local finalized chain references a block of the
//     neighbor (self is its direct parent), only branches through that
//     block are candidates, like a checkpoint;
//   - signer majority (safe choice without an anchor): between two
//     candidates, the branch whose part above their fork point reaches a
//     majority of distinct signers wins, and if both do, the one whose
//     blocks reach it at the lower height. Both are properties of the
//     verified headers, never of arrival order, so nodes that saw the
//     branches in any order converge once they hold the same headers. A
//     shorter branch replaces a longer one only on a direct signer majority
//     the longer lacks (no lower head without evidence); a rebuild that
//     gains its majority above heights the old majority already signed does
//     not displace that history (DoubleMajority alerts);
//   - otherwise the score, then the ID, as without S5.6.
func (c *chain) rechoose() bool {
	// The floor is the neighbor's own checkpoint, raised to the anchor the
	// local finalized chain gives it when that extends the checkpoint.
	floor := c.final
	c.astray = nil
	if a, ok := c.headers[c.anchor]; ok && c.anchor != "" {
		switch {
		case c.descends(a.ID, c.final):
			floor = a
		case !c.descends(c.final.ID, a):
			c.astray = &DependencyConflict{Shard: c.shard, Kind: AnchorConflict, Header: a.Clone(), Other: c.final.Clone()}
		}
	}
	var cands []Header
	seen := map[core.ID]bool{}
	for id := range c.leaves {
		h := c.headers[id]
		for h.Height > floor.Height && !c.localValid(h) {
			h = c.headers[h.Parent]
		}
		if !seen[h.ID] && c.descends(h.ID, floor) {
			seen[h.ID] = true
			cands = append(cands, h)
		}
	}
	if len(cands) == 0 {
		cands = []Header{floor}
	}
	slices.SortFunc(cands, func(a, b Header) int { return strings.Compare(string(a.ID), string(b.ID)) })
	best := cands[0]
	if c.descent {
		ids := make([]core.ID, len(cands))
		for i, h := range cands {
			ids[i] = h.ID
		}
		best = c.headers[shardcap.MajorityDescent(floor.ID, ids, c.descentNode, c.majority)]
	} else {
		for _, h := range cands[1:] {
			if c.prefer(h, best) {
				best = h
			}
		}
	}
	c.split = nil
	for _, h := range cands {
		if c.majority == 0 || c.descends(best.ID, h) {
			continue
		}
		f := c.forkHeight(h, best)
		if c.majorityAt(h, f) > 0 && c.majorityAt(best, f) > 0 {
			c.split = &DependencyConflict{Shard: c.shard, Kind: DoubleMajority, Header: best.Clone(), Other: h.Clone()}
			break
		}
	}
	if best.ID == c.best {
		return false
	}
	c.best, c.canon = best.ID, nil
	return true
}

// descentNode maps a known header onto the shared descent tree.
func (c *chain) descentNode(id core.ID) (shardcap.DescentNode, bool) {
	h, ok := c.headers[id]
	if !ok {
		return shardcap.DescentNode{}, false
	}
	return shardcap.DescentNode{ID: h.ID, Parent: h.Parent, Height: h.Height, Score: h.Score, Signer: h.Signer, Epoch: h.Epoch}, true
}

// prefer reports whether a beats b (rechoose).
func (c *chain) prefer(a, b Header) bool {
	if c.majority > 0 {
		f := c.forkHeight(a, b)
		ma, mb := c.majorityAt(a, f), c.majorityAt(b, f)
		switch {
		case ma > 0 && (mb == 0 || ma < mb):
			return true
		case mb > 0 && (ma == 0 || mb < ma):
			return false
		}
	}
	return better(a, b)
}

// forkHeight is the height of the common ancestor of two known headers.
func (c *chain) forkHeight(a, b Header) uint64 {
	for a.ID != b.ID {
		if a.Height >= b.Height {
			a = c.headers[a.Parent]
		} else {
			b = c.headers[b.Parent]
		}
	}
	return a.Height
}

// majorityAt is the height at which the blocks above fork up to h first
// carry c.majority distinct signers of one member-set epoch, 0 if they never
// do. Signers of different epochs are never added up: three of the old set
// and three of the new one are no majority of either.
func (c *chain) majorityAt(h Header, fork uint64) uint64 {
	if c.majority == 0 || h.Height <= fork {
		return 0
	}
	path := make([]Header, 0, h.Height-fork)
	for x := h; x.Height > fork; x = c.headers[x.Parent] {
		path = append(path, x)
	}
	seen := map[uint32]map[core.ID]bool{}
	for i := len(path) - 1; i >= 0; i-- {
		x := path[i]
		if x.Signer == "" {
			continue
		}
		if seen[x.Epoch] == nil {
			seen[x.Epoch] = map[core.ID]bool{}
		}
		seen[x.Epoch][x.Signer] = true
		if len(seen[x.Epoch]) >= c.majority {
			return x.Height
		}
	}
	return 0
}

// localValid reports whether no header from the checkpoint up to h
// references a local block other than the local canonical one. The
// checkpoint and below are never judged: evidence does not lower finality.
func (c *chain) localValid(h Header) bool {
	if c.local == nil || h.Height <= c.final.Height {
		return true
	}
	if c.valid == nil {
		c.valid = map[core.ID]bool{}
	}
	var path []Header
	ok := true
	for x := h; x.Height > c.final.Height; {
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
		ok = ok && c.refLocal(path[i])
		c.valid[path[i].ID] = ok
	}
	return ok
}

// refLocal reports whether h's reference to self, if any, is the local
// canonical block at that height or beyond the local head (no evidence).
func (c *chain) refLocal(h Header) bool {
	r, ok := h.Refs[c.self]
	if !ok || c.refHeight == nil {
		return true
	}
	lh, ok := c.refHeight(h)
	if !ok {
		return true
	}
	id, has := c.local[lh]
	return !has || id == r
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

// supported reports whether the canonical block id has need distinct
// signers of one epoch at or after its own among the canonical blocks from
// id up to the canonical head (S5x non-root finality: id and its same-branch
// descendants; shardcap.Support). A block off the canonical chain has none.
func (c *chain) supported(id core.ID, need int) bool {
	h, ok := c.headers[id]
	if !ok {
		return false
	}
	if got, ok := c.canonical(h.Height); !ok || got != id {
		return false
	}
	s := shardcap.Support{}
	for x := c.headers[c.best]; ; x = c.headers[x.Parent] {
		s.Add(x.Epoch, x.Signer)
		if x.ID == id || x.Height == 0 {
			break
		}
	}
	return s.Met(h.Epoch, need)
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

// declaredTop returns the highest canonical height covered by need distinct
// same-epoch declarations on the canonical branch (S5.9 D(P)), or false when
// none reaches above floor. A declaration is a signed header's claim; it names
// a strict ancestor on the header's chain, so a claim reaching h sits on a
// header above h on this branch and covers the exact canonical block at h.
// Claims at different heights merge on their common prefix (each signer
// counts once, with its highest claim); unsigned headers count nothing;
// epochs never pool. A claim of an epoch-e signer names a block produced in
// e or earlier, so a later epoch may cover an earlier epoch's tail. The walk
// stops where no lower header can raise the result.
func (c *chain) declaredTop(need int, floor uint64) (Header, bool) {
	if need <= 0 {
		return Header{}, false
	}
	best := map[uint32]map[core.ID]uint64{}
	top, found := floor, false
	for x := c.headers[c.best]; x.Height > top+1; x = c.headers[x.Parent] {
		if x.Signer == "" || x.ClaimID == "" || x.Claim <= top {
			continue
		}
		m := best[x.Epoch]
		if m == nil {
			m = map[core.ID]uint64{}
			best[x.Epoch] = m
		}
		if x.Claim <= m[x.Signer] {
			continue
		}
		m[x.Signer] = x.Claim
		if len(m) < need {
			continue
		}
		cl := make([]uint64, 0, len(m))
		for _, v := range m {
			cl = append(cl, v)
		}
		slices.Sort(cl)
		if h := cl[len(cl)-need]; h > top {
			top, found = h, true
		}
	}
	if !found {
		return Header{}, false
	}
	id, ok := c.canonical(top)
	if !ok {
		return Header{}, false
	}
	return c.headers[id], true
}
