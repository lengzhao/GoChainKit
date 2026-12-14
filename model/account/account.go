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
	capstate "github.com/lengzhao/GoChainKit/cap/state"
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
	// Contracts enables deploy and call transactions; nil rejects them.
	Contracts *ContractConfig
}
type Engine struct {
	network     string
	allocations []assetcap.Allocation
	shard       *ShardConfig
	verifier    shardcap.SourceVerifier
	contracts   *contracts
}

// Transaction kinds (protocol.md D4). Zero is the plain transfer.
const (
	KindTransfer  uint8 = 0
	KindXTransfer uint8 = 2
	KindDeploy    uint8 = 3
	KindCall      uint8 = 4
	KindClaim     uint8 = 5
)

// Transaction is a transfer, cross-shard transfer, deployment, contract call
// or claim. Contract fields are omitted from other kinds' encodings, so their
// bytes, signatures and IDs do not depend on contract support. A contract
// transaction moves no Amount; Fee caps what it pays, GasUsed times the chain
// gas price (see contract.go).
type Transaction struct {
	Network     string
	Kind        uint8 `json:",omitempty"`
	Nonce       uint64
	To          assetcap.Address
	Amount, Fee uint64
	// Code is a deploy package compressed with CompressCode; Salt (empty or
	// 32 bytes) enters the deployment address.
	Code []byte `json:",omitempty"`
	Salt []byte `json:",omitempty"`
	// Input is the EncodeCall input of a call to contract To.
	Input                []byte `json:",omitempty"`
	GasLimit             uint64 `json:",omitempty"`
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
	t.Code = bytes.Clone(t.Code)
	t.Salt = bytes.Clone(t.Salt)
	t.Input = bytes.Clone(t.Input)
	return t
}
func (t Transaction) payload() ([]byte, error) {
	if t.Kind == KindClaim {
		return nil, checkClaimShape(t)
	}
	if t.Kind != KindTransfer && t.Kind != KindXTransfer && !t.isContract() || t.Claim != nil {
		return nil, fmt.Errorf("invalid account transaction kind")
	}
	if t.Network == "" || len(t.Network) > 128 || t.Nonce == 0 || len(t.PublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid account transaction")
	}
	if err := t.checkShape(); err != nil {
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
	e := &Engine{network: c.Network, allocations: append([]assetcap.Allocation(nil), c.Allocations...), shard: c.Shard, verifier: c.Verifier}
	if c.Contracts != nil {
		var err error
		if e.contracts, err = newContracts(*c.Contracts); err != nil {
			return nil, err
		}
	}
	return e, nil
}

// Protocol binds contract support: the runtime identity and gas schedule are
// consensus rules, so they enter the version and thereby the genesis binding.
func (e *Engine) Protocol() core.ProtocolDescriptor {
	version := "1"
	if e.contracts != nil {
		version += "+contract/" + e.contracts.binding
	}
	return core.ProtocolDescriptor{Name: "account", Version: version, Network: e.network}
}
func key(address assetcap.Address) string { return "model/account/address/" + string(address[:]) }
func encodeAccount(balance, nonce uint64) []byte {
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, balance), nonce)
}
func read(ctx context.Context, state getter, address assetcap.Address) (uint64, uint64, error) {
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
	if err := e.validate(t); err != nil {
		return nil, err
	}
	return json.Marshal(t)
}
func (e *Engine) DecodeTransaction(data []byte) (core.Transaction, error) {
	if len(data) > e.maxEncoded() {
		return nil, fmt.Errorf("account transaction too large")
	}
	var t Transaction
	if err := jsoncodec.Canonical(data, &t); err != nil {
		return nil, err
	}
	if len(data) > maxEncoded(t.Kind) {
		return nil, fmt.Errorf("account transaction too large")
	}

	tx, err := Wrap(t)
	if err != nil {
		return nil, err
	}
	if err := e.validate(t); err != nil {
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
		err = e.validate(t)
	}
	if err == nil {
		err = e.checkKind(t)
	}
	if err != nil {
		return fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
	}
	return nil
}

// validate applies signature, network and contract limits to one transaction.
func (e *Engine) validate(t Transaction) error {
	if err := verify(t, e.network); err != nil {
		return err
	}
	if t.isContract() {
		if e.contracts == nil {
			return fmt.Errorf("contract transactions disabled")
		}
		return e.contracts.validate(t)
	}
	return nil
}
func (e *Engine) Execute(ctx context.Context, parent core.StateReader, txs []core.Transaction) (model.Transition, error) {
	return e.ExecuteInContext(ctx, parent, txs, nil)
}

