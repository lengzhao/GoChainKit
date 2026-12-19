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
	capstate "github.com/lengzhao/GoChainKit/cap/state"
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
	// Shard enables cross-shard transfers; nil keeps a plain chain.
	Shard *ShardConfig
	// Verifier enables the legacy claim flow (cross-shard-v1.md). Without it
	// a sharded engine follows the neighbor protocol: blocks credit inbound
	// transfers from their neighbor input and claims are invalid.
	Verifier shardcap.SourceVerifier
	// Fees is this chain's fee table; empty charges no minimum.
	Fees FeeTable
	// Contracts enables deploy and call transactions; nil rejects them.
	Contracts *ContractConfig
}
type Engine struct {
	network     string
	allocations []assetcap.Allocation
	fees        FeeTable
	signatures  signcap.Verifier
	shard       *ShardConfig
	verifier    shardcap.SourceVerifier
	chain       atomic.Pointer[core.ID]
	contracts   *contracts
	verified    *sigCache
}

// Transaction kinds (protocol.md D4). Zero is the plain transfer.
const (
	KindTransfer  uint8 = 0
	KindXTransfer uint8 = 2
	KindDeploy    uint8 = 3
	KindCall      uint8 = 4
	KindClaim     uint8 = 5
)

// KeyAlgorithm is the only account key suite; the address is sha256(key).
const KeyAlgorithm = "ed25519/gck-domain-v1"

// Transaction v2 (protocol.md D4). Signed kinds sign the canonical JSON
// without Signature under Domain(chain), where chain is the shard's genesis
// binding, so a transaction never verifies on another shard or platform.
// Plain chains accept an omitted Shard or a signed, explicit zero. On a
// sharded platform the engine requires a positive executing shard, including
// for a root-only network. Only cross-shard transfers carry DstShard.
type Transaction struct {
	Kind        uint8   `json:",omitempty"`
	Shard       *uint64 `json:",omitempty"`
	DstShard    *uint64 `json:",omitempty"` // xtransfer destination; nil otherwise
	Nonce       uint64
	To          assetcap.Address
	Amount, Fee assetcap.Amount
	// Code is a deploy package compressed with CompressCode. The package
	// alone determines the contract address.
	Code []byte `json:",omitempty"`
	// Input is the EncodeCall input of a call to contract To.
	Input                []byte `json:",omitempty"`
	GasLimit             uint64 `json:",omitempty"`
	PublicKey, Signature []byte
	// Claim is the payload of KindClaim; claims are unsigned.
	Claim *shardcap.Claim `json:",omitempty"`
	// Vote is the payload of KindVote; DstShard names the child.
	Vote *Vote `json:",omitempty"`
	// Create is the payload of KindCreateShard (management.go).
	Create *CreateShard `json:",omitempty"`
	// Candidate, Shares and Ticket are the payloads of KindCandidate,
	// KindUnbond and KindRedeem (vault.go).
	Candidate *Candidate       `json:",omitempty"`
	Shares    *assetcap.Shares `json:",omitempty"`
	Ticket    uint64           `json:",omitempty"`
}
type transaction struct {
	value Transaction
	id    core.ID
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
	return signcap.Domain{Chain: chain, Purpose: "account/tx", Version: "4"}
}

func (t *transaction) ID() core.ID { return t.id }

// ShardID returns a pointer for Transaction.Shard and DstShard.
func ShardID(v uint64) *uint64 { return &v }

// The chain-specific requirement for Shard is enforced by Engine.checkKind.
func (t Transaction) checkShards() error {
	if t.Kind == KindVote {
		if t.Shard == nil || t.DstShard == nil || *t.DstShard>>1 != *t.Shard {
			return fmt.Errorf("vote names a child of its executing shard")
		}
		return nil
	}
	if (t.Kind == KindDelegate || t.Kind == KindCandidate) && t.DstShard != nil {
		if t.Shard == nil || *t.DstShard == *t.Shard {
			return fmt.Errorf("cross-shard delegation or registration needs source and another destination shard")
		}
		return nil
	}
	if t.Kind != KindXTransfer {
		if t.DstShard != nil {
			return fmt.Errorf("destination shard only allowed for cross-shard transfers")
		}
		return nil
	}
	if t.Shard == nil || t.DstShard == nil {
		return fmt.Errorf("cross-shard transfer requires source and destination shards")
	}
	if *t.DstShard == *t.Shard {
		return fmt.Errorf("cross-shard transfer to its own shard")
	}
	return nil
}

