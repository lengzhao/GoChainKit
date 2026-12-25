package neighbor

import (
	"context"
	"errors"
	"fmt"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

type decisionLedger interface {
	chaincap.AncestorIndex
	Finality(context.Context) (chaincap.Decision, bool, error)
}

// CheckReference uses only the joined, fully verified local ledger. Finality
// is installed after proof and segment verification, and reverified on open.
// Its pool acknowledgement is separate. F and its ancestors cannot be
// displaced, so a concurrent advance of F is harmless.
func (h *Hub) CheckReference(ctx context.Context, ref chaincap.BranchReference) error {
	h.mu.RLock()
	peer := h.ledgers[ref.Shard]
	h.mu.RUnlock()
	if peer == nil {
		return fmt.Errorf("shard %d not joined: %w", ref.Shard, ErrUnavailable)
	}
	reader, ok := peer.(decisionLedger)
	if !ok {
		return fmt.Errorf("shard %d lacks installed decision reader", ref.Shard)
	}
	return checkReference(ctx, reader, ref)
}

func checkReference(ctx context.Context, peer decisionLedger, ref chaincap.BranchReference) error {
	d, _, err := peer.Finality(ctx)
	if err != nil {
		return localFailure(err)
	}
	f := d.To
	if ref.Height > f.Height || (f.Height > 0 && len(d.Proof) == 0) {
		return fmt.Errorf("shard %d height %d not covered by F=%d: %w", ref.Shard, ref.Height, f.Height, ErrUnavailable)
	}
	id, err := peer.AncestorAt(ctx, f.ID, ref.Height)
	if err != nil {
		return localFailure(err)
	}
	if id != ref.ID {
		return fmt.Errorf("shard %d height %d references %x, finalized %x at F=%d/%x: %w", ref.Shard, ref.Height, ref.ID, id, f.Height, f.ID, core.ErrConflict)
	}
	return nil
}

// decidedChain binds reads to the shard and ledger selected by Hub.Lookup.
// No hub mutex is held across I/O. Preserve the caller's publication context.
type decidedChain struct {
	shardcap.LocalChain
	shard uint64
	peer  decisionLedger
}

func (c decidedChain) covered(ctx context.Context, height uint64, id core.ID) (bool, error) {
	err := checkReference(ctx, c.peer, chaincap.BranchReference{Shard: c.shard, Height: height, ID: id})
	if onlyDependency(err) || replication.OnlyExpected(err, func(e error) bool { return e == core.ErrConflict }) {
		// A sibling at the same height may have been pruned.
		return false, nil
	}
	return err == nil, err
}

func (c decidedChain) coveredError(ctx context.Context, height uint64, id core.ID, err error) error {
	if !missingRecord(err) {
		return err
	}
	// An ID-only request has no verified header yet. The link supplies
	// a height hint, never evidence of finality.
	if height == 0 {
		h, e := c.peer.LedgerHeight(ctx, id)
		if e != nil {
			if missingRecord(e) || replication.OnlyExpected(e, func(e error) bool { return e == chaincap.ErrNoHeightIndex }) {
				return err
			}
			return localFailure(e)
		}
		height = h
	}
	covered, e := c.covered(ctx, height, id)
	if e != nil {
		return e
	}
	if covered {
		return localFailure(err)
	}
	return err
}

func (c decidedChain) Block(ctx context.Context, id core.ID) ([]byte, error) {
	raw, err := c.LocalChain.Block(ctx, id)
	if err != nil {
		height, _ := ctx.Value(blockHeightHint{}).(uint64)
		return nil, c.coveredError(ctx, height, id, err)
	}
	return raw, nil
}

func (c decidedChain) ExecutedOutput(ctx context.Context, h Header, hop uint64) ([][]byte, bool, error) {
	items, hit, err := c.LocalChain.ExecutedOutput(ctx, h, hop)
	return items, hit, c.coveredError(ctx, h.Height, h.ID, err)
}

func (c decidedChain) CheckDraft(ctx context.Context, h Header, delay uint64) error {
	err := c.LocalChain.CheckDraft(ctx, h, delay)
	if h.Height == 0 || !errors.Is(err, errPlaceholderTip) || !onlyDependency(err) {
		return err
	}
	// A finalized empty tip cannot be displaced by a late producer.
	covered, e := c.covered(ctx, h.Height, h.ID)
	if e != nil {
		return e
	}
	if covered {
		return nil
	}
	return err
}

// FinalizedRoster resolves both the exact ancestor and its execution view
// through a single joined ledger. An unacknowledged publication is not ready.
func (h *Hub) FinalizedRoster(ctx context.Context, shardID, height uint64) (core.ID, []byte, error) {
	h.mu.RLock()
	peer := h.ledgers[shardID]
	h.mu.RUnlock()
	if peer == nil {
		return "", nil, ErrUnavailable
	}
	l, ok := peer.(interface {
		decisionLedger
		ValidationRoster(context.Context, uint64, uint64, core.ID) ([]byte, error)
	})
	if !ok {
		return "", nil, fmt.Errorf("missing authority ledger for shard %d", shardID)
	}
	d, pending, err := l.Finality(ctx)
	if err != nil {
		return "", nil, localFailure(err)
	}
	if pending || height > d.To.Height {
		return "", nil, ErrUnavailable
	}
	if d.To.Height > 0 && len(d.Proof) == 0 {
		return "", nil, localFailure(core.ErrConflict)
	}
	id, err := l.AncestorAt(ctx, d.To.ID, height)
	if err != nil {
		return "", nil, localFailure(err)
	}
	roster, err := l.ValidationRoster(ctx, shardID, height, id)
	if err != nil {
		return "", nil, localFailure(err)
	}
	return id, roster, nil
}