// ExecuteInContext runs a batch in order. Batches without contract
// transactions use a plain read-through view; a batch with one runs on a
// journal so each contract transaction can be rolled back on its own.
func (e *Engine) ExecuteInContext(ctx context.Context, parent core.StateReader, txs []core.Transaction, env model.ExecutionContext) (model.Transition, error) {
	var (
		st      store
		journal capstate.Journal
		v       *view.View
	)
	if e.contracts != nil && hasContract(txs) {
		var err error
		if journal, err = e.contracts.journals.New(ctx, stateReader{parent}); err != nil {
			return model.Transition{}, err
		}
		st = journal
	} else {
		v = view.New(parent)
		st = viewStore{v}
	}
	out := model.Transition{}
	var fees, gas uint64
	var flow supplyFlow
	for _, tx := range txs {
		if err := e.ValidateTransaction(ctx, tx); err != nil {
			return model.Transition{}, err
		}
		t, _ := Unwrap(tx)
		var (
			receipt []byte
			fee     uint64
			err     error
		)
		switch {
		case t.Kind == KindClaim:
			var credited uint64
			if credited, err = e.executeClaim(ctx, st, tx, t); err == nil {
				flow.in, err = asset.Add(flow.in, credited)
				receipt = []byte{KindClaim}
			}
		case t.isContract():
			receipt, fee, err = e.contracts.execute(ctx, e, journal, env, tx, t, &gas)
		default:
			var moved uint64
			receipt, fee, moved, err = e.transfer(ctx, st, tx, t)
			// Bounded by the 2^63 genesis supply.
			flow.out, _ = asset.Add(flow.out, moved)
		}
		if err != nil {
			return model.Transition{}, err
		}
		if fees, err = asset.Add(fees, fee); err != nil {
			return model.Transition{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("fee total overflow")}
		}
		out.Receipts = append(out.Receipts, core.Receipt{TransactionID: tx.ID(), Data: receipt})
	}
	if e.shard != nil {
		flow.burned = fees
		if err := addSupply(ctx, st, flow); err != nil {
			return model.Transition{}, err
		}
	}
	if journal != nil {
		changes, err := journal.Changes(ctx)
		if err != nil {
			return model.Transition{}, err
		}
		out.Writes, out.Deletes = changes.Writes, changes.Deletes
	} else {
		out.Writes, _ = v.Changes()
	}
	if out.Writes == nil {
		out.Writes = map[string][]byte{}
	}
	out.Effects = []model.Effect{asset.Fee(fees)}
	return out, nil
}

// RequiresExecutionContext reports whether contracts, which see the block
// height and time, are enabled.
func (e *Engine) RequiresExecutionContext() bool { return e.contracts != nil }

var _ model.ContextualEngine = (*Engine)(nil)

// transfer applies one signed transfer or cross-shard transfer and returns
// its receipt, fee and the amount sent to another shard.
func (e *Engine) transfer(ctx context.Context, st store, tx core.Transaction, t Transaction) ([]byte, uint64, uint64, error) {
	sender := asset.AddressOf(t.PublicKey)
	balance, nonce, err := read(ctx, st, sender)
	if err != nil {
		return nil, 0, 0, err
	}
	reject := func(disposition core.TransactionDisposition, cause string) ([]byte, uint64, uint64, error) {
		return nil, 0, 0, &core.TransactionError{TransactionID: tx.ID(), Disposition: disposition, Cause: fmt.Errorf("%s", cause)}
	}
	if nonce == ^uint64(0) || t.Nonce <= nonce {
		return reject(core.TransactionRejected, "nonce already consumed")
	}
	if t.Nonce != nonce+1 {
		return reject(core.TransactionDeferred, "nonce predecessor missing")
	}
	cost, _ := t.cost()
	if balance < cost {
		return reject(core.TransactionDeferred, "insufficient balance")
	}
	// Apply sender first so a self-transfer debits only the fee.
	if err := st.Set(ctx, key(sender), encodeAccount(balance-cost, t.Nonce)); err != nil {
		return nil, 0, 0, err
	}
	if t.Kind == KindXTransfer {
		msg, err := e.emit(ctx, st, tx, sender, t)
		if err != nil {
			return nil, 0, 0, err
		}
		return append([]byte{KindXTransfer}, msg.Encode()...), t.Fee, t.Amount, nil
	}
	receiverBalance, receiverNonce, err := read(ctx, st, t.To)
	if err != nil {
		return nil, 0, 0, err
	}
	receiverBalance, err = asset.Add(receiverBalance, t.Amount)
	if err != nil {
		return reject(core.TransactionRejected, "recipient balance overflow")
	}
	if err := st.Set(ctx, key(t.To), encodeAccount(receiverBalance, receiverNonce)); err != nil {
		return nil, 0, 0, err
	}
	return []byte{1}, t.Fee, 0, nil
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
	cost, _ := t.cost()
	out.Deferred = out.Gap != 0 || a.Balance < cost
	return out, nil
}

var _ model.Admitter = (*Engine)(nil)
