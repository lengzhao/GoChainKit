package poa

// S5x phase 2 experiment (not part of the default protocol): the root shard
// finalizes with its normal block signatures instead of vote messages.
//
// Rounds and phases follow the height: with n members, round r covers the
// R = 2n heights [r·R, (r+1)·R); its first n heights are the prepare phase,
// the last n the commit phase. The round's target T is the block just before
// the round (the parent of its first block), so every block of the round on
// one chain shares T.
//
// Every block's producer signature is that member's vote, and the block's
// finality field says whether it votes. The field also carries the round's
// tally as bitmaps over the ordered member set, so the state is a pure
// function of the parent's state and this header:
//   - a voting block in the prepare phase adds its producer to Prepares;
//   - a voting block in the commit phase needs |Prepares| >= Q (the prepare
//     proof P(T, r) is on its own chain) and adds its producer to Commits;
//   - |Prepares| >= Q justifies T (round r); |Commits| >= Q finalizes T.
// A new round starts with empty bitmaps. Locks (who may vote) are enforced
// by honest members (BlockVoter), not by validation: like vote locks, they
// protect a member's own signatures.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/bits"
	"sync"
	"sync/atomic"

	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("protocol/composed/poa/choice-bs2p", NewBlockVotes) }

// BlockFinality is Header.Finality under BlockVotes.
type BlockFinality struct {
	Round             uint64
	Target            Checkpoint
	Prepares, Commits []byte
	Vote              bool
	Justified         Checkpoint
	JRound            uint64
	Finalized         Checkpoint
}

// BlockVotes is the experimental FinalityChoice.
type BlockVotes struct {
	deps ChoiceDeps
	id   string
	mu   sync.Mutex
	// intent maps a parent block ID to whether this node's next block on it
	// votes (set by BlockVoter).
	intent map[string]bool
	self   []byte
	// decide, set by BlockVoter, decides on a parent with no recorded intent
	// (a block that just arrived, such as a late fill, and is built on at
	// once); it persists the voter's lock before the block is signed.
	decide func(context.Context, core.ID) (bool, error)
	// noLMD turns the S5.8 majority step off (comparison runs only).
	noLMD bool
	// lmdCalls and lmdBlocks count majority comparisons and the blocks
	// they read (S5.8 cost evidence).
	lmdCalls, lmdBlocks atomic.Int64
}

func NewBlockVotes(_ ChoiceConfig, d ChoiceDeps) (*BlockVotes, error) {
	if d.Members == nil || d.Verifier == nil || d.Members.Identity() == "" {
		return nil, fmt.Errorf("block votes: members and verifier required")
	}
	h := sha256.Sum256(append([]byte("gochainkit/poa/block-votes/s5x/v1\x00"), []byte(d.Members.Identity())...))
	return &BlockVotes{deps: d, id: "finalized-justified-lmd-view-height-id/block-votes/s5x/v2/" + hex.EncodeToString(h[:]), intent: map[string]bool{}}, nil
}

func (c *BlockVotes) ID() string { return c.id }

func (c *BlockVotes) members(ctx context.Context, anchor core.ID) ([]valcap.Member, error) {
	s, e := c.deps.Members.Members(ctx, anchorBlock(anchor))
	if e != nil {
		return nil, e
	}
	if s.Anchor != anchor || len(s.Members) == 0 {
		return nil, fmt.Errorf("invalid membership anchor/set")
	}
	return s.Members, nil
}

// BlockVotesState decodes the finality field; genesis is round 0 targeting
// itself, justified and final.
func BlockVotesState(e composed.Envelope) (BlockFinality, error) {
	if len(e.Header.Finality) == 0 {
		if e.Header.Height != 0 {
			return BlockFinality{}, fmt.Errorf("missing finality field")
		}
		g := checkpointOf(e)
		return BlockFinality{Target: g, Justified: g, Finalized: g}, nil
	}
	var f BlockFinality
	if e := jsoncodec.Canonical(e.Header.Finality, &f); e != nil {
		return BlockFinality{}, fmt.Errorf("finality field: %w", e)
	}
	return f, nil
}

func popcount(b []byte) int {
	n := 0
	for _, x := range b {
		n += bits.OnesCount8(x)
	}
	return n
}

// Phase reports a height's round and whether it is in the prepare phase.
func Phase(height uint64, n int) (round uint64, prepare bool) {
	r := uint64(2 * n)
	return height / r, height%r < uint64(n)
}