func (t Transaction) clone() Transaction {
	if t.Shard != nil {
		v := *t.Shard
		t.Shard = &v
	}
	if t.DstShard != nil {
		v := *t.DstShard
		t.DstShard = &v
	}
	t.PublicKey = bytes.Clone(t.PublicKey)
	t.Signature = bytes.Clone(t.Signature)
	t.Claim = cloneClaim(t.Claim)
	t.Vote = t.Vote.clone()
	t.Create = t.Create.clone()
	t.Candidate = t.Candidate.clone()
	if t.Shares != nil {
		v := *t.Shares
		t.Shares = &v
	}
	t.Code = bytes.Clone(t.Code)
	t.Input = bytes.Clone(t.Input)
	return t
}

// Sender is the account paying for a signed transaction.
func (t Transaction) Sender() assetcap.Address { return asset.AddressOf(t.PublicKey) }

// SigningPayload checks the structure and returns the signed bytes; claims
// are unsigned and return nil.
func (t Transaction) SigningPayload() ([]byte, error) {
	if t.Kind == KindClaim {
		if t.Shard == nil || t.DstShard != nil {
			return nil, fmt.Errorf("claim needs its destination shard only")
		}
		return nil, checkClaimShape(t)
	}
	if t.Kind != KindTransfer && t.Kind != KindXTransfer && t.Kind != KindCreateShard && !t.isContract() && !t.isGovernance() && !t.isVault() || t.Claim != nil || t.Vote != nil && t.Kind != KindVote {
		return nil, fmt.Errorf("invalid account transaction kind")
	}
	if t.Nonce == 0 || len(t.PublicKey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid account transaction")
	}
	if err := t.checkShards(); err != nil {
		return nil, err
	}
	if err := t.checkShape(); err != nil {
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
// sha256("gochainkit/account/tx/v4\0" ‖ chain ‖ canonical JSON). It does not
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
	h.Write([]byte("gochainkit/account/tx/v4\x00"))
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
	e := &Engine{network: c.Network, allocations: append([]assetcap.Allocation(nil), c.Allocations...), signatures: c.Signatures, shard: c.Shard, verifier: c.Verifier, verified: newSigCache()}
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
	domain := Domain(chain)
	k := sigKey(string(domain.Chain), domain.Purpose+"/"+domain.Version, t.PublicKey, payload, t.Signature)
	if !e.verified.has(k) {
		if err = e.signatures.Verify(ctx, signcap.PublicKey{Algorithm: KeyAlgorithm, Bytes: t.PublicKey}, domain, payload, t.Signature); err != nil {
			return fmt.Errorf("invalid account signature: %w", err)
		}
		e.verified.add(k)
	}
	if t.Kind == KindCandidate {
		// Both keys sign: the account pays and owns the vault, the member
		// key consents to sign blocks for exactly this registration.
		if err = e.verifyCandidate(ctx, t, chain); err != nil {
			return err
		}
	}
	if t.isContract() {
		if e.contracts == nil {
			return fmt.Errorf("contract transactions disabled")
		}
		return e.contracts.validate(t, e.staticGasPrice())
	}
	return nil
}

// Protocol binds contract support: the runtime identity and gas schedule are
// consensus rules, so they enter the version and thereby the genesis binding.
func (e *Engine) Protocol() core.ProtocolDescriptor {
	version := "3" // 3: uint128 amounts (asset-amount.md)
	if e.contracts != nil {
		version += "+contract/" + e.contracts.binding
	}
	if len(e.fees) != 0 {
		version += "+fees/" + e.fees.binding()
	}
	if g := e.governance(); g != nil {
		version += "+governance/" + g.binding()
	}
	if c := e.election(); c != nil {
		version += "+election/v3/" + c.binding() // v3: member proof, re-registration after full exit
	}
	if e.shard != nil && e.shard.Management != nil {
		version += "+management/" + e.shard.Management.binding()
	}
	return core.ProtocolDescriptor{Name: "account", Version: version, Network: e.network}
}
func key(address assetcap.Address) string { return "model/account/address/" + string(address[:]) }

// accountSize is a 16-byte balance followed by an 8-byte nonce.
const accountSize = assetcap.AmountSize + 8

func encodeAccount(balance assetcap.Amount, nonce uint64) []byte {
	return binary.BigEndian.AppendUint64(balance.Bytes(), nonce)
}
func decodeAccount(data []byte) (assetcap.Amount, uint64, error) {
	if len(data) != accountSize {
		return assetcap.Amount{}, 0, fmt.Errorf("corrupt account record")
	}
	balance, _ := assetcap.AmountFromBytes(data[:assetcap.AmountSize])
	return balance, binary.BigEndian.Uint64(data[assetcap.AmountSize:]), nil
}
func read(ctx context.Context, state getter, address assetcap.Address) (assetcap.Amount, uint64, error) {
	data, ok, err := state.Get(ctx, key(address))
	if err != nil || !ok {
		return assetcap.Amount{}, 0, err
	}
	return decodeAccount(data)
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
	var flow supplyFlow
	var bc *blockCross
	if b != nil {
		bc = &blockCross{e: e, b: b, quota: b.Layout.Quota(), gas: map[uint64]uint64{}, limit: e.crossGas()}
		// A pending member change takes over at its height (governance.go).
		if err = e.promoteMembers(ctx, st, b.Slot-activation(b)); err != nil {
			return model.Transition{}, err
		}
		// Term elections and duty run on the state after the previous slot.
		if err = e.termStep(ctx, st, b); err != nil {
			return model.Transition{}, err
		}
	}
	if flow.in, err = e.consume(ctx, st, journal, env, bc); err != nil {
		return model.Transition{}, err
	}
	rule, err := e.feesAt(env)
	if err != nil {
		return model.Transition{}, err
	}
	var quota *shardcap.Quota
	if bc != nil {
		quota = bc.quota
	}
	for _, tx := range txs {
		if err := e.ValidateTransaction(ctx, tx); err != nil {
			if ctx.Err() != nil {
				return model.Transition{}, err
			}
			// Builders drop rejected transactions; importers reject the block.
			return model.Transition{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
		}
		t, _ := Unwrap(tx)
		var (
			receipt []byte
			fee     assetcap.Amount
			err     error
		)
		switch {
		case t.Kind == KindClaim && b != nil:
			err = &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("claims are not part of the neighbor protocol")}
		case t.Kind == KindClaim:
			var credited assetcap.Amount
			if credited, err = e.executeClaim(ctx, st, tx, t); err == nil {
				flow.in, err = asset.Add(flow.in, credited)
				receipt = []byte{KindClaim}
			}
		case t.isContract():
			receipt, fee, err = e.contracts.execute(ctx, e, journal, env, tx, t, &gas, rule, bc)
		case t.isGovernance():
			receipt, fee, err = e.govern(ctx, st, tx, t, rule, b, quota)
		case t.isVault():
			var moved assetcap.Amount
			if receipt, fee, moved, err = e.vaultOp(ctx, st, tx, t, rule, b, quota); err == nil {
				if flow.out, err = flow.out.Add(moved); err != nil {
					err = &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("outflow total overflow")}
				}
			}
		case t.Kind == KindCreateShard:
			var burned assetcap.Amount
			if receipt, fee, burned, err = e.createShard(ctx, st, tx, t, rule, b); err == nil {
				if created, err = created.Add(burned); err != nil {
					err = &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("burn total overflow")}
				}
			}
		default:
			var moved assetcap.Amount
			if receipt, fee, moved, err = e.transfer(ctx, st, tx, t, rule, b, quota); err == nil {
				if flow.out, err = flow.out.Add(moved); err != nil {
					err = &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: fmt.Errorf("outflow total overflow")}
				}
			}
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
		if flow.burned, err = fees.Add(created); err != nil {
			return model.Transition{}, err
		}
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
// height and time, a fee table that changes with height or the neighbor
// protocol, whose blocks carry credits, are enabled.
func (e *Engine) RequiresExecutionContext() bool {
	return e.contracts != nil || len(e.fees) > 1 || e.neighbor()
}

var _ model.ContextualEngine = (*Engine)(nil)

// transfer applies one signed transfer or cross-shard transfer and returns
// its receipt, fee and the amount sent to another shard. Under the neighbor
// protocol b and quota are the block's shard input and pair quota.
func (e *Engine) transfer(ctx context.Context, st store, tx core.Transaction, t Transaction, rule FeeRule, b *shardcap.Block, quota *shardcap.Quota) ([]byte, assetcap.Amount, assetcap.Amount, error) {
	sender := asset.AddressOf(t.PublicKey)
	balance, nonce, err := read(ctx, st, sender)
	if err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	reject := func(disposition core.TransactionDisposition, cause string) ([]byte, assetcap.Amount, assetcap.Amount, error) {
		return nil, assetcap.Amount{}, assetcap.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: disposition, Cause: fmt.Errorf("%s", cause)}
	}
	if nonce == ^uint64(0) || t.Nonce <= nonce {
		return reject(core.TransactionRejected, "nonce already consumed")
	}
	if t.Nonce != nonce+1 {
		return reject(core.TransactionDeferred, "nonce predecessor missing")
	}
	if err := e.checkFee(t, rule); err != nil {
		return reject(core.TransactionRejected, err.Error())
	}
	cost, _ := t.cost()
	left, err := balance.Sub(cost)
	if err != nil {
		return reject(core.TransactionDeferred, "insufficient balance")
	}
	var receipt []byte
	if t.Kind == KindXTransfer && (b != nil || e.neighbor()) {
		m, err := e.route(tx, sender, t, b)
		if err != nil {
			return reject(core.TransactionRejected, err.Error())
		}
		if quota.Reserve(m.Dst) != nil {
			return reject(core.TransactionDeferred, "pair quota of this slot used up")
		}
		receipt = append([]byte{receiptEnvelope}, m.Encode()...)
	}
	// Apply sender first so a self-transfer debits only the fee.
	if err := st.Set(ctx, key(sender), encodeAccount(left, t.Nonce)); err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	if receipt != nil {
		return receipt, t.Fee, t.Amount, nil
	}
	if t.Kind == KindXTransfer {
		msg, err := e.emit(ctx, st, tx, sender, t)
		if err != nil {
			return nil, assetcap.Amount{}, assetcap.Amount{}, err
		}
		return append([]byte{KindXTransfer}, msg.Encode()...), t.Fee, t.Amount, nil
	}
	receiverBalance, receiverNonce, err := read(ctx, st, t.To)
	if err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	receiverBalance, err = receiverBalance.Add(t.Amount)
	if err != nil {
		return reject(core.TransactionRejected, "recipient balance overflow")
	}
	if err := st.Set(ctx, key(t.To), encodeAccount(receiverBalance, receiverNonce)); err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	return []byte{1}, t.Fee, assetcap.Amount{}, nil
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
	if err := e.admitRules(t, execution); err != nil {
		return core.Admission{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
	}
	if t.Kind == KindCreateShard {
		// Reject impossible creations at the pool against the next block.
		if b, err := e.block(execution); err == nil && b != nil {
			if err = e.checkCreate(ctx, viewStore{view.New(s)}, t.Amount, t.Create, b.Slot); err != nil {
				return core.Admission{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
			}
		}
	}
	if t.isVault() && t.Nonce == a.Nonce+1 {
		// Dry-run the next nonce against head so a premature redemption or a
		// vote for a resigned candidate is refused at once, not dropped by
		// the builder after the sender waited.
		if b, err := e.block(execution); err == nil && b != nil {
			rule, _ := e.feesAt(execution)
			_, _, _, err := e.vaultOp(ctx, viewStore{view.New(s)}, tx, t, rule, b, b.Layout.Quota())
			if d, ok := err.(*core.TransactionError); ok && d.Disposition == core.TransactionRejected {
				return core.Admission{}, err
			}
		}
	}
	out := core.Admission{Sender: string(sender[:]), Gap: t.Nonce - a.Nonce - 1}
	cost, _ := t.cost()
	out.Deferred = out.Gap != 0 || a.Balance.Less(cost)
	return out, nil
}

var _ model.Admitter = (*Engine)(nil)
