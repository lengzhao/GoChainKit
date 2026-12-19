// Package powkv provides the development proof-of-work key-value protocol.
package powkv

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/big"

	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/protocol/internal/trusted"
	kv "github.com/lengzhao/GoChainKit/protocol/kv"
)

type Config struct {
	ChainID string `json:"chainID"`
	// StateCommitment selects the state-root scheme: "flat/v1" (default) or
	// "state-tree/v1". It is a chain rule bound into the protocol version
	// ("1" / "2") and every block header version.
	StateCommitment string `json:"stateCommitment,omitempty"`
}
type protocol struct{ kv.Rules }
type Hash = kv.Hash
type Transaction = kv.Transaction
type Receipt = kv.Receipt
type BlockHeader = kv.BlockHeader
type Block struct {
	Header       BlockHeader
	Transactions []Transaction
	Nonce        uint64
}

const MaxChainIDBytes = kv.MaxChainIDBytes

var TransactionRoot = kv.TransactionRoot
var ReceiptRoot = kv.ReceiptRoot
var StateRoot = kv.StateRoot
var WrapTransaction = kv.WrapTransaction
var UnwrapTransaction = kv.UnwrapTransaction

type block struct {
	value Block
	id    core.ID
}

func (b *block) ID() core.ID { return b.id }
func (b Block) Clone() Block {
	v := (kv.Block{Header: b.Header, Transactions: b.Transactions}).Clone()
	b.Transactions = v.Transactions
	return b
}
func (b Block) ID() (Hash, error) {
	h, e := (kv.Block{Header: b.Header, Transactions: b.Transactions}).ID()
	if e != nil {
		return Hash{}, e
	}
	data := append([]byte("gochainkit/powkv/block/v1\x00"), h[:]...)
	data = binary.BigEndian.AppendUint64(data, b.Nonce)
	return sha256.Sum256(data), nil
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

var _ core.TrustedDecoder = (*protocol)(nil)

// wrapTrustedBlock checks structure and binds the ID (which commits to every
// transaction, signatures included) without verifying signatures; see
// core.TrustedDecoder.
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
		return Block{}, fmt.Errorf("not a powkv block")
	}
	return v.value.Clone(), nil
}
func New(c Config) (consensuscap.WorkProtocol, error) {
	rules, err := kv.NewRules(kv.Config(c))
	if err != nil {
		return nil, err
	}
	return &protocol{rules}, nil
}
func (p *protocol) Protocol() core.ProtocolDescriptor { return p.Descriptor("powkv") }

// EncodeTransaction checks the chain binding only: every transaction value was
// signature-checked when it was wrapped, or is a trusted read (TrustedDecoder).
func (p *protocol) EncodeTransaction(t core.Transaction) ([]byte, error) {
	v, e := UnwrapTransaction(t)
	if e != nil {
		return nil, e
	}
	if v.ChainID != p.ChainID() {
		return nil, fmt.Errorf("wrong chain ID")
	}
	return json.Marshal(v)
}

// DecodeTrustedTransaction implements core.TrustedDecoder: DecodeTransaction
// without signature verification, for records this node already validated.
func (p *protocol) DecodeTrustedTransaction(data []byte) (core.Transaction, error) {
	var t Transaction
	if e := jsoncodec.Strict(data, &t); e != nil {
		return nil, e
	}
	if t.ChainID != p.ChainID() {
		return nil, fmt.Errorf("wrong chain ID")
	}
	canonical, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, data) {
		return nil, fmt.Errorf("noncanonical transaction encoding")
	}
	return trusted.KVTransaction(t)
}

