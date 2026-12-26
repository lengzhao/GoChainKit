package batchbft

import (
	"bytes"
	"context"
	"errors"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

type authorityLedger interface {
	core.LedgerReader
	AncestorAt(context.Context, core.ID, uint64) (core.ID, error)
}

func (v *verifier) CommitteeAt(ctx context.Context, anchor core.Block) (*Committee, error) {
	// Resolve both rosters through one execution view. A header-only pin
	// or a provider's warm cache cannot authorize a BatchBFT decision.
	l, ok := composed.History(ctx).(authorityLedger)
	if !ok || capability.IsNil(l) {
		return nil, errors.New("BatchBFT authority requires ledger state and ancestor lookup")
	}
	a, err := composed.Unwrap(anchor)
	if err != nil {
		return nil, err
	}
	f := a.Header.Height
	s := v.schedule
	h, valid := s.next(f)
	if !valid || core.ID(a.Header.Binding) != v.binding {
		return nil, errors.New("invalid BatchBFT anchor")
	}

	set, err := v.deps.Members.Members(ctx, anchor)
	if err != nil {
		return nil, err
	}
	if f < s.handoff {
		check := func(ctx context.Context) error {
			parent := v.shard >> 1
			height := v.layout.Start(v.shard) - v.layout.Delay - v.layout.Start(parent)
			source := v.deps.References.(shard.FinalizedRosterReader)
			id, roster, err := source.FinalizedRoster(ctx, parent, height)
			if err != nil {
				return err
			}
			if id != v.layout.ParentBlock(v.shard) || !bytes.Equal(roster, shard.AppendMembers(nil, set.Members)) {
				return core.ErrConflict
			}
			return nil
		}
		if scheduler, ok := chain.HeadCheckSchedulerFrom(ctx).(interface {
			DeferAuthorityCheck(context.Context, func(context.Context) error) error
		}); ok {
			// The ordered set at every other startup F is compared to genesis below.
			if f == 0 {
				if err := scheduler.DeferAuthorityCheck(ctx, check); err != nil {
					return nil, err
				}
			}
		} else if err := check(ctx); err != nil {
			return nil, err
		}
	}
	termSlots := s.TermSlots
	term := (f + 1) / termSlots
	first := uint64(0)
	if s.handoff != 0 && term == 0 && f >= s.handoff {
		first = s.handoff
	} else if term > 0 {
		first = term*termSlots - 1
	}
	// A misaligned election schedule must not silently replace voters in
	// the middle of a term. Compare the actual ordered IDs and keys, not
	// anchor-specific metadata. Batch and KV supply the execution view.
	if f != first {
		id, err := l.AncestorAt(ctx, anchor.ID(), first)
		if err != nil {
			return nil, err
		}
		start, err := l.Block(ctx, id)
		if err != nil {
			return nil, err
		}
		initial, err := v.deps.Members.Members(ctx, start)
		if err != nil {
			return nil, err
		}
		if initial.Anchor != id || shard.SetID(initial.Members) != shard.SetID(set.Members) {
			return nil, errors.New("BatchBFT committee changed within a term")
		}
	}
	return s.newCommittee(Checkpoint{Version: s.version(f), Platform: v.platform, Shard: v.shard, Chain: v.binding, Term: term, F: f, Anchor: anchor.ID(), H: h}, set, v.deps.Verifier)
}

// VerifyDecisionAt resolves authority from the same ledger being verified,
// even during cold start and offline snapshot verification.
func (v *verifier) ValidationRoster(ctx context.Context, l core.LedgerReader, shardID, height uint64, id core.ID) ([]byte, error) {
	if v.shard != shardID {
		return nil, core.ErrConflict
	}
	b, err := l.Block(ctx, id)
	if err != nil {
		return nil, err
	}
	env, err := composed.Unwrap(b)
	if err != nil {
		return nil, err
	}
	if env.ID() != id || env.Header.Height != height || core.ID(env.Header.Binding) != v.binding {
		return nil, core.ErrConflict
	}
	predecessor := id
	if height != 0 {
		predecessor = core.ID(env.Header.Parent)
		b, err = l.Block(ctx, predecessor)
		if err != nil {
			return nil, err
		}
		prev, err := composed.Unwrap(b)
		if err != nil {
			return nil, err
		}
		if prev.ID() != predecessor || prev.Header.Height != height-1 || core.ID(prev.Header.Binding) != v.binding {
			return nil, core.ErrConflict
		}
	}
	set, err := v.deps.Members.Members(composed.WithHistory(ctx, l), b)
	if err != nil {
		return nil, err
	}
	if set.Anchor != predecessor || len(set.Members) != Members || shard.CheckCommittee(set.Members) != nil {
		return nil, core.ErrConflict
	}
	return shard.AppendMembers(nil, set.Members), nil
}
