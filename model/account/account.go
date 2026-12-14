// Package account implements signed balance/nonce transfers independently of
// consensus, with the shard routing rules of docs/sharding/protocol.md D4–D6.
package account

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

type Config struct {
	Network     string
	Allocations []assetcap.Allocation
	// Signatures checks transaction signatures (ed25519/gck-domain-v1) under
	// Domain(chain); required.
	Signatures signcap.Verifier
	// Shard enables cross-shard transfers and claims; nil keeps a plain chain.
	Shard *ShardConfig
	// Verifier checks claim source proofs; required with Shard.
	Verifier shardcap.SourceVerifier
}
type Engine struct {
	network     string
	allocations []assetcap.Allocation
	signatures  signcap.Verifier
	shard       *ShardConfig
	verifier    shardcap.SourceVerifier
	chain       atomic.Pointer[core.ID]
}

// Transaction kinds (protocol.md D4). Zero is the plain transfer.
const (
	KindTransfer  uint8 = 0
	KindXTransfer uint8 = 2
	KindClaim     uint8 = 5
)

// KeyAlgorithm is the only account key suite; the address is sha256(key).
const KeyAlgorithm = "ed25519/gck-domain-v1"

// Transaction v2 (protocol.md D4). Signed kinds sign the canonical JSON
// without Signature under Domain(chain), where chain is the shard's genesis
// binding, so a transaction never verifies on another shard or platform.
// Shard is the executing shard: home(sender) for signed kinds, the
// destination for claims, 0 on an unsharded chain.
type Transaction struct {
	Kind                 uint8 `json:",omitempty"`
	Shard                uint32
	Nonce                uint64
	To                   assetcap.Address
	Amount, Fee          uint64
	PublicKey, Signature []byte
	// Claim is the payload of KindClaim; claims are unsigned.
	Claim *shardcap.Claim `json:",omitempty"`
}
type transaction struct {
	value Transaction
	id    core.ID
}

// WrongShardError reports a transaction or address that belongs to another
// shard (D6). It is invalid everywhere except shard Expected, so it matches
// core.ErrInvalidTransaction; HTTP maps it to 421 Misdirected Request.
type WrongShardError struct{ Shard, Expected uint32 }

func (e *WrongShardError) Error() string {
	return fmt.Sprintf("wrong shard: belongs to shard %d, this is shard %d", e.Expected, e.Shard)
}
func (e *WrongShardError) Is(target error) bool { return target == core.ErrInvalidTransaction }

// WrongShard returns the shard the request belongs to.
func (e *WrongShardError) WrongShard() uint32 { return e.Expected }

// Domain is the signing domain of account transactions on chain.
func Domain(chain core.ID) signcap.Domain {
	return signcap.Domain{Chain: chain, Purpose: "account/tx", Version: "2"}
}

func (t *transaction) ID() core.ID { return t.id }
func (t Transaction) clone() Transaction {
	t.PublicKey = bytes.Clone(t.PublicKey)
	t.Signature = bytes.Clone(t.Signature)
	t.Claim = cloneClaim(t.Claim)
	return t
}

// Sender is the account paying for a signed transaction.
func (t Transaction) Sender() assetcap.Address { return asset.AddressOf(t.PublicKey) }

// SigningPayload checks the structure and returns the signed bytes; claims
// are unsigned and return nil.
func (t Transaction) SigningPayload() ([]byte, error) {
	if t.Kind == KindClaim {
		return nil, checkClaimShape(t)
	}
	if t.Kind != KindTransfer && t.Kind != KindXTransfer || t.Claim != nil {
		return nil, fmt.Errorf("invalid account transaction kind")
	}
	if t.Nonce == 0 || t.Amount == 0 || len(t.PublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid account transaction")
	}
	if _, err := asset.Add(t.Amount, t.Fee); err != nil {
		return nil, err
	}
	t.Signature = nil
	return json.Marshal(t)
}