// nextBlock derives the child state of parent for a block at height h by
// member index idx (of n) that votes or not.
func nextBlock(parent composed.Envelope, h uint64, idx, n int, vote bool) (BlockFinality, error) {
	pf, e := BlockVotesState(parent)
	if e != nil {
		return BlockFinality{}, e
	}
	if idx < 0 || idx >= n {
		return BlockFinality{}, fmt.Errorf("producer outside the member set")
	}
	round, prepare := Phase(h, n)
	out := BlockFinality{Round: round, Target: pf.Target, Justified: pf.Justified, JRound: pf.JRound, Finalized: pf.Finalized,
		Prepares: bytes.Clone(pf.Prepares), Commits: bytes.Clone(pf.Commits), Vote: vote}
	if parent.Header.Height == 0 || round != pf.Round {
		out.Target = checkpointOf(parent)
		out.Prepares, out.Commits = make([]byte, (n+7)/8), make([]byte, (n+7)/8)
	}
	if len(out.Prepares) != (n+7)/8 || len(out.Commits) != (n+7)/8 {
		return BlockFinality{}, fmt.Errorf("tally size mismatch")
	}
	q := Quorum(n)
	if vote {
		switch {
		case prepare:
			out.Prepares[idx/8] |= 0x80 >> (idx % 8)
		case popcount(out.Prepares) >= q:
			out.Commits[idx/8] |= 0x80 >> (idx % 8)
		default:
			return BlockFinality{}, fmt.Errorf("commit vote without a prepare proof")
		}
	}
	if popcount(out.Prepares) >= q && (out.JRound < round || out.Justified.Height < out.Target.Height) {
		out.Justified, out.JRound = out.Target, round
	}
	if popcount(out.Commits) >= q && out.Target.Height > out.Finalized.Height {
		out.Finalized = out.Target
	}
	return out, nil
}

func (c *BlockVotes) producer(ctx context.Context, parent composed.Envelope, producer []byte) (int, int, error) {
	ms, e := c.members(ctx, parent.ID())
	if e != nil {
		return 0, 0, e
	}
	for i, m := range ms {
		if string(m.ID) == string(producer) {
			return i, len(ms), nil
		}
	}
	return -1, len(ms), fmt.Errorf("producer %q is not a member", producer)
}

func (c *BlockVotes) Score(ctx context.Context, _ core.ChainStore, b composed.Envelope, parent []byte) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	f, e := BlockVotesState(b)
	if e != nil {
		return nil, e
	}
	if b.Header.Height > 0 {
		if len(parent) != 32 {
			return nil, fmt.Errorf("invalid parent score")
		}
		if _, v, h, e := decodeScore(parent[8:]); e != nil || h != b.Header.Height-1 || v > b.Header.View {
			return nil, fmt.Errorf("invalid parent score")
		}
	}
	// S5.1: the finalized height leads. A chain that carries a newer
	// finality (for example the late block holding a round's 5th commit)
	// always extends every other chain's finalized block (safety), and its
	// holders cannot leave it (storage keeps finality), so everyone else must
	// prefer it or the members split around it.
	out := binary.BigEndian.AppendUint64(nil, f.Finalized.Height)
	return append(out, encodeScore(f.Justified.Height, b.Header.View, b.Header.Height)...), nil
}

func (c *BlockVotes) Prefer(ctx context.Context, h core.ChainStore, a, b composed.Envelope, x, y []byte) (bool, error) {
	if len(x) != 32 || len(y) != 32 {
		return false, fmt.Errorf("invalid block votes score")
	}
	if fx, fy := binary.BigEndian.Uint64(x), binary.BigEndian.Uint64(y); fx != fy {
		return fy > fx, nil
	}
	// S5.8: between candidates at one safety level (same finalized and
	// justified heights), a strict member majority of latest signatures on
	// the fork suffixes decides. It only orders heads: votes stay under the
	// lock rules (BlockVoter) and finality still needs Quorum (5/7).
	if aj, _, _, e := decodeScore(x[8:]); e == nil && !c.noLMD && h != nil {
		if bj, _, _, e := decodeScore(y[8:]); e == nil && aj == bj {
			ma, mb, e := c.lmdMajority(ctx, h, a, b)
			if e != nil {
				return false, e
			}
			if ma != mb {
				return mb, nil
			}
		}
	}
	return (&Choice{}).Prefer(ctx, h, a, b, x[8:], y[8:])
}

// lmdMajority walks a and b back to their fork point and reports, for each
// side, whether a strict majority of the members has its latest normal
// block on that side's suffix. Latest is by (slot timestamp, height); a
// member with equally late blocks on both sides (an equivocation) counts on
// both. Placeholders carry no signature and no weight. The walk reads only
// the blocks above the fork point (bounded by the store's fork depth); b
// itself may not be stored yet.
func (c *BlockVotes) lmdMajority(ctx context.Context, h core.ChainStore, a, b composed.Envelope) (bool, bool, error) {
	type mark struct {
		ts     int64
		height uint64
		side   int // 1 = a, 2 = b, 3 = both
	}
	latest := map[string]mark{}
	c.lmdCalls.Add(1)
	note := func(e composed.Envelope, side int) {
		c.lmdBlocks.Add(1)
		if composed.IsPlaceholder(e) || len(e.Header.Producer) == 0 {
			return
		}
		k := string(e.Header.Producer)
		m, ok := latest[k]
		switch {
		case !ok || e.Header.Timestamp > m.ts || (e.Header.Timestamp == m.ts && e.Header.Height > m.height):
			latest[k] = mark{e.Header.Timestamp, e.Header.Height, side}
		case e.Header.Timestamp == m.ts && e.Header.Height == m.height:
			latest[k] = mark{m.ts, m.height, m.side | side}
		}
	}
	parent := func(e composed.Envelope) (composed.Envelope, error) {
		blk, err := h.Block(ctx, core.ID(string(e.Header.Parent)))
		if err != nil {
			return composed.Envelope{}, err
		}
		return composed.Unwrap(blk)
	}
	xa, xb := a, b
	var e error
	for xa.ID() != xb.ID() {
		if e = ctx.Err(); e != nil {
			return false, false, e
		}
		if xa.Header.Height == 0 && xb.Header.Height == 0 {
			return false, false, fmt.Errorf("block votes: no common ancestor")
		}
		if xa.Header.Height >= xb.Header.Height {
			note(xa, 1)
			if xa, e = parent(xa); e != nil {
				return false, false, e
			}
		} else {
			note(xb, 2)
			if xb, e = parent(xb); e != nil {
				return false, false, e
			}
		}
	}
	ms, e := c.members(ctx, xa.ID())
	if e != nil {
		return false, false, e
	}
	var na, nb int
	for _, m := range ms {
		s := latest[string(m.ID)].side
		if s&1 != 0 {
			na++
		}
		if s&2 != 0 {
			nb++
		}
	}
	need := len(ms)/2 + 1
	return na >= need, nb >= need, nil
}

