package kv

import (
	"bytes"
	"context"
	"fmt"
	"math"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/internal/scheme"
)

// Rules holds the common KV execution and header rules. Block identities,
// wrapping and proof of work belong to the enclosing protocol.
type Rules struct {
	network string
	scheme  scheme.Scheme
}

func NewRules(c Config) (Rules, error) {
	if c.ChainID == "" || len(c.ChainID) > MaxChainIDBytes {
		return Rules{}, fmt.Errorf("invalid chainID")
	}
	sc, err := scheme.Parse(c.StateCommitment)
	if err != nil {
		return Rules{}, err
	}
	return Rules{network: c.ChainID, scheme: sc}, nil
}

func (p *Rules) ChainID() string { return p.network }
func (p *Rules) Descriptor(name string) core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: name, Version: "1/" + p.scheme.String(), Network: p.network}
}

// CheckBlockEncoding rejects nulls before wrapping normalizes the block.
// Trusted storage reads must enforce the same representation as network reads.
func (p *Rules) CheckBlockEncoding(h BlockHeader, txs []Transaction) error {
	if h.Version != 1 || h.StateScheme != uint8(p.scheme) || h.ChainID != p.network {
		return fmt.Errorf("wrong chain")
	}
	if txs == nil {
		return fmt.Errorf("noncanonical null transaction list")
	}
	for i := range txs {
		if txs[i].Value == nil {
			return fmt.Errorf("noncanonical null transaction value at index %d", i)
		}
	}
	return nil
}

func (p *Rules) ValidateTransaction(ctx context.Context, t core.Transaction) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	v, e := UnwrapTransaction(t)
	if e != nil {
		return e
	}
	return v.Verify(p.network)
}

// CommitState follows the configured scheme: flat/v1 rehashes the full state
// (O(state)); state-tree/v1 extends the parent tree (O(changes × depth)).
func (p *Rules) CommitState(ctx context.Context, base core.StateReader, writes map[string][]byte, deletes []string) (core.Commitment, error) {
	h, e := p.stateRoot(ctx, base, writes, deletes)
	if e != nil {
		return "", e
	}
	return core.Commitment(string(h[:])), nil
}
func (p *Rules) stateRoot(ctx context.Context, base core.StateReader, writes map[string][]byte, deletes []string) (Hash, error) {
	if p.scheme == scheme.Tree {
		return scheme.TreeRoot(ctx, base, writes, deletes)
	}
	s, e := core.MaterializeState(ctx, base, writes, deletes)
	if e != nil {
		return Hash{}, e
	}
	return StateRoot(s), nil
}
func (p *Rules) GenesisHeader(ctx context.Context) (BlockHeader, error) {
	if err := ctx.Err(); err != nil {
		return BlockHeader{}, err
	}
	root, err := p.stateRoot(ctx, nil, map[string][]byte{}, nil)
	if err != nil {
		return BlockHeader{}, err
	}
	txs, _ := TransactionRoot(nil)
	return BlockHeader{StateScheme: uint8(p.scheme), Version: 1, ChainID: p.network, TransactionRoot: txs, StateRoot: root, ReceiptRoot: ReceiptRoot(nil)}, nil
}

// DraftBody uses the parent ID from the enclosing protocol, including its seal.
func (p *Rules) DraftBody(ctx context.Context, parent BlockHeader, id core.ID, txs []core.Transaction) (Block, error) {
	if parent.ChainID != p.network || parent.Height == math.MaxUint64 || len(id) != 32 {
		return Block{}, fmt.Errorf("invalid parent")
	}
	b := Block{Header: BlockHeader{StateScheme: uint8(p.scheme), Version: 1, ChainID: p.network, Height: parent.Height + 1, Parent: Hash([]byte(id))}}
	for _, tx := range txs {
		if err := ctx.Err(); err != nil {
			return Block{}, err
		}
		t, err := UnwrapTransaction(tx)
		if err != nil {
			return Block{}, err
		}
		if err = t.Verify(p.network); err != nil {
			return Block{}, err
		}
		b.Transactions = append(b.Transactions, t)
	}
	root, err := TransactionRoot(b.Transactions)
	b.Header.TransactionRoot = root
	return b, err
}

func receiptRoot(rs []core.Receipt) (Hash, error) {
	out := make([]Receipt, len(rs))
	for i, r := range rs {
		if len(r.TransactionID) != 32 || !bytes.Equal(r.Data, []byte{1}) {
			return Hash{}, fmt.Errorf("invalid kv receipt")
		}
		copy(out[i].TransactionID[:], []byte(r.TransactionID))
		out[i].Success = true
	}
	return ReceiptRoot(out), nil
}

// BindResult fills commitments only after checking the draft and ordered receipts.
func (p *Rules) BindResult(h *BlockHeader, txs []Transaction, id core.ID, r core.ExecutionResult) error {
	if h.ChainID != p.network || r.Parent != core.ID(string(h.Parent[:])) || r.BlockID != id || len(r.StateRoot) != 32 {
		return fmt.Errorf("execution binding mismatch")
	}
	if len(r.Receipts) != len(txs) {
		return fmt.Errorf("receipt count")
	}
	for i, t := range txs {
		id, _ := t.ID()
		if r.Receipts[i].TransactionID != core.ID(string(id[:])) {
			return fmt.Errorf("receipt transaction mismatch")
		}
	}

	root, err := receiptRoot(r.Receipts)
	if err != nil {
		return err
	}
	copy(h.StateRoot[:], r.StateRoot)
	h.ReceiptRoot = root
	return nil
}

func (p *Rules) CheckAncestry(parentID core.ID, parent, child BlockHeader) error {
	if parent.Height == math.MaxUint64 || child.Height != parent.Height+1 || child.Version != 1 || child.StateScheme != uint8(p.scheme) || child.ChainID != p.network || parent.ChainID != p.network || core.ID(string(child.Parent[:])) != parentID {
		return fmt.Errorf("invalid ancestry")
	}

	return nil
}

func (p *Rules) CheckCandidate(parentID core.ID, parent, child BlockHeader) error {
	if parent.Version != 1 || parent.StateScheme != uint8(p.scheme) || child.Version != 1 || child.StateScheme != uint8(p.scheme) || parent.ChainID != p.network || child.ChainID != p.network {
		return fmt.Errorf("invalid candidate protocol")
	}
	if core.ID(string(child.Parent[:])) != parentID {
		return core.ErrConflict
	}
	if parent.Height == math.MaxUint64 || child.Height != parent.Height+1 {
		return fmt.Errorf("invalid candidate height")
	}
	return nil
}
