// Package kv provides the reference signed key-value chain protocol.
package kv

import (
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/internal/trusted"
)

type Config struct {
	ChainID string `json:"chainID"`
	// StateCommitment selects the state-root scheme: "flat/v1" (default) or
	// "state-tree/v1". It is a chain rule bound into the protocol version
	// ("1" / "2") and every block header version.
	StateCommitment string `json:"stateCommitment,omitempty"`
}
type protocol struct{ Rules }
type transaction struct {
	value Transaction
	id    core.ID
}

func (t *transaction) ID() core.ID { return t.id }

type block struct {
	value Block
	id    core.ID
}

func (b *block) ID() core.ID { return b.id }
func WrapTransaction(t Transaction) (core.Transaction, error) {
	if e := t.Verify(t.ChainID); e != nil {
		return nil, e
	}
	id, e := t.ID()
	if e != nil {
		return nil, e
	}
	return &transaction{t.Clone(), core.ID(string(id[:]))}, nil
}

// wrapTrustedTransaction binds the ID without verifying the signature; see
// core.TrustedDecoder for when that is sound.
func wrapTrustedTransaction(t Transaction) (core.Transaction, error) {
	id, e := t.ID()
	if e != nil {
		return nil, e
	}
	return &transaction{t.Clone(), core.ID(string(id[:]))}, nil
}

var _ core.TrustedDecoder = (*protocol)(nil)

func init() {
	trusted.KVTransaction = func(v any) (core.Transaction, error) {
		t, ok := v.(Transaction)
		if !ok {
			return nil, fmt.Errorf("not a kv transaction value")
		}
		return wrapTrustedTransaction(t)
	}
}

func UnwrapTransaction(t core.Transaction) (Transaction, error) {
	v, ok := t.(*transaction)
	if !ok || v == nil {
		return Transaction{}, fmt.Errorf("not a kv transaction")
	}
	return v.value.Clone(), nil
}
func WrapBlock(b Block) (core.Block, error) {
	id, e := b.ID()
	if e != nil {
		return nil, e
	}
	for _, t := range b.Transactions {
		if e = t.Verify(b.Header.ChainID); e != nil {
			return nil, e
		}
	}
	return &block{b.Clone(), core.ID(string(id[:]))}, nil
}

// wrapTrustedBlock checks structure and binds the ID (which commits to every
// transaction, signatures included, through the transaction root) without
// verifying signatures; see core.TrustedDecoder.
func wrapTrustedBlock(b Block) (core.Block, error) {
	id, e := b.ID()
	if e != nil {
		return nil, e
	}
	for _, t := range b.Transactions {
		if t.ChainID != b.Header.ChainID {
			return nil, fmt.Errorf("wrong chain ID")
		}
	}
	return &block{b.Clone(), core.ID(string(id[:]))}, nil
}
func UnwrapBlock(b core.Block) (Block, error) {
	v, ok := b.(*block)
	if !ok || v == nil {
		return Block{}, fmt.Errorf("not a kv block")
	}
	return v.value.Clone(), nil
}
func New(c Config) (core.Protocol, error) {
	rules, err := NewRules(c)
	if err != nil {
		return nil, err
	}
	return &protocol{rules}, nil
}
func (p *protocol) Protocol() core.ProtocolDescriptor { return p.Descriptor("kv") }

// EncodeTransaction checks the chain binding only: every transaction value was
// signature-checked when it was wrapped, or is a trusted read (TrustedDecoder).
func (p *Rules) EncodeTransaction(t core.Transaction) ([]byte, error) {
	v, e := UnwrapTransaction(t)
	if e != nil {
		return nil, e
	}
	if v.ChainID != p.network {
		return nil, fmt.Errorf("wrong chain ID")
	}
	return wirecodec.Marshal(v)
}

func (p *Rules) decodeTransaction(data []byte) (Transaction, error) {
	var t Transaction
	if err := wirecodec.Unmarshal(data, &t); err != nil {
		return Transaction{}, err
	}
	if t.ChainID != p.network {
		return Transaction{}, fmt.Errorf("wrong chain ID")
	}
	if t.Value == nil {
		return Transaction{}, fmt.Errorf("noncanonical null transaction value")
	}
	return t, nil
}

func (p *Rules) DecodeTrustedTransaction(data []byte) (core.Transaction, error) {
	t, err := p.decodeTransaction(data)
	if err != nil {
		return nil, err
	}
	return wrapTrustedTransaction(t)
}

