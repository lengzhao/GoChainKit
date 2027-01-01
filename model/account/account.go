// Package account implements signed balance/nonce transfers independently of
// consensus, with the shard routing rules of docs/sharding/protocol.md D4–D6.
package account

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync/atomic"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/internal/view"
	"github.com/lengzhao/GoChainKit/model/system"
	suite "github.com/lengzhao/WalletKit/keystore/ed25519"
	"github.com/lengzhao/WalletKit/signer/domain"
)

type Config struct {
	SPCTransfers bool
	SPCContracts bool
	Network      string
	Allocations  []assetcap.Allocation
	// Signatures checks transaction signatures (ed25519/gck-domain-v1) under
	// Domain(chain); required.
	Signatures signcap.Verifier
	// Shard enables cross-shard transfers; nil keeps a plain chain.
	Shard *ShardConfig

	// Fees is this chain's fee table; empty selects the default gas price.
	Fees FeeTable
	// Contracts enables deploy and call transactions; nil rejects them.
	Contracts *ContractConfig
}
type Engine struct {
	spcTransfers bool
	spcContracts bool
	native       *system.Engine
	directory    *goDirectory
	network      string
	allocations  []assetcap.Allocation
	fees         FeeTable
	pricing      FeePolicy
	priceParams  FeeParameters
	priceBinding string
	signatures   signcap.Verifier
	shard        *ShardConfig

	chain     atomic.Pointer[core.ID]
	contracts *contracts
	verified  *preparedCache
}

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
	return signcap.Domain{Chain: chain, Purpose: "account/tx", Version: "1"}
}

func (t *transaction) Sender() assetcap.Address { return t.sender }
func (t *transaction) ID() core.ID              { return t.id }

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
	if t.Nonce == 0 || !t.validKeyShape() {
		return nil, fmt.Errorf("invalid account transaction")
	}
	t.Signature = nil
	return wirecodec.Marshal(t)
}

// Sign sets PublicKey and Signature with s for chain: the shard's genesis
// binding, published by nodes as /v1/node protocol.version "1/<hex>".
func (t *Transaction) Sign(ctx context.Context, s signcap.Signer, chain core.ID) error {
	if t == nil || s == nil || chain == "" {
		return fmt.Errorf("transaction, signer and chain required")
	}
	snapshot := t.Clone()
	key, sig, err := domain.Sign(ctx, s, suite.Verifier[core.ID]{}, Domain(chain), KeyAlgorithm, func(pub []byte) ([]byte, error) {
		snapshot.PublicKey = pub
		return snapshot.SigningPayload()
	})
	if err != nil {
		return err
	}
	snapshot.PublicKey, snapshot.Signature = key.Bytes, sig
	*t = snapshot
	return nil
}

// Wrap checks the structure and derives the chain-bound transaction ID:
// sha256("gochainkit/account/tx/v1\0" ‖ chain ‖ canonical CBOR). It does not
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
		t = t.clone()
	}
	p, err := t.describe()
	if err != nil {
		return nil, err
	}
	if t.Nonce == 0 || !t.validKeyShape() {
		return nil, fmt.Errorf("invalid account transaction")
	}
	// decodeBinaryBody checked both layers. Keep private bytes because the
	// caller can reuse its buffer as soon as DecodeTransaction returns.
	var data []byte
	if raw != nil {
		data = bytes.Clone(raw)
	} else {
		data, err = wirecodec.Marshal(t)
		if err != nil {
			return nil, err
		}
	}
	p.sender = t.Sender()
	p.encoded = data
	p.chain = chain
	h := sha256.New()
	h.Write([]byte("gochainkit/account/tx/v1\x00"))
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
func New(c Config) (*Engine, error) { return NewWithPricing(c, PricingDeps{}) }

type PricingDeps struct{ Policy FeePolicy }

