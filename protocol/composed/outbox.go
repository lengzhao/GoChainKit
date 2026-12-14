package composed

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// outboxRoot commits the cross-shard messages a model emitted through
// receipts (protocol.md D9); models without an outbox commit nothing. Under a
// shard layout it commits every neighbor bucket of block height instead.
func (p *Protocol) outboxRoot(height uint64, receipts []core.Receipt) ([]byte, error) {
	if l := p.cfg.Shard; l != nil {
		buckets, e := p.Buckets(height, receipts)
		if e != nil {
			return nil, e
		}
		return l.OutboxRoot(height, buckets)
	}
	o, ok := p.engine.(shardcap.Outbox)
	if !ok {
		return nil, nil
	}
	msgs, e := o.OutboxMessages(receipts)
	if e != nil {
		return nil, fmt.Errorf("outbox: %w", e)
	}
	if len(msgs) == 0 {
		return nil, nil
	}
	platform := o.PlatformID()
	ids := make([][]byte, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID(platform)
	}
	return shardcap.MerkleRoot(ids), nil
}

// Outbox returns the messages and their IDs committed by block b given its
// receipts, after checking them against Header.Outbox.
func (p *Protocol) Outbox(b core.Block, receipts []core.Receipt) ([]shardcap.Message, [][]byte, error) {
	v, e := Unwrap(b)
	if e != nil {
		return nil, nil, e
	}
	if p.cfg.Shard != nil {
		return nil, nil, fmt.Errorf("shard layout commits buckets, not claim messages")
	}
	o, ok := p.engine.(shardcap.Outbox)
	if !ok {
		return nil, nil, fmt.Errorf("model has no cross-shard outbox")
	}
	msgs, e := o.OutboxMessages(receipts)
	if e != nil {
		return nil, nil, e
	}
	ids := make([][]byte, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID(o.PlatformID())
	}
	if root := shardcap.MerkleRoot(ids); string(root) != string(v.Header.Outbox) {
		return nil, nil, fmt.Errorf("receipts do not match the block outbox")
	}
	return msgs, ids, nil
}

// Buckets returns the complete neighbor buckets block height emits given its
// receipts. Models without shardcap.Outbound emit only empty buckets.
func (p *Protocol) Buckets(height uint64, receipts []core.Receipt) ([]shardcap.Bucket, error) {
	l := p.cfg.Shard
	if l == nil {
		return nil, fmt.Errorf("protocol has no shard layout")
	}
	var transfers []shardcap.Transfer
	if o, ok := p.engine.(shardcap.Outbound); ok {
		var e error
		if transfers, e = o.OutboundTransfers(receipts); e != nil {
			return nil, fmt.Errorf("outbound: %w", e)
		}
	}
	if height == 0 && len(transfers) != 0 {
		return nil, fmt.Errorf("genesis emits no transfers")
	}
	return l.Buckets(transfers)
}

// Layout returns a copy of the shard layout, nil without one.
func (p *Protocol) Layout() *shardcap.Layout {
	if p.cfg.Shard == nil {
		return nil
	}
	l := *p.cfg.Shard
	l.Neighbors = slices.Clone(l.Neighbors)
	l.BucketLimits = slices.Clone(l.BucketLimits)
	l.Genesis = slices.Clone(l.Genesis)
	return &l
}

// resolveNeighbors builds the reference vector of a block at height.
func (p *Protocol) resolveNeighbors(ctx context.Context, height uint64) ([][]byte, error) {
	l := p.cfg.Shard
	if l == nil {
		return nil, nil
	}
	ref, ok := l.ReferenceHeight(height)
	if !ok || len(l.Neighbors) == 0 {
		return nil, nil
	}
	out := make([][]byte, len(l.Neighbors))
	for i, n := range l.Neighbors {
		if ref == 0 {
			out[i] = []byte(l.Genesis[i])
			continue
		}
		if p.cfg.References == nil {
			return nil, fmt.Errorf("shard %d@%d: %w: no reference source", n, ref, shardcap.ErrUnavailable)
		}
		id, e := p.cfg.References.Reference(ctx, n, ref)
		if e != nil {
			return nil, fmt.Errorf("shard %d@%d: %w", n, ref, e)
		}
		if len(id) != shardcap.HashSize {
			return nil, fmt.Errorf("shard %d@%d: invalid reference", n, ref)
		}
		out[i] = []byte(id)
	}
	return out, nil
}

// validateNeighbors checks the reference vector of header h: empty below K
// and without a layout; from K exactly one 32-byte entry per neighbor in
// ascending shard order, the neighbor genesis at K and a ReferenceSource
// verified block above. Errors wrapping shardcap.ErrUnavailable are retryable.
func (p *Protocol) validateNeighbors(ctx context.Context, h Header) error {
	l := p.cfg.Shard
	ref, ok := uint64(0), false
	if l != nil {
		ref, ok = l.ReferenceHeight(h.Height)
	}
	if !ok {
		if len(h.Neighbors) != 0 {
			return fmt.Errorf("unexpected neighbor references")
		}
		return nil
	}
	if len(h.Neighbors) != len(l.Neighbors) {
		return fmt.Errorf("neighbor references: want %d, got %d", len(l.Neighbors), len(h.Neighbors))
	}
	var zero [shardcap.HashSize]byte
	for i, n := range l.Neighbors {
		id := h.Neighbors[i]
		if len(id) != shardcap.HashSize || bytes.Equal(id, zero[:]) {
			return fmt.Errorf("neighbor reference %d malformed", n)
		}
		if ref == 0 {
			if string(id) != string(l.Genesis[i]) {
				return fmt.Errorf("neighbor reference %d is not its genesis", n)
			}
			continue
		}
		if p.cfg.References == nil {
			return fmt.Errorf("shard %d@%d: %w: no reference source", n, ref, shardcap.ErrUnavailable)
		}
		if e := p.cfg.References.VerifyReference(ctx, n, ref, core.ID(string(id))); e != nil {
			if errors.Is(e, shardcap.ErrUnavailable) {
				return fmt.Errorf("shard %d@%d: %w", n, ref, e)
			}
			return fmt.Errorf("neighbor reference %d@%d invalid: %w", n, ref, e)
		}
	}
	return nil
}
