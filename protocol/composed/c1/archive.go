package c1

import (
	"context"
	"crypto/sha256"

	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// DecisionArchive is optional for peers that only serve their live batch.
type DecisionArchive interface {
	DecisionAt(context.Context, uint64) (chain.Decision, error)
}

// Never serve a tentative fork as an archived decision. The requester
// independently verifies the proof and executes the entire segment.
func (r *Reactor) serveArchive(ctx context.Context, q query) ([]byte, error) {
	l := r.deps.Ledger
	archive, ok := l.(DecisionArchive)
	if !ok || q.Offset != 0 || !isCheckpoint(q.H, r.batch.Checkpoint().dynamic()) || q.H > r.batch.Checkpoint().F || q.Block != "" && len(q.Block) != sha256.Size {
		return nil, core.ErrConflict
	}
	r.reads.RLock()
	defer r.reads.RUnlock()
	if r.inbound.Err() != nil {
		return nil, core.ErrClosed
	}
	// Every such checkpoint and its authorization state must exist.
	required := func(err error) error {
		err = localFailure(err)
		if !core.PureCancellation(err) {
			r.failInbound(err)
		}
		return err
	}
	d, err := archive.DecisionAt(ctx, q.H)
	if err != nil {
		return nil, required(err)
	}
	parent, err := l.Block(ctx, d.From.ID)
	if err != nil {
		return nil, required(err)
	}
	rules, ok := r.deps.Protocol.DecisionVerifier().(batchRules)
	if !ok {
		return nil, required(core.ErrConflict)
	}
	c, err := rules.CommitteeAt(composed.WithHistory(ctx, l), parent)
	if err != nil {
		return nil, required(err)
	}
	if !c.point.matchesDecision(d, d.To.ID) || c.point.H != q.H {
		return nil, required(core.ErrConflict)
	}
	if q.Instance != c.id {
		return nil, core.ErrConflict
	}
	if q.Block == "" {
		if q.Height != 0 {
			return nil, core.ErrConflict
		}
		p, err := c.decisionProof(ctx, d)
		if err != nil {
			return nil, required(err)
		}
		return wirecodec.Marshal(page{Instance: c.id, Decision: p})
	}
	if q.Height <= d.From.Height || q.Height > d.To.Height {
		return nil, core.ErrConflict
	}
	id, err := l.AncestorAt(ctx, d.To.ID, q.Height)
	if err != nil {
		return nil, required(err)
	}
	if id != q.Block {
		return nil, core.ErrConflict
	}
	b, err := l.Block(ctx, id)
	if err != nil {
		return nil, required(err)
	}
	raw, err := r.deps.Protocol.EncodeBlock(b)
	if err != nil {
		return nil, required(err)
	}
	return raw, nil
}