// DecodeTrustedBlock implements core.TrustedDecoder: DecodeBlock without
// transaction signature verification, for blocks this node already validated.
func (p *protocol) DecodeTrustedBlock(data []byte) (core.Block, error) {
	var b Block
	if e := wirecodec.Unmarshal(data, &b); e != nil {
		return nil, e
	}
	if err := p.CheckBlockEncoding(b.Header, b.Transactions); err != nil {
		return nil, err
	}
	return wrapTrustedBlock(b)
}
func (p *Rules) DecodeTransaction(data []byte) (core.Transaction, error) {
	t, err := p.decodeTransaction(data)
	if err != nil {
		return nil, err
	}
	return WrapTransaction(t)
}
func (p *protocol) EncodeBlock(b core.Block) ([]byte, error) {
	v, e := UnwrapBlock(b)
	if e != nil {
		return nil, e
	}
	if v.Header.ChainID != p.network {
		return nil, fmt.Errorf("wrong chain")
	}
	return wirecodec.Marshal(v)
}
func (p *protocol) DecodeBlock(data []byte) (core.Block, error) {
	var b Block
	if e := wirecodec.Unmarshal(data, &b); e != nil {
		return nil, e
	}
	if err := p.CheckBlockEncoding(b.Header, b.Transactions); err != nil {
		return nil, err
	}
	return WrapBlock(b)
}
func (p *protocol) Transactions(b core.Block) ([]core.Transaction, error) {
	v, e := UnwrapBlock(b)
	if e != nil {
		return nil, e
	}
	// The block's transactions were verified when it was wrapped (or it is a
	// trusted read), so they are not verified again.
	out := make([]core.Transaction, len(v.Transactions))
	for i, t := range v.Transactions {
		out[i], e = wrapTrustedTransaction(t)
		if e != nil {
			return nil, e
		}
	}
	return out, nil
}

func (p *protocol) Genesis(ctx context.Context) (core.Block, map[string][]byte, error) {
	h, err := p.GenesisHeader(ctx)
	if err != nil {
		return nil, nil, err
	}
	b, err := WrapBlock(Block{Header: h})
	return b, map[string][]byte{}, err
}
func (p *protocol) Draft(ctx context.Context, parent core.Block, txs []core.Transaction) (core.Block, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v, err := UnwrapBlock(parent)
	if err != nil {
		return nil, err
	}
	body, err := p.DraftBody(ctx, v.Header, parent.ID(), txs)
	if err != nil {
		return nil, err
	}
	return WrapBlock(Block{Header: body.Header, Transactions: body.Transactions})
}
func (p *protocol) Finalize(ctx context.Context, d core.Block, r core.ExecutionResult) (core.Block, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	v, e := UnwrapBlock(d)
	if e != nil {
		return nil, e
	}
	if err := p.BindResult(&v.Header, v.Transactions, d.ID(), r); err != nil {
		return nil, err
	}
	return WrapBlock(v)
}
func (p *protocol) ValidateBlock(ctx context.Context, _ core.ChainStore, parent, b core.Block, r core.ExecutionResult) error {
	pv, e := UnwrapBlock(parent)
	if e != nil {
		return e
	}
	bv, e := UnwrapBlock(b)
	if e != nil {
		return e
	}
	if err := p.CheckAncestry(parent.ID(), pv.Header, bv.Header); err != nil {
		return err
	}
	transactions, e := p.Transactions(b)
	if e != nil {
		return e
	}
	draft, e := p.Draft(ctx, parent, transactions)
	if e != nil {
		return e
	}
	if r.BlockID != b.ID() {
		return fmt.Errorf("result block binding")
	}
	r.BlockID = draft.ID()
	final, e := p.Finalize(ctx, draft, r)
	if e != nil {
		return e
	}
	if final.ID() != b.ID() {
		return fmt.Errorf("commitment mismatch")
	}
	return nil
}

// ValidateCandidate checks the default chain cursor before executing transactions.
func (p *protocol) ValidateCandidate(ctx context.Context, _ core.ChainStore, parent, b core.Block) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	pv, err := UnwrapBlock(parent)
	if err != nil {
		return err
	}
	bv, err := UnwrapBlock(b)
	if err != nil {
		return err
	}
	return p.CheckCandidate(parent.ID(), pv.Header, bv.Header)
}

// BlockHeight reports the header height (genesis is 0) for monitoring and
// height queries.
func (p *protocol) BlockHeight(b core.Block) (uint64, error) {
	v, e := UnwrapBlock(b)
	return v.Header.Height, e
}
