// Package account implements signed balance/nonce transfers independently of consensus.
package account

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

type Config struct {
	Network     string
	Allocations []assetcap.Allocation
	// Shard enables cross-shard transfers and claims; nil keeps a plain chain.
	Shard *ShardConfig
	// Verifier checks claim source proofs; required with Shard.
	Verifier shardcap.SourceVerifier
}
type Engine struct {
	network     string
	allocations []assetcap.Allocation
	shard       *ShardConfig
	verifier    shardcap.SourceVerifier
}

// Transaction kinds (protocol.md D4). Zero is the plain transfer.
const (
	KindTransfer  uint8 = 0
	KindXTransfer uint8 = 2
	KindClaim     uint8 = 5
)

type Transaction struct {
	Network              string
	Kind                 uint8 `json:",omitempty"`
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

func (t *transaction) ID() core.ID { return t.id }
func (t Transaction) clone() Transaction {
	t.PublicKey = bytes.Clone(t.PublicKey)
	t.Signature = bytes.Clone(t.Signature)
	t.Claim = cloneClaim(t.Claim)
	return t
}
func (t Transaction) payload() ([]byte, error) {
	if t.Kind == KindClaim {
		return nil, checkClaimShape(t)
	}
	if t.Kind != KindTransfer && t.Kind != KindXTransfer || t.Claim != nil {
		return nil, fmt.Errorf("invalid account transaction kind")
	}
	if t.Network == "" || len(t.Network) > 128 || t.Nonce == 0 || t.Amount == 0 || len(t.PublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid account transaction")
	}
	if _, err := asset.Add(t.Amount, t.Fee); err != nil {
		return nil, err
	}
	t.Signature = nil
	data, err := json.Marshal(t)
	return append([]byte("gochainkit/account/sign/v1\x00"), data...), err
}
func (t *Transaction) Sign(key ed25519.PrivateKey) error {
	if t == nil || len(key) != ed25519.PrivateKeySize || !bytes.Equal(ed25519.NewKeyFromSeed(key[:32]), key) {
		return fmt.Errorf("invalid private key")
	}
	t.PublicKey = bytes.Clone(key[32:])
	payload, err := t.payload()
	if err != nil {
		return err
	}
	t.Signature = ed25519.Sign(key, payload)
	return nil
}
func verify(t Transaction, network string) error {
	if t.Network != network {
		return fmt.Errorf("wrong account network")
	}
	payload, err := t.payload()
	if err != nil || t.Kind == KindClaim {
		return err
	}
	if len(t.Signature) != ed25519.SignatureSize || !ed25519.Verify(t.PublicKey, payload, t.Signature) {
		return fmt.Errorf("invalid account signature")
	}
	return nil
}
func Wrap(t Transaction) (core.Transaction, error) {
	if err := verify(t, t.Network); err != nil {
		return nil, err
	}
	data, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	id := sha256.Sum256(append([]byte("gochainkit/account/tx/v1\x00"), data...))
	return &transaction{value: t.clone(), id: core.ID(string(id[:]))}, nil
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
	return &Engine{network: c.Network, allocations: append([]assetcap.Allocation(nil), c.Allocations...), shard: c.Shard, verifier: c.Verifier}, nil
}
func (e *Engine) Protocol() core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: "account", Version: "1", Network: e.network}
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
	if err := verify(t, e.network); err != nil {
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

	tx, err := Wrap(t)
	if err != nil {
		return nil, err
	}
	if err := verify(t, e.network); err != nil {
		return nil, err
	}
	if err := e.checkKind(t); err != nil {
		return nil, err
	}
	return tx, nil
}
func (e *Engine) ValidateTransaction(ctx context.Context, tx core.Transaction) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t, err := Unwrap(tx)
	if err == nil {
		err = verify(t, e.network)
	}
	if err == nil {
		err = e.checkKind(t)
	}
	if err != nil {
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
			return model.Transition{}, err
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
		sender := asset.AddressOf(t.PublicKey)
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
	sender := asset.AddressOf(t.PublicKey)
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
