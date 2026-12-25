package composed

import (
	"bytes"
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	querycap "github.com/lengzhao/GoChainKit/cap/query"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// NeighborEnvelope is the header material a block offers neighbor shards
// (cross-shard.md D10): the header and its seal, without the body.
type NeighborEnvelope struct {
	Header Header
	Proof  []byte
}

// EncodeNeighbor returns the canonical neighbor material of v.
func EncodeNeighbor(v Envelope) ([]byte, error) {
	return wirecodec.Marshal(NeighborEnvelope{Header: v.Header, Proof: v.Proof})
}

// DecodeNeighbor inverts EncodeNeighbor, rejecting non-canonical encodings.
func DecodeNeighbor(raw []byte) (Envelope, error) {
	var n NeighborEnvelope
	if e := wirecodec.Unmarshal(raw, &n); e != nil {
		return Envelope{}, fmt.Errorf("neighbor header: %w", e)
	}
	if n.Header.Type != ShardBlockType || !n.Header.ValidFormat() || len(n.Header.Binding) != 32 {
		return Envelope{}, fmt.Errorf("neighbor header: invalid composed header")
	}
	return clone(Envelope{Header: n.Header, Proof: n.Proof}), nil
}

// NeighborHeader implements cap/shard.NeighborCodec.
func (p *Protocol) NeighborHeader(b core.Block) ([]byte, uint64, error) {
	v, e := Unwrap(b)
	if e != nil {
		return nil, 0, e
	}
	raw, e := EncodeNeighbor(v)
	return raw, v.Header.Height, e
}

// NeighborList implements cap/shard.NeighborCodec: the complete encoded list
// b sends to nextHop, from execution or from receipts checked against b.
func (p *Protocol) NeighborList(ctx context.Context, chain core.ChainStore, b core.Block, nextHop uint64) ([][]byte, error) {
	if p.cfg.Shard == nil {
		return nil, fmt.Errorf("protocol has no shard layout")
	}
	source, ok := b.(*block)
	if !ok || source == nil {
		return nil, fmt.Errorf("not a composed block")
	}
	// Only the header is needed, even for blocks with large transactions.
	v := source.value
	l, slot, e := p.layoutAt(v.Header.Height)
	if e != nil {
		return nil, e
	}
	d := -1
	for i := range shardcap.Directions {
		if edge := l.Edge(slot, i); edge.State != shardcap.Absent && edge.Neighbor == nextHop {
			d = i
		}
	}
	if d < 0 {
		return nil, fmt.Errorf("block %x has no edge to shard %d: %w", b.ID(), nextHop, core.ErrNotFound)
	}
	if items, ok := p.outputs.get(b.ID(), d); ok {
		return items, nil
	}
	reader, ok := chain.(querycap.BlockReceipts)
	if !ok {
		return nil, fmt.Errorf("ledger cannot read block receipts")
	}
	parent, receipts, e := reader.ReceiptBlock(ctx, b.ID())
	if e != nil {
		return nil, e
	}
	if parent != core.ID(v.Header.Parent) {
		return nil, fmt.Errorf("receipt parent mismatch")
	}
	if !bytes.Equal(receiptRoot(receipts), v.Header.ReceiptsRoot) {
		return nil, fmt.Errorf("receipts do not match source block %x", b.ID())
	}
	outs, e := p.Outputs(v.Header.Height, receipts)
	if e != nil {
		return nil, e
	}
	return p.outputs.put(b.ID(), outs).copyList(d), nil
}

var _ shardcap.NeighborCodec = (*Protocol)(nil)

func (p *Protocol) BranchShard() uint64 {
	if p.cfg.Shard == nil {
		return 0
	}
	return p.cfg.Shard.Shard
}

// BranchReferences uses signed header fields, including a dynamic genesis
// anchor. Placeholder blocks and blocks with no outgoing messages still bind peers.
func (p *Protocol) BranchReferences(b core.Block) ([]chaincap.BranchReference, error) {
	source, ok := b.(*block)
	if !ok || source == nil {
		return nil, fmt.Errorf("not a composed block")
	}
	return p.branchReferences(source.value.Header)
}

func (p *Protocol) branchReferences(header Header) ([]chaincap.BranchReference, error) {
	if p.cfg.Shard == nil {
		return nil, fmt.Errorf("missing shard layout")
	}
	l, slot, err := p.layoutAt(header.Height)
	if err != nil {
		return nil, err
	}
	var refs []chaincap.BranchReference
	for d, id := range header.NeighborRefs {
		edge := l.Edge(slot, d)
		if edge.State != shardcap.Referencing {
			if id != ([32]byte{}) {
				return nil, fmt.Errorf("unexpected reference at slot %d", slot)
			}
			continue
		}
		if id == ([32]byte{}) {
			return nil, fmt.Errorf("missing reference at slot %d", slot)
		}
		refs = append(refs, chaincap.BranchReference{Shard: edge.Neighbor, Height: edge.Target - l.Start(edge.Neighbor), ID: core.ID(id[:])})
	}
	return refs, nil
}
