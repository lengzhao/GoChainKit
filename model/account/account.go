// Package account implements signed balance/nonce transfers independently of
// consensus, with the shard routing rules of docs/sharding/protocol.md D4–D6.
package account

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"

	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

type Config struct {
	Network     string
	Allocations []assetcap.Allocation
	// Signatures checks transaction signatures (ed25519/gck-domain-v1) under
	// Domain(chain); required.
	Signatures signcap.Verifier
	// Shard enables cross-shard transfers; nil keeps a plain chain.
	Shard *ShardConfig

	// Fees is this chain's fee table; empty charges no minimum.
	Fees FeeTable
	// Contracts enables deploy and call transactions; nil rejects them.
	Contracts *ContractConfig
}
type Engine struct {
	native      *system.Engine
	network     string
	allocations []assetcap.Allocation
	fees        FeeTable
	signatures  signcap.Verifier
	shard       *ShardConfig

	chain     atomic.Pointer[core.ID]
	contracts *contracts
	verified  *preparedCache
}

// Transaction kinds (protocol.md D4). Zero is the plain transfer.
const (
	KindTransfer uint8 = 0
	KindDeploy   uint8 = 1
	KindCall     uint8 = 2
)

const KeyAlgorithm = "ed25519/gck-domain-v1"

type transaction struct {
	value   Transaction
	id      core.ID
	chain   core.ID
	native  *system.Invocation
	cost    assetcap.Amount
	sender  assetcap.Address
	encoded []byte
	checked atomic.Pointer[preparedCache]
}

// WrongShardError reports a transaction or address that belongs to another
// shard (D6). It is invalid everywhere except shard Expected, so it matches
// core.ErrInvalidTransaction; HTTP maps it to 421 Misdirected Request.
type WrongShardError struct{ Shard, Expected uint64 }

func (e *WrongShardError) Error() string {
	return fmt.Sprintf("wrong shard: belongs to shard %d, this is shard %d", e.Expected, e.Shard)
}
func (e *WrongShardError) Is(target error) bool { return target == core.ErrInvalidTransaction }

// WrongShard returns the shard the request belongs to.
func (e *WrongShardError) WrongShard() uint64 { return e.Expected }

// Domain is the signing domain of account transactions on chain.
func Domain(chain core.ID) signcap.Domain {
	return signcap.Domain{Chain: chain, Purpose: "account/tx", Version: "8"}
}

func (t *transaction) ID() core.ID { return t.id }

// ShardID returns a pointer for Transaction.Shard and DstShard.
func ShardID(v uint64) *uint64 { return &v }

// Sender is the account paying for a signed transaction.
func (t Transaction) Sender() assetcap.Address { return asset.AddressOf(t.PublicKey) }