// Sign sets PublicKey and Signature with s for chain: the shard's genesis
// binding, published by nodes as /v1/node protocol.version "1/<hex>".
func (t *Transaction) Sign(ctx context.Context, s signcap.Signer, chain core.ID) error {
	if t == nil || s == nil || chain == "" {
		return fmt.Errorf("transaction, signer and chain required")
	}
	key, err := s.PublicKey(ctx)
	if err != nil {
		return err
	}
	if key.Algorithm != KeyAlgorithm {
		return fmt.Errorf("account keys use %s", KeyAlgorithm)
	}
	t.PublicKey = bytes.Clone(key.Bytes)
	payload, err := t.SigningPayload()
	if err != nil {
		return err
	}
	if payload == nil {
		return fmt.Errorf("claims are unsigned")
	}
	t.Signature, err = s.Sign(ctx, Domain(chain), payload)
	return err
}

// Wrap checks the structure and derives the chain-bound transaction ID:
// sha256("gochainkit/account/tx/v2\0" ‖ chain ‖ canonical JSON). It does not
// verify the signature; the engine does on decode and validation.
func Wrap(t Transaction, chain core.ID) (core.Transaction, error) {
	if chain == "" {
		return nil, fmt.Errorf("account chain required")
	}
	if _, err := t.SigningPayload(); err != nil {
		return nil, err
	}
	data, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write([]byte("gochainkit/account/tx/v2\x00"))
	h.Write([]byte(chain))
	h.Write(data)
	return &transaction{value: t.clone(), id: core.ID(string(h.Sum(nil)))}, nil
}
func Unwrap(t core.Transaction) (Transaction, error) {
	v, ok := t.(*transaction)
	if !ok || v == nil {
		return Transaction{}, fmt.Errorf("not an account transaction")
	}
	return v.value.clone(), nil
}
func New(c Config) (*Engine, error) {
	if c.Network == "" || len(c.Network) > 128 {
		return nil, fmt.Errorf("account network required")
	}
	if c.Signatures == nil {
		return nil, fmt.Errorf("account signature verifier required")
	}
	seen := map[assetcap.Address]bool{}
	var supply uint64
	for _, a := range c.Allocations {
		if seen[a.Address] || a.Amount == 0 {
			return nil, fmt.Errorf("invalid genesis allocation")
		}
		seen[a.Address] = true
		var err error
		supply, err = asset.Add(supply, a.Amount)
		if err != nil {
			return nil, err
		}
	}
	if err := checkShardConfig(c); err != nil {
		return nil, err
	}
	return &Engine{network: c.Network, allocations: append([]assetcap.Allocation(nil), c.Allocations...), signatures: c.Signatures, shard: c.Shard, verifier: c.Verifier}, nil
}

// BindChain fixes the chain ID used as signing domain and transaction ID
// prefix. The composed protocol calls it once with its genesis binding,
// which commits to this engine's genesis, so it cannot be a constructor input.
func (e *Engine) BindChain(chain core.ID) error {
	if chain == "" {
		return fmt.Errorf("account chain required")
	}
	if !e.chain.CompareAndSwap(nil, &chain) && *e.chain.Load() != chain {
		return fmt.Errorf("account engine already bound to another chain")
	}
	return nil
}

// Chain returns the bound chain ID, or "" before BindChain.
func (e *Engine) Chain() core.ID {
	if c := e.chain.Load(); c != nil {
		return *c
	}
	return ""
}

// check applies the routing rules of D6 first, so a misdirected transaction
// reports its shard (421) instead of a signature failure under this shard's
// domain, then verifies the signature.
func (e *Engine) check(ctx context.Context, t Transaction) error {
	payload, err := t.SigningPayload()
	if err != nil {
		return err
	}
	if err = e.checkKind(t); err != nil {
		return err
	}
	if t.Kind == KindClaim {
		return nil
	}
	chain := e.Chain()
	if chain == "" {
		return fmt.Errorf("account engine not bound to a chain")
	}
	if err = e.signatures.Verify(ctx, signcap.PublicKey{Algorithm: KeyAlgorithm, Bytes: t.PublicKey}, Domain(chain), payload, t.Signature); err != nil {
		return fmt.Errorf("invalid account signature: %w", err)
	}
	return nil
}
func (e *Engine) Protocol() core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: "account", Version: "2", Network: e.network}
}
func key(address assetcap.Address) string { return "model/account/address/" + string(address[:]) }
func encodeAccount(balance, nonce uint64) []byte {
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, balance), nonce)
}
func read(ctx context.Context, state *view.View, address assetcap.Address) (uint64, uint64, error) {
	data, ok, err := state.Get(ctx, key(address))
	if err != nil || !ok {
		return 0, 0, err
	}
	if len(data) != 16 {
		return 0, 0, fmt.Errorf("corrupt account record")
	}
	return binary.BigEndian.Uint64(data[:8]), binary.BigEndian.Uint64(data[8:]), nil
}

