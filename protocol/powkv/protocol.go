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
	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/protocol/internal/scheme"
	"github.com/lengzhao/GoChainKit/protocol/internal/trusted"
	kv "github.com/lengzhao/GoChainKit/protocol/kv"
	"math"
	"math/big"
)

type Config struct {
	ChainID string `json:"chainID"`
	// StateCommitment selects the state-root scheme: "flat/v1" (default) or
	// "state-tree/v1". It is a chain rule bound into the protocol version
	// ("1" / "2") and every block header version.
	StateCommitment string `json:"stateCommitment,omitempty"`
}
type protocol struct {
	network string
	scheme  scheme.Scheme
}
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
	if c.ChainID == "" || len(c.ChainID) > MaxChainIDBytes {
		return nil, fmt.Errorf("invalid chainID")
	}
	sc, e := scheme.Parse(c.StateCommitment)
	if e != nil {
		return nil, e
	}
	return &protocol{network: c.ChainID, scheme: sc}, nil
}
func (p *protocol) Protocol() core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: "powkv", Version: fmt.Sprint(uint32(p.scheme)), Network: p.network}
}

// EncodeTransaction checks the chain binding only: every transaction value was
// signature-checked when it was wrapped, or is a trusted read (TrustedDecoder).
func (p *protocol) EncodeTransaction(t core.Transaction) ([]byte, error) {
	v, e := UnwrapTransaction(t)
	if e != nil {
		return nil, e
	}
	if v.ChainID != p.network {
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
	if t.ChainID != p.network {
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
	if b.Header.ChainID != p.network {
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
	if e := t.Verify(p.network); e != nil {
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
func (p *protocol) ValidateTransaction(ctx context.Context, t core.Transaction) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	v, e := UnwrapTransaction(t)
	if e != nil {
		return e
	}
	return v.Verify(p.network)
}
func (p *protocol) EncodeBlock(b core.Block) ([]byte, error) {
	v, e := UnwrapBlock(b)
	if e != nil {
		return nil, e
	}
	if v.Header.ChainID != p.network {
		return nil, fmt.Errorf("wrong chain")
	}
	return json.Marshal(v)
}
func (p *protocol) DecodeBlock(data []byte) (core.Block, error) {
	var b Block
	if e := jsoncodec.Strict(data, &b); e != nil {
		return nil, e
	}
	if b.Header.ChainID != p.network {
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

// CommitState follows the configured scheme: flat/v1 rehashes the full state
// (O(state)); state-tree/v1 extends the parent tree (O(changes × depth)).
func (p *protocol) CommitState(ctx context.Context, base core.StateReader, writes map[string][]byte, deletes []string) (core.Commitment, error) {
	h, e := p.stateRoot(ctx, base, writes, deletes)
	if e != nil {
		return "", e
	}
	return core.Commitment(string(h[:])), nil
}
func (p *protocol) stateRoot(ctx context.Context, base core.StateReader, writes map[string][]byte, deletes []string) (Hash, error) {
	if p.scheme == scheme.Tree {
		return scheme.TreeRoot(ctx, base, writes, deletes)
	}
	s, e := core.MaterializeState(ctx, base, writes, deletes)
	if e != nil {
		return Hash{}, e
	}
	return StateRoot(s), nil
}
func (p *protocol) Genesis(ctx context.Context) (core.Block, map[string][]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, nil, e
	}
	s := map[string][]byte{}
	r, _ := TransactionRoot(nil)
	root, e := p.stateRoot(ctx, nil, s, nil)
	if e != nil {
		return nil, nil, e
	}
	b, e := WrapBlock(Block{Header: BlockHeader{Version: uint32(p.scheme), ChainID: p.network, TransactionRoot: r, StateRoot: root, ReceiptRoot: ReceiptRoot(nil)}})
	return b, s, e
}
func (p *protocol) Draft(ctx context.Context, parent core.Block, txs []core.Transaction) (core.Block, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	v, e := UnwrapBlock(parent)
	if e != nil {
		return nil, e
	}
	if v.Header.ChainID != p.network || v.Header.Height == math.MaxUint64 {
		return nil, fmt.Errorf("invalid parent")
	}
	id, _ := v.ID()
	b := Block{Header: BlockHeader{Version: uint32(p.scheme), ChainID: p.network, Height: v.Header.Height + 1, Parent: id}}
	for _, t := range txs {
		if e = p.ValidateTransaction(ctx, t); e != nil {
			return nil, e
		}
		x, _ := UnwrapTransaction(t)
		b.Transactions = append(b.Transactions, x)
	}
	b.Header.TransactionRoot, e = TransactionRoot(b.Transactions)
	if e != nil {
		return nil, e
	}
	return WrapBlock(b)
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
	if v.Header.ChainID != p.network || r.Parent != core.ID(string(v.Header.Parent[:])) || r.BlockID != d.ID() || len(r.StateRoot) != 32 {
		return nil, fmt.Errorf("execution binding mismatch")
	}
	if len(r.Receipts) != len(v.Transactions) {
		return nil, fmt.Errorf("receipt count")
	}
	for i, t := range v.Transactions {
		id, _ := t.ID()
		if r.Receipts[i].TransactionID != core.ID(string(id[:])) {
			return nil, fmt.Errorf("receipt transaction mismatch")
		}
	}
	copy(v.Header.StateRoot[:], []byte(r.StateRoot))
	v.Header.ReceiptRoot, e = receiptRoot(r.Receipts)
	if e != nil {
		return nil, e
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
	if pv.Header.Height == math.MaxUint64 || bv.Header.Height != pv.Header.Height+1 || bv.Header.Version != uint32(p.scheme) || bv.Header.ChainID != p.network || pv.Header.ChainID != p.network || core.ID(string(bv.Header.Parent[:])) != parent.ID() {
		return fmt.Errorf("invalid ancestry")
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
	if pv.Header.Version != uint32(p.scheme) || bv.Header.Version != uint32(p.scheme) || pv.Header.ChainID != p.network || bv.Header.ChainID != p.network {
		return fmt.Errorf("invalid candidate protocol")
	}
	if core.ID(string(bv.Header.Parent[:])) != parent.ID() {
		return core.ErrConflict
	}
	if pv.Header.Height == math.MaxUint64 || bv.Header.Height != pv.Header.Height+1 {
		return fmt.Errorf("invalid candidate height")
	}
	return nil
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
	if v.Header.ChainID != p.network {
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
	if v.Header.ChainID != p.network {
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
	return kv.CheckAdmission(ctx, p.network, state, t)
}

var _ core.AdmissionChecker = (*protocol)(nil)

// BlockHeight reports the header height (genesis is 0) for monitoring and
// height queries.
func (p *protocol) BlockHeight(b core.Block) (uint64, error) {
	v, e := UnwrapBlock(b)
	return v.Header.Height, e
}
