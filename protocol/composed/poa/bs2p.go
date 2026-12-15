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
	// noLMD turns the S5.8 candidate-set choice off (pairwise order only).
	noLMD bool
	// lmdCalls and lmdBlocks count candidate-set choices and the blocks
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
	// Pairwise order: (Finalized, Justified, View, Height, placeholder, ID),
	// transitive. The S5.8 majority step runs over the whole candidate set
	// in ChooseHead, never pairwise.
	return (&Choice{}).Prefer(ctx, h, a, b, x[8:], y[8:])
}

// ChooseHead is the S5.8 majority choice over the whole candidate set (every
// stored tip), a deterministic function of that set:
//  1. keep the tips with the highest finalized height, then the highest
//     justified height (the safety level);
//  2. walk them down to their common ancestor R; over all blocks of that
//     tree, take each member's latest normal signature (by slot timestamp,
//     then height; equally late blocks on several branches, an
//     equivocation, all count). Placeholders carry no signature and no
//     weight;
//  3. from R, descend into the child subtree holding the latest signature
//     of a strict member majority (4 of 7) while exactly one child does;
//  4. pick the best tip under the node reached by the base order (View,
//     Height, placeholder, ID).
//
// The counting scope (the tree above R) and the latest signatures depend on
// the candidate set only, not on a pair, so the result does not depend on
// the import order. Votes stay under BlockVoter's locks and finality under
// Quorum: this only orders heads.
// ChoosesHead is false with the S5.8 step off (tests' baseline).
func (c *BlockVotes) ChoosesHead() bool { return !c.noLMD }

func (c *BlockVotes) ChooseHead(ctx context.Context, h core.ChainStore, tips []composed.Envelope) (core.ID, bool, error) {
	if c.noLMD || len(tips) == 0 {
		return "", false, nil
	}
	c.lmdCalls.Add(1)
	type level struct{ f, j uint64 }
	lv := make([]level, len(tips))
	var top level
	for i, t := range tips {
		st, e := BlockVotesState(t)
		if e != nil {
			return "", false, e
		}
		lv[i] = level{st.Finalized.Height, st.Justified.Height}
		if lv[i].f > top.f || (lv[i].f == top.f && lv[i].j > top.j) {
			top = lv[i]
		}
	}
	var cands []composed.Envelope
	for i, t := range tips {
		if lv[i] == top {
			cands = append(cands, t)
		}
	}
	if len(cands) == 1 {
		return cands[0].ID(), true, nil
	}
	// The tree above the common ancestor R of the candidates.
	tree := map[core.ID]composed.Envelope{}
	cur := make([]composed.Envelope, len(cands))
	copy(cur, cands)
	for {
		if e := ctx.Err(); e != nil {
			return "", false, e
		}
		same, maxH := true, cur[0].Header.Height
		for _, x := range cur[1:] {
			same = same && x.ID() == cur[0].ID()
			maxH = max(maxH, x.Header.Height)
		}
		if same {
			break
		}
		if maxH == 0 {
			return "", false, fmt.Errorf("block votes: candidates share no ancestor")
		}
		for i, x := range cur {
			if x.Header.Height != maxH {
				continue
			}
			if _, ok := tree[x.ID()]; !ok {
				tree[x.ID()] = x
				c.lmdBlocks.Add(1)
			}
			blk, e := h.Block(ctx, core.ID(string(x.Header.Parent)))
			if e != nil {
				return "", false, e
			}
			if cur[i], e = composed.Unwrap(blk); e != nil {
				return "", false, e
			}
		}
	}
	root := cur[0].ID()
	parent := func(id core.ID) core.ID { return core.ID(string(tree[id].Header.Parent)) }
	// Latest normal signatures per member over the tree.
	type mark struct {
		ts     int64
		height uint64
		blocks []core.ID
	}
	latest := map[string]*mark{}
	for id, e := range tree {
		if composed.IsPlaceholder(e) || len(e.Header.Producer) == 0 {
			continue
		}
		k := string(e.Header.Producer)
		m := latest[k]
		switch {
		case m == nil || e.Header.Timestamp > m.ts || (e.Header.Timestamp == m.ts && e.Header.Height > m.height):
			latest[k] = &mark{e.Header.Timestamp, e.Header.Height, []core.ID{id}}
		case e.Header.Timestamp == m.ts && e.Header.Height == m.height:
			m.blocks = append(m.blocks, id)
		}
	}
	ms, e := c.members(ctx, root)
	if e != nil {
		return "", false, e
	}
	// weight[x]: members with a latest signature in x's subtree.
	weight := map[core.ID]map[string]bool{}
	for _, m := range ms {
		lm := latest[string(m.ID)]
		if lm == nil {
			continue
		}
		for _, id := range lm.blocks {
			for x := id; x != root; x = parent(x) {
				if weight[x] == nil {
					weight[x] = map[string]bool{}
				}
				weight[x][string(m.ID)] = true
			}
		}
	}
	children := map[core.ID][]core.ID{}
	for id := range tree {
		children[parent(id)] = append(children[parent(id)], id)
	}
	need := len(ms)/2 + 1
	node := root
	for {
		var heavy []core.ID
		for _, ch := range children[node] {
			if len(weight[ch]) >= need {
				heavy = append(heavy, ch)
			}
		}
		if len(heavy) != 1 {
			break
		}
		node = heavy[0]
	}
	// Best candidate under node by the base order.
	under := func(t composed.Envelope) bool {
		for x := t.ID(); ; x = parent(x) {
			if x == node {
				return true
			}
			if x == root {
				return false
			}
		}
	}
	var best *composed.Envelope
	for i := range cands {
		t := cands[i]
		if !under(t) {
			continue
		}
		if best == nil {
			best = &cands[i]
			continue
		}
		better, e := (&Choice{}).Prefer(ctx, h, *best, t, encodeScore(top.j, best.Header.View, best.Header.Height), encodeScore(top.j, t.Header.View, t.Header.Height))
		if e != nil {
			return "", false, e
		}
		if better {
			best = &cands[i]
		}
	}
	if best == nil {
		return "", false, fmt.Errorf("block votes: no candidate under the chosen node")
	}
	return best.ID(), true, nil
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