// SigningPayload checks the structure and returns the signed bytes.
func (t Transaction) SigningPayload() ([]byte, error) {
	if err := t.checkShape(); err != nil {
		return nil, err
	}

	return t.signingBytes()
}
func (t Transaction) signingBytes() ([]byte, error) {
	if t.Nonce == 0 || len(t.PublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid account transaction")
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

	t.Signature, err = s.Sign(ctx, Domain(chain), payload)
	return err
}

// Wrap checks the structure and derives the chain-bound transaction ID:
// sha256("gochainkit/account/tx/v8\0" ‖ chain ‖ canonical JSON). It does not
// verify the signature; the engine does on decode and validation.
func Wrap(t Transaction, chain core.ID) (core.Transaction, error) {
	if chain == "" {
		return nil, fmt.Errorf("account chain required")
	}
	return prepare(t, chain, nil)
}
func prepare(t Transaction, chain core.ID, raw []byte) (*transaction, error) {
	if raw == nil {
		// Wrap owns a deep copy. Wire decoding already allocated private data.
		switch v := t.Payload.(type) {
		case *TransferPayload:
			if v == nil {
				return nil, fmt.Errorf("nil transfer")
			}
		case *DeployPayload:
			if v == nil {
				return nil, fmt.Errorf("nil deploy")
			}
		case *CallPayload:
			if v == nil {
				return nil, fmt.Errorf("nil call")
			}
		}
		t = t.clone()
	}
	p, err := t.describe()
	if err != nil {
		return nil, err
	}
	if t.Nonce == 0 || len(t.PublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid account transaction")
	}
	data, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	if raw != nil && !bytes.Equal(data, raw) {
		return nil, fmt.Errorf("noncanonical JSON encoding")
	}
	p.sender = t.Sender()
	p.encoded = data
	p.chain = chain
	h := sha256.New()
	h.Write([]byte("gochainkit/account/tx/v8\x00"))
	h.Write([]byte(chain))
	h.Write(data)
	p.id = core.ID(h.Sum(nil))
	return p, nil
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
	if err := c.Fees.validate(); err != nil {
		return nil, err
	}
	seen := map[assetcap.Address]bool{}
	var supply assetcap.Amount
	for _, a := range c.Allocations {
		if seen[a.Address] || a.Amount.IsZero() {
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
	e := &Engine{native: system.New(c.Shard, c.Signatures), network: c.Network, allocations: append([]assetcap.Allocation(nil), c.Allocations...), signatures: c.Signatures, shard: c.Shard, verified: newPreparedCache()}
	if c.Contracts != nil {
		var err error
		if e.contracts, err = newContracts(*c.Contracts); err != nil {
			return nil, err
		}
	}
	e.fees = append(FeeTable(nil), c.Fees...)
	return e, nil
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
func (e *Engine) check(ctx context.Context, p *transaction) error {
	if p == nil {
		return fmt.Errorf("not an account transaction")
	}
	if e.verified != nil && p.checked.Load() == e.verified {
		return nil
	}
	t := p.value
	payload, err := t.signingBytes()
	if err != nil {
		return err
	}
	if err = e.checkKind(p); err != nil {
		return err
	}

	chain := e.Chain()
	if chain == "" {
		return fmt.Errorf("account engine not bound to a chain")
	}
	if p.chain != chain {
		return fmt.Errorf("transaction ID is bound to another chain")
	}
	domain := Domain(chain)
	if e.verified.get(p.encoded) == nil {
		if err = e.signatures.Verify(ctx, signcap.PublicKey{Algorithm: KeyAlgorithm, Bytes: t.PublicKey}, domain, payload, t.Signature); err != nil {
			return fmt.Errorf("invalid account signature: %w", err)
		}
		if p.native != nil {
			if err = e.native.Verify(ctx, *p.native, chain); err != nil {
				return err
			}
		}

	}
	if t.isContract() {
		if e.contracts == nil {
			return fmt.Errorf("contract transactions disabled")
		}
		if err := e.contracts.validate(t, e.staticGasPrice()); err != nil {
			return err
		}
	}
	p.checked.Store(e.verified)
	if len(p.encoded) <= p.maxEncoded() {
		e.verified.add(p)
	}
	return nil
}

// Protocol binds contract support: the runtime identity and gas schedule are
// consensus rules, so they enter the version and thereby the genesis binding.
func (e *Engine) Protocol() core.ProtocolDescriptor {
	version := "9" // unified message state and signed transactions
	if e.contracts != nil {
		version += "+contract/" + e.contracts.binding
	}
	if len(e.fees) != 0 {
		version += "+fees/" + e.fees.binding()
	}
	version += e.native.Binding()
	return core.ProtocolDescriptor{Name: "account", Version: version, Network: e.network}
}

var key = execution.Key
var encodeAccount = execution.EncodeAccount
var decodeAccount = execution.DecodeAccount
var read = execution.Read

const accountSize = execution.AccountSize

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
	balance, nonce, err := decodeAccount(data)
	return Account{Balance: balance, Nonce: nonce}, err
}
func Balance(ctx context.Context, s core.StateReader, address assetcap.Address) (assetcap.Amount, error) {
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
	p, ok := tx.(*transaction)
	if !ok || p == nil {
		return nil, fmt.Errorf("not an account transaction")
	}
	return bytes.Clone(p.encoded), nil
}
func (e *Engine) DecodeTransaction(data []byte) (core.Transaction, error) {
	if len(data) > e.maxEncoded() {
		return nil, fmt.Errorf("account transaction too large")
	}
	if p := e.verified.get(data); p != nil {
		return p, nil
	}
	t, err := decodeBody(data)
	if err != nil {
		return nil, err
	}
	p, err := prepare(t, e.Chain(), data)
	if err != nil {
		return nil, err
	}
	if len(data) > p.maxEncoded() {
		return nil, fmt.Errorf("account transaction too large")
	}
	if err = e.check(context.Background(), p); err != nil {
		return nil, err
	}
	return p, nil
}
func (e *Engine) ValidateTransaction(ctx context.Context, tx core.Transaction) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p, _ := tx.(*transaction)
	if err := e.check(ctx, p); err != nil {
		var wrong *WrongShardError
		if errors.As(err, &wrong) {
			return err
		}
		return fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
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
	b, err := e.block(env)
	if err != nil {
		return model.Transition{}, err
	}
	if e.contracts != nil && (hasContract(txs) || hasCall(b)) {
		if journal, err = e.contracts.journals.New(ctx, stateReader{parent}); err != nil {
			return model.Transition{}, err
		}
		st = journal
	} else {
		v = view.New(parent)
		st = viewStore{v}
	}
	out := model.Transition{}
	var fees, created assetcap.Amount
	var gas uint64
	var flow system.Flow
	var bc *blockCross
	if b != nil {
		b.Output = new(shardcap.OutputBuilder)
		bc = &blockCross{e: e, b: b, quota: b.Layout.Quota(), gas: map[uint64]uint64{}, limit: e.crossGas()}
		if err = e.native.BeginBlock(ctx, st, b); err != nil {
			return model.Transition{}, err
		}
	}
	if flow.In, err = e.consume(ctx, st, journal, env, bc); err != nil {
		return model.Transition{}, err
	}
	rule, err := e.feesAt(env)
	if err != nil {
		return model.Transition{}, err
	}
	for _, tx := range txs {
		if err := e.ValidateTransaction(ctx, tx); err != nil {
			if ctx.Err() != nil {
				return model.Transition{}, err
			}
			// Builders drop rejected transactions; importers reject the block.
			return model.Transition{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
		}
		prepared := tx.(*transaction)
		t := prepared.value
		var (
			receipt Receipt
			fee     assetcap.Amount
			err     error
		)
		switch t.Kind {
		case KindDeploy, KindCall:
			c := &execution.Context{Metadata: t.metadata(), Tx: tx, Store: st, GasLimit: t.Gas(), Deploy: t.Kind == KindDeploy, Block: b, Rule: rule, Env: env}
			if bc != nil {
				c.Outbound = &execution.Sender{Block: b, Tx: tx, Quota: bc.quota, UsedGas: bc.gas, Limit: bc.limit}
			}
			var handler execution.Contract = &vmExecution{engine: e, gas: &gas, cross: bc}
			var input []byte
			if t.Kind == KindCall {
				p := t.Payload.(*CallPayload)
				c.Contract, input = p.Contract, p.Input
				if system.IsSystemAddress(c.Contract) {
					handler = e.native.Prepared(*prepared.native)
				}
			} else {
				input = t.Payload.(*DeployPayload).Code
			}
			var result execution.Result
			result, err = handler.Call(ctx, c, input)
			receipt, fee = result.Receipt, result.Fee
			if err == nil {
				if sends := c.Outbound; sends != nil && len(sends.Messages) > 0 {
					if err := sends.Commit(); err != nil {
						return model.Transition{}, err
					}
					for _, m := range sends.Messages {
						raw, err := b.Output.Append(b.Layout, b.Slot, m)
						if err != nil {
							return model.Transition{}, err
						}
						receipt.Messages = append(receipt.Messages, raw)
					}
				}

				if flow.Out, err = flow.Out.Add(result.Out); err == nil {
					created, err = created.Add(result.Burn)
				}
				if err != nil {
					err = &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
				}
			}
		case KindTransfer:
			fee, err = e.transfer(ctx, st, tx, t, rule)
		default:
			return model.Transition{}, fmt.Errorf("unsupported operation %d", t.Kind)
		}
		if err != nil {
			return model.Transition{}, err
		}
		if fees, err = asset.Add(fees, fee); err != nil {
			return model.Transition{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("fee total overflow")}
		}
		if receipt.Status == "" {
			receipt.Status = StatusSuccess
		}
		receipt.Fee = fee
		data, err := json.Marshal(receipt)
		if err != nil {
			return model.Transition{}, err
		}
		out.Receipts = append(out.Receipts, core.Receipt{TransactionID: tx.ID(), Data: data})
	}
	if e.shard != nil {
		if err := system.SettleTreasury(ctx, st, flow, fees, created); err != nil {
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
		out.Writes, out.Deletes = v.Changes()
	}
	if out.Writes == nil {
		out.Writes = map[string][]byte{}
	}
	out.Effects = []model.Effect{asset.Fee(fees)}
	return out, nil
}

// RequiresExecutionContext reports whether contracts, which see the block
// height and time, a fee table that changes with height or the neighbor
// protocol, whose blocks carry credits, are enabled.
func (e *Engine) RequiresExecutionContext() bool {
	return e.contracts != nil || len(e.fees) > 1 || e.shard != nil
}

var _ model.ContextualEngine = (*Engine)(nil)

// transfer moves funds between local accounts.
func (e *Engine) transfer(ctx context.Context, st store, tx core.Transaction, t Transaction, rule FeeRule) (assetcap.Amount, error) {
	sender := tx.(*transaction).sender
	balance, nonce, err := read(ctx, st, sender)
	if err != nil {
		return assetcap.Amount{}, err
	}
	reject := func(disposition core.TransactionDisposition, cause string) (assetcap.Amount, error) {
		return assetcap.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: disposition, Cause: fmt.Errorf("%s", cause)}
	}
	if nonce == ^uint64(0) || t.Nonce <= nonce {
		return reject(core.TransactionRejected, "nonce already consumed")
	}
	if t.Nonce != nonce+1 {
		return reject(core.TransactionDeferred, "nonce predecessor missing")
	}
	if err := e.checkFee(t, nil, rule); err != nil {
		return reject(core.TransactionRejected, err.Error())
	}
	cost := tx.(*transaction).cost
	left, err := balance.Sub(cost)
	if err != nil {
		return reject(core.TransactionDeferred, "insufficient balance")
	}
	// Apply sender first so a self-transfer debits only the fee.
	if err := st.Set(ctx, key(sender), encodeAccount(left, t.Nonce)); err != nil {
		return assetcap.Amount{}, err
	}
	receiverBalance, receiverNonce, err := read(ctx, st, t.Payload.(*TransferPayload).To)
	if err != nil {
		return assetcap.Amount{}, err
	}
	receiverBalance, err = receiverBalance.Add(t.Payload.(*TransferPayload).Amount)
	if err != nil {
		return reject(core.TransactionRejected, "recipient balance overflow")
	}
	if err := st.Set(ctx, key(t.Payload.(*TransferPayload).To), encodeAccount(receiverBalance, receiverNonce)); err != nil {
		return assetcap.Amount{}, err
	}
	return t.Fee, nil
}
func (e *Engine) Credit(ctx context.Context, parent core.StateReader, mint assetcap.Mint) (model.Transition, error) {
	if err := ctx.Err(); err != nil {
		return model.Transition{}, err
	}
	if mint.ID == "" || mint.Amount.IsZero() {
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
func (e *Engine) CheckAdmission(ctx context.Context, s core.StateReader, tx core.Transaction, execution model.ExecutionContext) (core.Admission, error) {
	if err := e.ValidateTransaction(ctx, tx); err != nil {
		return core.Admission{}, err
	}
	prepared := tx.(*transaction)
	t := prepared.value
	call := prepared.native

	sender := prepared.sender
	a, err := ReadAccount(ctx, s, sender)
	if err != nil {
		return core.Admission{}, err
	}
	if a.Nonce == ^uint64(0) || t.Nonce <= a.Nonce {
		return core.Admission{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("nonce already consumed")}
	}
	rule, err := e.feesAt(execution)
	if err == nil {
		err = e.checkFee(t, call, rule)
	}
	var b *shardcap.Block
	if err == nil {
		b, err = e.block(execution)
	}
	if err != nil {
		return core.Admission{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
	}
	if call != nil && b != nil {
		if err = e.native.Preflight(ctx, s, tx, *call, rule, b, t.Nonce == a.Nonce+1); err != nil {
			return core.Admission{}, err
		}
	}
	out := core.Admission{Sender: string(sender[:]), Gap: t.Nonce - a.Nonce - 1}
	cost := prepared.cost
	out.Deferred = out.Gap != 0 || a.Balance.Less(cost)
	return out, nil
}

var _ model.Admitter = (*Engine)(nil)