func (c *BlockVotes) Finalized(ctx context.Context, _ core.ChainStore, b composed.Envelope) (core.ID, error) {
	if e := ctx.Err(); e != nil {
		return "", e
	}
	if b.Header.Height == 0 {
		return "", nil
	}
	f, e := BlockVotesState(b)
	if e != nil {
		return "", e
	}
	return core.ID(string(f.Finalized.ID)), nil
}

// ValidateFinality recomputes b's state from its parent and its producer.
func (c *BlockVotes) ValidateFinality(ctx context.Context, parent, b composed.Envelope) error {
	f, e := BlockVotesState(b)
	if e != nil {
		return e
	}
	var want BlockFinality
	if composed.IsPlaceholder(b) {
		// No producer, no vote: the parent's round state carried over.
		raw, e := c.PlaceholderFinality(ctx, parent)
		if e != nil {
			return e
		}
		if !bytes.Equal(raw, b.Header.Finality) {
			return fmt.Errorf("placeholder finality field mismatch")
		}
		return nil
	}
	idx, n, e := c.producer(ctx, parent, b.Header.Producer)
	if e != nil {
		return e
	}
	want, e = nextBlock(parent, b.Header.Height, idx, n, f.Vote)
	if e != nil {
		return e
	}
	raw, e := json.Marshal(want)
	if e != nil {
		return e
	}
	if !bytes.Equal(raw, b.Header.Finality) {
		return fmt.Errorf("finality field mismatch")
	}
	return nil
}

// Certificate fills the next header's field on parent with this node's
// producer and the vote intent BlockVoter recorded for parent.
func (c *BlockVotes) Certificate(ctx context.Context, parent composed.Envelope) ([]byte, error) {
	c.mu.Lock()
	vote, decided := c.intent[string(parent.ID())]
	decide := c.decide
	c.mu.Unlock()
	if !decided && decide != nil {
		if v, e := decide(ctx, parent.ID()); e == nil {
			vote = v
		}
	}
	c.mu.Lock()
	self := c.self
	c.mu.Unlock()
	idx, n, e := c.producer(ctx, parent, self)
	if e != nil {
		// Not a member: the block cannot be sealed anyway; draft abstains.
		idx, n = 0, max(n, 1)
		vote = false
	}
	f, e := nextBlock(parent, parent.Header.Height+1, idx, n, vote)
	if e != nil {
		f, e = nextBlock(parent, parent.Header.Height+1, idx, n, false)
		if e != nil {
			return nil, e
		}
	}
	return json.Marshal(f)
}

// PlaceholderFinality is an S5x placeholder's field: the round state of the
// parent advanced to the next height with no vote (a placeholder never adds
// a prepare or commit, whoever builds it).
func (c *BlockVotes) PlaceholderFinality(ctx context.Context, parent composed.Envelope) ([]byte, error) {
	ms, e := c.members(ctx, parent.ID())
	if e != nil {
		return nil, e
	}
	f, e := nextBlock(parent, parent.Header.Height+1, 0, len(ms), false)
	if e != nil {
		return nil, e
	}
	return json.Marshal(f)
}

// SetSelf names this node's member ID (the producer of its drafts).
func (c *BlockVotes) SetSelf(id []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.self = bytes.Clone(id)
}

// SetDecider installs the decision for parents without a recorded intent.
func (c *BlockVotes) SetDecider(f func(context.Context, core.ID) (bool, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.decide = f
}

// SetIntent records whether this node's next block on parent votes.
func (c *BlockVotes) SetIntent(parent core.ID, vote bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.intent) > 64 {
		c.intent = map[string]bool{}
	}
	c.intent[string(parent)] = vote
}

func (c *BlockVotes) AllowsSideBranchPruning() bool { return true }

var _ composed.FinalityChoice = (*BlockVotes)(nil)