// DecodeTrustedBlock implements core.TrustedDecoder: DecodeBlock without
// transaction signature verification, for blocks this node already validated.
func (p *protocol) DecodeTrustedBlock(data []byte) (core.Block, error) {
	var b Block
	if e := jsoncodec.Strict(data, &b); e != nil {
		return nil, e
	}
	if b.Header.ChainID != p.ChainID() {
		return nil, fmt.Errorf("wrong chain")
	}
	canonical, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, data) {
		return nil, fmt.Errorf("noncanonical block encoding")
	}
	return wrapTrustedBlock(b)
}
func (p *protocol) DecodeTransaction(data []byte) (core.Transaction, error) {
	var t Transaction
	if e := jsoncodec.Strict(data, &t); e != nil {
		return nil, e
	}
	if e := t.Verify(p.ChainID()); e != nil {
		return nil, e
	}
	canonical, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, data) {
		return nil, fmt.Errorf("noncanonical transaction encoding")
	}
	return WrapTransaction(t)
}
func (p *protocol) EncodeBlock(b core.Block) ([]byte, error) {
	v, e := UnwrapBlock(b)
	if e != nil {
		return nil, e
	}
	if v.Header.ChainID != p.ChainID() {
		return nil, fmt.Errorf("wrong chain")
	}
	return json.Marshal(v)
}
func (p *protocol) DecodeBlock(data []byte) (core.Block, error) {
	var b Block
	if e := jsoncodec.Strict(data, &b); e != nil {
		return nil, e
	}
	if b.Header.ChainID != p.ChainID() {
		return nil, fmt.Errorf("wrong chain")
	}
	canonical, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, data) {
		return nil, fmt.Errorf("noncanonical block encoding")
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
		out[i], e = trusted.KVTransaction(t)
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
	b, err := p.finalizeUnsealed(ctx, d, r)
	if err != nil {
		return nil, err
	}
	return p.Seal(ctx, b)
}
func (p *protocol) finalizeUnsealed(ctx context.Context, d core.Block, r core.ExecutionResult) (core.Block, error) {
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
	final, e := p.finalizeUnsealed(ctx, draft, r)
	if e != nil {
		return e
	}
	fv, _ := UnwrapBlock(final)
	fv.Nonce = bv.Nonce
	final, e = WrapBlock(fv)
	if e != nil {
		return e
	}
	if _, e = p.Work(b); e != nil {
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

// Parent reports the protocol ancestry cursor.
// AllowsSideBranchPruning declares that powkv has parent-only block references
// and its validation does not consult unrelated historical blocks.
func (p *protocol) AllowsSideBranchPruning() bool { return true }

func (p *protocol) Parent(b core.Block) (core.ID, error) {
	v, e := UnwrapBlock(b)
	if e != nil {
		return "", e
	}
	if v.Header.Height == 0 {
		if _, err := p.Work(b); err != nil {
			return "", err
		}
		return "", nil
	}
	return core.ID(string(v.Header.Parent[:])), nil
}

// Work assigns constant work to valid blocks. Genesis has zero work.
func (p *protocol) Work(b core.Block) (*big.Int, error) {
	v, e := UnwrapBlock(b)
	if e != nil {
		return nil, e
	}
	if v.Header.ChainID != p.ChainID() {
		return nil, fmt.Errorf("wrong chain")
	}
	if v.Header.Height == 0 {
		g, _, e := p.Genesis(context.Background())
		if e != nil {
			return nil, e
		}
		if b.ID() != g.ID() {
			return nil, fmt.Errorf("invalid genesis")
		}
		return new(big.Int), nil
	}
	if len(b.ID()) != 32 || b.ID()[0] != 0 {
		return nil, fmt.Errorf("invalid proof of work")
	}
	return big.NewInt(256), nil
}

// Seal searches an eight-bit target. This is a development difficulty only.
func (p *protocol) Seal(ctx context.Context, b core.Block) (core.Block, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	v, e := UnwrapBlock(b)
	if e != nil {
		return nil, e
	}
	if v.Header.ChainID != p.ChainID() {
		return nil, fmt.Errorf("wrong chain")
	}
	if _, e = p.Work(b); e == nil {
		return b, nil
	}
	if v.Header.Height == 0 {
		return nil, fmt.Errorf("invalid genesis")
	}
	var seed [8]byte
	if _, err := rand.Read(seed[:]); err != nil {
		return nil, err
	}
	v.Nonce = binary.BigEndian.Uint64(seed[:])
	// Transaction/body commitments are invariant during nonce search. Hash the
	// validated header once rather than rehash and verify a maximal transaction
	// for every nonce attempt.
	base, e := (kv.Block{Header: v.Header, Transactions: v.Transactions}).ID()
	if e != nil {
		return nil, e
	}
	prefix := append([]byte("gochainkit/powkv/block/v1\x00"), base[:]...)
	for {
		if e = ctx.Err(); e != nil {
			return nil, e
		}
		data := binary.BigEndian.AppendUint64(prefix[:len(prefix):len(prefix)], v.Nonce)
		candidate := sha256.Sum256(data)
		if candidate[0] == 0 {
			return WrapBlock(v)
		}
		if v.Nonce == math.MaxUint64 {
			return nil, fmt.Errorf("nonce exhausted")
		}
		v.Nonce++
	}
}

// CheckAdmission uses KV nonce admission; PoW envelopes do not change it.
func (p *protocol) CheckAdmission(ctx context.Context, _ core.ChainStore, _ core.Block, state core.StateReader, t core.Transaction) (core.Admission, error) {
	return kv.CheckAdmission(ctx, p.ChainID(), state, t)
}

var _ core.AdmissionChecker = (*protocol)(nil)

// BlockHeight reports the header height (genesis is 0) for monitoring and
// height queries.
func (p *protocol) BlockHeight(b core.Block) (uint64, error) {
	v, e := UnwrapBlock(b)
	return v.Header.Height, e
}