func NewWithPricing(c Config, d PricingDeps) (*Engine, error) {
	if c.Network == "" || len(c.Network) > 128 {
		return nil, fmt.Errorf("account network required")
	}
	if capability.IsNil(c.Signatures) {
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
		supply, err = supply.Add(a.Amount)
		if err != nil {
			return nil, err
		}
	}
	if c.Contracts != nil && c.Contracts.Source != nil && c.Shard == nil {
		return nil, fmt.Errorf("source publishing requires explicit shard")
	}
	if err := checkShardConfig(c); err != nil {
		return nil, err
	}
	if c.SPCTransfers && (c.Shard == nil || c.Shard.ID <= 1) {
		return nil, fmt.Errorf("spcTransfers requires a child shard")
	}
	if c.SPCContracts && (c.Shard == nil || c.Contracts == nil) {
		return nil, fmt.Errorf("SPC contracts require a shard and contract runtime")
	}
	e := &Engine{spcTransfers: c.SPCTransfers, spcContracts: c.SPCContracts, native: system.New(c.Shard, c.Signatures), network: c.Network, allocations: append([]assetcap.Allocation(nil), c.Allocations...), signatures: c.Signatures, shard: c.Shard, verified: newPreparedCache()}
	if c.Contracts != nil {
		var err error
		if e.contracts, err = newContracts(*c.Contracts); err != nil {
			return nil, err
		}
	}
	if e.contracts != nil {
		e.contracts.engine = e
		e.directory = e.contracts.directory
	} else {
		methods, _, err := registerGo(nil)
		if err != nil {
			return nil, err
		}
		e.directory = &goDirectory{methods: methods}
	}
	e.directory.system = e.native
	e.fees = append(FeeTable(nil), c.Fees...)
	if err := e.bindPricing(d.Policy); err != nil {
		return nil, err
	}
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
	if err = e.checkRoute(p); err != nil {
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
		if len(t.PublicKey) == 65 {
			if t.IsTransfer() && (e.shard == nil || (e.shard.ID != 1 && !e.spcTransfers)) {
				return fmt.Errorf("transfer SPC disabled")
			}
			if !t.IsTransfer() && !e.spcContracts {
				return fmt.Errorf("contract SPC disabled")
			}
			if err = t.VerifySPC(chain); err != nil {
				return err
			}
		} else if err = e.signatures.Verify(ctx, signcap.PublicKey{Algorithm: KeyAlgorithm, Bytes: t.PublicKey}, domain, payload, t.Signature); err != nil {
			return fmt.Errorf("invalid account signature: %w", err)
		}
		if p.native != nil {
			if err = e.native.Verify(ctx, *p.native, chain); err != nil {
				return err
			}
		}

	}
	if t.GasLimit > e.schedule().MaxGas {
		return fmt.Errorf("gas above maximum")
	}
	if e.pricing != nil {
		minFee, err := gasFee(t.GasLimit, e.priceParams.Min)
		if err != nil || t.MaxFee.Less(minFee) {
			return fmt.Errorf("fee below policy minimum")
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
	version := "1" // unified message state and signed transactions
	if e.contracts != nil {
		version += "+contract/" + e.contracts.binding
		if e.shard != nil && e.contracts.runtime != nil {
			version += "+inbound-send/v1"
		}
	}
	if len(e.fees) != 0 {
		version += "+fees/" + e.fees.binding()
	}
	version += e.priceBinding
	version += e.native.Binding()
	if e.shard != nil && e.shard.ID == 1 {
		version += "+spc-localhost-18725-gck18/v3"
	}
	if e.spcTransfers {
		version += fmt.Sprintf("+spc-transfer-localhost-18725-gck18/v1/S%d", e.shard.ID)
	}
	if e.spcContracts {
		version += fmt.Sprintf("+spc-contract-localhost-18725-gck18-max-debit/v4/S%d", e.shard.ID)
	}
	return core.ProtocolDescriptor{Name: "account", Version: version, Network: e.network}
}

var key = execution.Key
var encodeAccount = execution.EncodeAccount
var decodeAccount = execution.DecodeAccount
var read = execution.Read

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
	if e.pricing != nil {
		data, err := wirecodec.Marshal(feeState{Price: e.priceParams.Initial})
		if err != nil {
			return nil, err
		}
		state[feeKey] = data
	}
	for _, a := range e.allocations {
		state[key(a.Address)] = encodeAccount(a.Amount, 0)
	}
	return state, nil
}
func (e *Engine) EncodeTransaction(tx core.Transaction) ([]byte, error) {
	return EncodeTransaction(tx)
}

// EncodeTransaction returns a copy of the canonical bytes used to compute tx.ID().
func EncodeTransaction(tx core.Transaction) ([]byte, error) {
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
	t, err := decodeBinaryBody(data)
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

// RequiresExecutionContext reports whether contracts, which see the block
// height and time, a fee table that changes with height or the neighbor
// protocol, whose blocks carry credits, are enabled.
func (e *Engine) RequiresExecutionContext() bool {
	return e.pricing != nil || e.contracts != nil || len(e.fees) > 1 || e.shard != nil
}

var _ model.ContextualEngine = (*Engine)(nil)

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
	balance, err = balance.Add(mint.Amount)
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
	if t.IsPublish() {
		height, ok := execution.(model.HeightContext)
		if !ok || !e.contracts.source.validHeight(height.Height()) {
			return core.Admission{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("invalid publish height")}
		}
	}
	rule, _, err := e.nextRule(ctx, s, execution)
	if err != nil {
		return core.Admission{}, err
	}
	low := false
	if err = e.checkFee(t, rule); err != nil && e.pricing != nil {
		low = true
		err = nil
	}
	var b *shardcap.Block
	if err == nil {
		b, err = e.block(execution)
	}
	if err != nil {
		return core.Admission{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
	}
	if call != nil && b != nil {
		if err = e.native.Preflight(ctx, s, tx, *call, b, t.Nonce == a.Nonce+1); err != nil {
			return core.Admission{}, err
		}
	}
	out := core.Admission{Sender: string(sender[:]), Gap: t.Nonce - a.Nonce - 1}
	reserve, err := gasFee(t.GasLimit, e.gasPrice(rule))
	if err != nil {
		return core.Admission{}, err
	}
	cost, err := prepared.cost.Add(reserve)
	if err != nil {
		return core.Admission{}, fmt.Errorf("%w: cost overflow", core.ErrInvalidTransaction)
	}
	out.Blocked = low
	switch {
	case low:
		out.Reason = "FeeTooLow"
	case out.Gap != 0:
		out.Reason = "NonceGap"
	case a.Balance.Less(cost):
		out.Reason = "InsufficientBalance"
	}
	out.Deferred = out.Reason != ""
	return out, nil
}

var _ model.Admitter = (*Engine)(nil)
