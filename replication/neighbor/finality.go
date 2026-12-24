package neighbor

import (
	"context"
	"fmt"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/core"
)

type decisionReader interface {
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
	reader, ok := peer.(decisionReader)
	if !ok {
		return fmt.Errorf("shard %d lacks installed decision reader", ref.Shard)
	}
	d, _, err := reader.Finality(ctx)
	if err != nil {
		return finalityReadError(err)
	}
	f := d.To
	if ref.Height > f.Height || (f.Height > 0 && len(d.Proof) == 0) {
		return fmt.Errorf("shard %d height %d not covered by F=%d: %w", ref.Shard, ref.Height, f.Height, ErrUnavailable)
	}
	id, err := peer.AncestorAt(ctx, f.ID, ref.Height)
	if err != nil {
		return finalityReadError(err)
	}
	if id != ref.ID {
		return fmt.Errorf("shard %d height %d references %x, finalized %x at F=%d/%x: %w", ref.Shard, ref.Height, ref.ID, id, f.Height, f.ID, core.ErrConflict)
	}
	return nil
}

func finalityReadError(err error) error {
	if core.PureCancellation(err) {
		return err
	}
	return &replication.LocalServiceError{Cause: err}
}