// Account contains the balance and sequence at one state snapshot.
type Account = query.AccountState

func (e *Engine) ReadAccount(ctx context.Context, s core.StateReader, address assetcap.Address) (Account, error) {
	return ReadAccount(ctx, s, address)
}

// ReadAccount reads one address without enumerating unrelated state. Missing
// addresses have zero balance and nonce, as in transaction execution.
func ReadAccount(ctx context.Context, s core.StateReader, address assetcap.Address) (Account, error) {
	data, err := s.Get(ctx, []byte(key(address)))
	if err == core.ErrNotFound {
		return Account{}, nil
	}
	if err != nil {
		return Account{}, err
	}
	if len(data) != 16 {
		return Account{}, fmt.Errorf("corrupt account record")
	}
	return Account{Balance: binary.BigEndian.Uint64(data[:8]), Nonce: binary.BigEndian.Uint64(data[8:])}, nil
}
func Balance(ctx context.Context, s core.StateReader, address assetcap.Address) (uint64, error) {
	a, err := ReadAccount(ctx, s, address)
	return a.Balance, err
}
func (e *Engine) Genesis(ctx context.Context) (map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	state := map[string][]byte{}
	for _, a := range e.allocations {
		state[key(a.Address)] = encodeAccount(a.Amount, 0)
	}
	return state, nil
}
func (e *Engine) EncodeTransaction(tx core.Transaction) ([]byte, error) {
	t, err := Unwrap(tx)
	if err != nil {
		return nil, err
	}
	if _, err := t.SigningPayload(); err != nil {
		return nil, err
	}
	return json.Marshal(t)
}
func (e *Engine) DecodeTransaction(data []byte) (core.Transaction, error) {
	if len(data) > MaxClaimBytes {
		return nil, fmt.Errorf("account transaction too large")
	}
	var t Transaction
	if err := jsoncodec.Canonical(data, &t); err != nil {
		return nil, err
	}
	if t.Kind != KindClaim && len(data) > MaxTransactionBytes {
		return nil, fmt.Errorf("account transaction too large")
	}
	if err := e.check(context.Background(), t); err != nil {
		return nil, err
	}
	return Wrap(t, e.Chain())
}
func (e *Engine) ValidateTransaction(ctx context.Context, tx core.Transaction) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t, err := Unwrap(tx)
	if err == nil {
		err = e.check(ctx, t)
	}
	if err == nil {
		var w core.Transaction
		if w, err = Wrap(t, e.Chain()); err == nil && w.ID() != tx.ID() {
			err = fmt.Errorf("transaction ID is bound to another chain")
		}
	}
	if err != nil {
		var wrong *WrongShardError
		if errors.As(err, &wrong) {
			return err
		}
		return fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
	}
	return nil
}
func (e *Engine) Execute(ctx context.Context, parent core.StateReader, txs []core.Transaction) (model.Transition, error) {
	state := view.New(parent)
	out := model.Transition{Writes: map[string][]byte{}}
	var fees uint64
	var flow supplyFlow
	for _, tx := range txs {
		if err := e.ValidateTransaction(ctx, tx); err != nil {
			if ctx.Err() != nil {
				return model.Transition{}, err
			}
			// Builders drop rejected transactions; importers reject the block.
			return model.Transition{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
		}
		t, _ := Unwrap(tx)
		if t.Kind == KindClaim {
			credited, err := e.executeClaim(ctx, state, tx, t)
			if err != nil {
				return model.Transition{}, err
			}
			if flow.in, err = asset.Add(flow.in, credited); err != nil {
				return model.Transition{}, err
			}
			out.Receipts = append(out.Receipts, core.Receipt{TransactionID: tx.ID(), Data: []byte{KindClaim}})
			continue
		}
		sender := t.Sender()
		balance, nonce, err := read(ctx, state, sender)
		if err != nil {
			return model.Transition{}, err
		}
		reject := func(disposition core.TransactionDisposition, cause string) (model.Transition, error) {
			return model.Transition{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: disposition, Cause: fmt.Errorf("%s", cause)}
		}
		if nonce == ^uint64(0) || t.Nonce <= nonce {
			return reject(core.TransactionRejected, "nonce already consumed")
		}
		if t.Nonce != nonce+1 {
			return reject(core.TransactionDeferred, "nonce predecessor missing")
		}
		cost, _ := asset.Add(t.Amount, t.Fee)
		if balance < cost {
			return reject(core.TransactionDeferred, "insufficient balance")
		}
		// Apply sender first so a self-transfer debits only the fee.
		state.Set(key(sender), encodeAccount(balance-cost, t.Nonce))
		if t.Kind == KindXTransfer {
			msg, err := e.emit(ctx, state, tx, sender, t)
			if err != nil {
				return model.Transition{}, err
			}
			// Both totals are bounded by the 2^63 genesis supply.
			fees, _ = asset.Add(fees, t.Fee)
			flow.out, _ = asset.Add(flow.out, t.Amount)
			out.Receipts = append(out.Receipts, core.Receipt{TransactionID: tx.ID(), Data: append([]byte{KindXTransfer}, msg.Encode()...)})
			continue
		}
		receiverBalance, receiverNonce, err := read(ctx, state, t.To)
		if err != nil {
			return model.Transition{}, err
		}
		receiverBalance, err = asset.Add(receiverBalance, t.Amount)
		if err != nil {
			return reject(core.TransactionRejected, "recipient balance overflow")
		}
		state.Set(key(t.To), encodeAccount(receiverBalance, receiverNonce))
		fees, err = asset.Add(fees, t.Fee)
		if err != nil {
			return reject(core.TransactionRejected, "fee total overflow")
		}
		out.Receipts = append(out.Receipts, core.Receipt{TransactionID: tx.ID(), Data: []byte{1}})
	}
	if e.shard != nil {
		flow.burned = fees
		if err := addSupply(ctx, state, flow); err != nil {
			return model.Transition{}, err
		}
	}
	out.Writes, _ = state.Changes()
	out.Effects = []model.Effect{asset.Fee(fees)}
	return out, nil
}
func (e *Engine) Credit(ctx context.Context, parent core.StateReader, mint assetcap.Mint) (model.Transition, error) {
	if err := ctx.Err(); err != nil {
		return model.Transition{}, err
	}
	if mint.ID == "" || mint.Amount == 0 {
		return model.Transition{}, fmt.Errorf("invalid mint")
	}
	state := view.New(parent)
	marker := "model/account/mint/" + string(mint.ID)
	if exists, err := state.Has(ctx, marker); err != nil {
		return model.Transition{}, err
	} else if exists {
		return model.Transition{}, fmt.Errorf("mint already applied")
	}
	balance, nonce, err := read(ctx, state, mint.To)
	if err != nil {
		return model.Transition{}, err
	}
	balance, err = asset.Add(balance, mint.Amount)
	if err != nil {
		return model.Transition{}, err
	}
	return model.Transition{Writes: map[string][]byte{key(mint.To): encodeAccount(balance, nonce), marker: []byte{1}}}, nil
}

var _ assetcap.Currency = (*Engine)(nil)

// CheckAdmission applies the execution nonce and balance rules to one
// transaction at head: consumed nonces are rejected; a later nonce is deferred
// with its predecessor gap; the next nonce is deferred until balance covers it.
func (e *Engine) CheckAdmission(ctx context.Context, s core.StateReader, tx core.Transaction, _ model.ExecutionContext) (core.Admission, error) {
	if err := e.ValidateTransaction(ctx, tx); err != nil {
		return core.Admission{}, err
	}
	t, _ := Unwrap(tx)
	if t.Kind == KindClaim {
		return e.admitClaim(ctx, s, tx, t)
	}
	sender := t.Sender()
	a, err := ReadAccount(ctx, s, sender)
	if err != nil {
		return core.Admission{}, err
	}
	if a.Nonce == ^uint64(0) || t.Nonce <= a.Nonce {
		return core.Admission{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("nonce already consumed")}
	}
	out := core.Admission{Sender: string(sender[:]), Gap: t.Nonce - a.Nonce - 1}
	cost, _ := asset.Add(t.Amount, t.Fee)
	out.Deferred = out.Gap != 0 || a.Balance < cost
	return out, nil
}

var _ model.Admitter = (*Engine)(nil)
