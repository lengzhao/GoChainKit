package poa

// BlockVoter decides, for the root's experimental BlockVotes rule, whether
// this member's next block votes (S5x phase 2). Rules for honest members:
//   - one prepare target per round: a member that prepared (r, T) never
//     prepares another target in round r (record persisted first);
//   - before a commit vote the lock (r, T) is persisted;
//   - a member locked on (rl, Tl) votes for a round-r target T only if T
//     extends Tl, or its chain carries a prepare proof of a round rl < r' < r
//     (the chain's justified checkpoint) that T extends, or, for a commit,
//     the prepare proof P(T, r) itself (r > rl);
//   - with support gating, T's neighbor references must have signer support
//     (the child is never waited for to finalize).
// The decision is recorded as an intent on BlockVotes for the head; the
// block's producer signature then carries it.

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("protocol/composed/poa/block-voter", NewBlockVoter) }

type BlockVoterConfig struct {
	LockFile string `json:"lockFile"`
	Majority int    `json:"majority,omitempty"` // child signer support needed; 0 = no gating
	Interval string `json:"interval,omitempty"`
}

type BlockVoterDeps struct {
	Choice *BlockVotes     `json:"choice"`
	Ledger core.ChainStore `json:"ledger"`
	Signer signer.Signer   `json:"signer"`
	Inputs Inputs          `json:"inputs,omitempty"`
}

type blockLock struct {
	Round          uint64
	Target         Checkpoint
	PreparedRound  uint64
	PreparedTarget Checkpoint
}

type BlockVoter struct {
	c        BlockVoterConfig
	d        BlockVoterDeps
	lock     durable
	interval time.Duration
	mu       sync.Mutex
	state    blockLock
	self     []byte
}

func NewBlockVoter(c BlockVoterConfig, d BlockVoterDeps) (*BlockVoter, error) {
	if d.Choice == nil || d.Ledger == nil || d.Signer == nil || c.LockFile == "" {
		return nil, fmt.Errorf("block voter: choice, ledger, signer and lockFile required")
	}
	iv := 100 * time.Millisecond
	if c.Interval != "" {
		v, e := time.ParseDuration(c.Interval)
		if e != nil || v <= 0 {
			return nil, fmt.Errorf("block voter: invalid interval %q", c.Interval)
		}
		iv = v
	}
	v := &BlockVoter{c: c, d: d, lock: durable{c.LockFile}, interval: iv}
	if _, e := v.lock.load(&v.state); e != nil {
		return nil, fmt.Errorf("block voter lock: %w", e)
	}
	d.Choice.SetDecider(v.Decide)
	return v, nil
}

// Lock returns the persisted commit lock and prepare record.
func (v *BlockVoter) Lock() blockLock {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.state
}

// isAncestor reports whether a is b or an ancestor of b on the ledger.
func (v *BlockVoter) isAncestor(ctx context.Context, a, b Checkpoint) (bool, error) {
	if a.Height > b.Height {
		return false, nil
	}
	id := core.ID(string(b.ID))
	for h := b.Height; h > a.Height; h-- {
		blk, e := v.d.Ledger.Block(ctx, id)
		if e != nil {
			return false, e
		}
		env, e := composed.Unwrap(blk)
		if e != nil {
			return false, e
		}
		id = core.ID(string(env.Header.Parent))
	}
	return id == core.ID(string(a.ID)), nil
}

// Decide computes and records the intent for the next block on head.
func (v *BlockVoter) Decide(ctx context.Context, head core.ID) (bool, error) {
	blk, e := v.d.Ledger.Block(ctx, head)
	if e != nil {
		return false, e
	}
	env, e := composed.Unwrap(blk)
	if e != nil {
		return false, e
	}
	// Decide runs on the worker and, through BlockVotes.Certificate, on the
	// producer: member identity and lock updates are serialized.
	v.mu.Lock()
	self := v.self
	v.mu.Unlock()
	if self == nil {
		key, e := v.d.Signer.PublicKey(ctx)
		if e != nil {
			return false, e
		}
		ms, e := v.d.Choice.members(ctx, head)
		if e != nil {
			return false, e
		}
		for _, m := range ms {
			if m.Key.Algorithm == key.Algorithm && bytes.Equal(m.Key.Bytes, key.Bytes) {
				self = []byte(m.ID)
			}
		}
		if self == nil {
			return false, nil
		}
		v.mu.Lock()
		v.self = self
		v.mu.Unlock()
		v.d.Choice.SetSelf(self)
	}
	vote, e := v.decide(ctx, env)
	if e != nil {
		return false, e
	}
	v.d.Choice.SetIntent(head, vote)
	return vote, nil
}

func (v *BlockVoter) decide(ctx context.Context, head composed.Envelope) (bool, error) {
	hf, e := BlockVotesState(head)
	if e != nil {
		return false, e
	}
	ms, e := v.d.Choice.members(ctx, head.ID())
	if e != nil {
		return false, e
	}
	n := len(ms)
	h := head.Header.Height + 1
	round, prepare := Phase(h, n)
	target, prepares := hf.Target, hf.Prepares
	if head.Header.Height == 0 || round != hf.Round {
		target, prepares = checkpointOf(head), nil
	}
	if !prepare && popcount(prepares) < Quorum(n) {
		return false, nil // no prepare proof on this chain: nothing to commit
	}
	// Support gating: the target's neighbor references must be supported.
	if v.c.Majority > 0 && v.d.Inputs != nil {
		s, ok := v.d.Inputs.(supportInputs)
		if !ok {
			return false, fmt.Errorf("block voter: support gating needs a protocol with Supported")
		}
		tb, e := v.d.Ledger.Block(ctx, core.ID(string(target.ID)))
		if e != nil {
			return false, e
		}
		if s.Supported(ctx, tb, v.c.Majority) != nil {
			return false, nil
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	st := v.state
	// Lock compatibility.
	if len(st.Target.ID) != 0 && !st.Target.equal(target) {
		ext, e := v.isAncestor(ctx, st.Target, target)
		if e != nil {
			return false, e
		}
		// A proof newer than the lock unlocks it: for a prepare, one from an
		// earlier round on this chain; for a commit, also this round's own P
		// (S5.1: requiring JRound < round there kept a member locked on an
		// abandoned fork from ever committing again).
		newer := hf.JRound > st.Round && (hf.JRound < round || (!prepare && hf.JRound == round && hf.Justified.equal(target)))
		if !ext && !newer {
			return false, nil
		}
	}
	if prepare {
		if st.PreparedRound == round && len(st.PreparedTarget.ID) != 0 && !st.PreparedTarget.equal(target) {
			return false, nil // already prepared another target this round
		}
		if st.PreparedRound != round || !st.PreparedTarget.equal(target) {
			st.PreparedRound, st.PreparedTarget = round, target
			if e := v.lock.store(st); e != nil {
				return false, fmt.Errorf("block voter lock: %w", e)
			}
			v.state = st
		}
		return true, nil
	}
	if st.Round < round || !st.Target.equal(target) {
		st.Round, st.Target = round, target
		if e := v.lock.store(st); e != nil {
			return false, fmt.Errorf("block voter lock: %w", e)
		}
		v.state = st
	}
	return true, nil
}

func (v *BlockVoter) Run(ctx context.Context) error {
	t := time.NewTicker(v.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		head, e := v.d.Ledger.Head(ctx)
		if e != nil {
			if ctx.Err() != nil {
				return nil
			}
			return e
		}
		if _, e := v.Decide(ctx, head); e != nil && ctx.Err() == nil {
			return e
		}
	}
}
