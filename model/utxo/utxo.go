// Package utxo implements signed spend/create transitions without consensus rules.
package utxo

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"sort"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/utxo"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/internal/view"
	rawsign "github.com/lengzhao/WalletKit/signer/raw"
)

type Outpoint = query.UTXOOutpoint

type Input struct {
	Previous             Outpoint
	PublicKey, Signature []byte
}
type Output = query.UTXOOutput

type Transaction struct {
	Network string
	Inputs  []Input
	Outputs []Output
}
type transaction struct {
	value Transaction
	id    core.ID
}

func (t *transaction) ID() core.ID { return t.id }
func (t Transaction) clone() Transaction {
	t.Inputs = append([]Input(nil), t.Inputs...)
	for i := range t.Inputs {
		t.Inputs[i].PublicKey = bytes.Clone(t.Inputs[i].PublicKey)
		t.Inputs[i].Signature = bytes.Clone(t.Inputs[i].Signature)
	}
	t.Outputs = append([]Output(nil), t.Outputs...)
	return t
}
func (t Transaction) payload() ([]byte, error) {
	if t.Network == "" || len(t.Network) > 128 || len(t.Inputs) == 0 || len(t.Inputs) > 128 || len(t.Outputs) == 0 || len(t.Outputs) > 128 {
		return nil, fmt.Errorf("invalid utxo transaction")
	}
	seen := map[Outpoint]bool{}
	var total uint64
	for _, o := range t.Outputs {
		if o.Amount == 0 {
			return nil, fmt.Errorf("zero output")
		}
		var err error
		total, err = asset.AddUint64(total, o.Amount)
		if err != nil {
			return nil, err
		}
	}
	t = t.clone()
	for i := range t.Inputs {
		input := &t.Inputs[i]
		if seen[input.Previous] || len(input.PublicKey) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("invalid or duplicate input")
		}
		seen[input.Previous] = true
		input.Signature = nil
	}
	data, err := wirecodec.Marshal(t)
	return append([]byte("gochainkit/utxo/sign/v1\x00"), data...), err
}

// Sign retains the original private-key API.
func (t *Transaction) Sign(keys ...ed25519.PrivateKey) error {
	if t == nil || len(keys) != len(t.Inputs) || len(keys) > 128 {
		return fmt.Errorf("one key per input required")
	}
	signers := make([]rawsign.Key, len(keys))
	for i, key := range keys {
		signer, err := rawsign.Local(key)
		if err != nil {
			return err
		}
		signers[i] = signer
	}
	return t.SignWith(context.Background(), signers...)
}

// SignWith freezes every input key before preparing the shared signing bytes.
// Commit only after every proof has been checked.
func (t *Transaction) SignWith(ctx context.Context, signers ...rawsign.Key) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t == nil || len(signers) != len(t.Inputs) || len(signers) > 128 {
		return fmt.Errorf("one signer per input required")
	}
	next := t.clone()
	providers := append([]rawsign.Key(nil), signers...)
	for i, s := range providers {
		if capability.IsNil(s.Signer) {
			return fmt.Errorf("missing input signer %d", i)
		}
		next.Inputs[i].PublicKey = bytes.Clone(s.PublicKey)
		providers[i].PublicKey = next.Inputs[i].PublicKey
	}
	payload, err := next.payload()
	if err != nil {
		return err
	}
	for i, s := range providers {
		next.Inputs[i].Signature, err = s.Sign(ctx, next.Network, payload)
		if err != nil {
			return fmt.Errorf("input %d: %w", i, err)
		}
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	*t = next
	return nil
}
func verify(t Transaction, network string) error {
	if t.Network != network {
		return fmt.Errorf("wrong network")
	}
	payload, err := t.payload()
	if err != nil {
		return err
	}
	for _, input := range t.Inputs {
		if len(input.Signature) != ed25519.SignatureSize || !ed25519.Verify(input.PublicKey, payload, input.Signature) {
			return fmt.Errorf("invalid input signature")
		}
	}
	return nil
}
func Wrap(t Transaction) (core.Transaction, error) {
	if err := verify(t, t.Network); err != nil {
		return nil, err
	}
	data, err := wirecodec.Marshal(t)
	if err != nil {
		return nil, err
	}
	id := sha256.Sum256(append([]byte("gochainkit/utxo/tx/v1\x00"), data...))
	return &transaction{t.clone(), core.ID(string(id[:]))}, nil
}
func Unwrap(tx core.Transaction) (Transaction, error) {
	t, ok := tx.(*transaction)
	if !ok || t == nil {
		return Transaction{}, fmt.Errorf("not a utxo transaction")
	}
	return t.value.clone(), nil
}
func Outpoints(tx core.Transaction) ([]Outpoint, error) {
	t, err := Unwrap(tx)
	if err != nil {
		return nil, err
	}
	var id [32]byte
	copy(id[:], []byte(tx.ID()))
	out := make([]Outpoint, len(t.Outputs))
	for i := range out {
		out[i] = Outpoint{TransactionID: id, Index: uint32(i)}
	}
	return out, nil
}

type Config struct {
	Network          string
	Allocations      []assetcap.Allocation
	CoinbaseMaturity uint64 `json:"coinbaseMaturity,omitempty"`
}
type Engine struct {
	network     string
	allocations []assetcap.Allocation
	genesisID   [32]byte
	maturity    uint64
}

func New(c Config) (*Engine, error) {
	if c.Network == "" || len(c.Network) > 128 || uint64(len(c.Allocations)) > uint64(^uint32(0)) {
		return nil, fmt.Errorf("invalid genesis")
	}
	var supply uint64
	for _, a := range c.Allocations {
		v, err := nativeAmount(a.Amount)
		if err != nil {
			return nil, err
		}
		if v == 0 {
			return nil, fmt.Errorf("zero allocation")
		}
		supply, err = asset.AddUint64(supply, v)
		if err != nil {
			return nil, err
		}
	}
	data, _ := wirecodec.Marshal(c)
	id := sha256.Sum256(append([]byte("gochainkit/utxo/genesis/v1\x00"), data...))
	return &Engine{c.Network, append([]assetcap.Allocation(nil), c.Allocations...), id, c.CoinbaseMaturity}, nil
}
func (e *Engine) Protocol() core.ProtocolDescriptor {
	version := "1/owner-index"
	if e.maturity != 0 {
		version = fmt.Sprintf("1/owner-index/maturity/%d", e.maturity)
	}
	return core.ProtocolDescriptor{Name: "utxo", Version: version, Network: e.network}
}
func outputKey(o Outpoint) string {
	return "model/utxo/output/" + string(o.TransactionID[:]) + string(binary.BigEndian.AppendUint32(nil, o.Index))
}
func encode(o Output) []byte {
	return binary.BigEndian.AppendUint64(append([]byte(nil), o.To[:]...), o.Amount)
}
func decode(data []byte) (Output, error) {
	if len(data) != 40 {
		return Output{}, fmt.Errorf("corrupt output")
	}
	var o Output
	copy(o.To[:], data[:32])
	o.Amount = binary.BigEndian.Uint64(data[32:])
	if o.Amount == 0 {
		return Output{}, fmt.Errorf("corrupt zero output")
	}
	return o, nil
}
func Lookup(ctx context.Context, state core.StateReader, o Outpoint) (Output, error) {
	data, err := state.Get(ctx, []byte(outputKey(o)))
	if err != nil {
		return Output{}, err
	}
	return decode(data)
}
func (e *Engine) GenesisOutpoints() []Outpoint {
	out := make([]Outpoint, len(e.allocations))
	for i := range out {
		out[i] = Outpoint{TransactionID: e.genesisID, Index: uint32(i)}
	}
	return out
}
func (e *Engine) Genesis(ctx context.Context) (map[string][]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := map[string][]byte{}
	for i, a := range e.allocations {
		k := outputKey(Outpoint{TransactionID: e.genesisID, Index: uint32(i)})
		v, _ := a.Amount.Uint64() // checked by New
		out[k] = encode(Output{To: a.Address, Amount: v})
		out[ownerKey(a.Address, k)] = []byte{1}
	}
	return out, nil
}
func (e *Engine) EncodeTransaction(tx core.Transaction) ([]byte, error) {
	t, err := Unwrap(tx)
	if err != nil {
		return nil, err
	}
	if err := verify(t, e.network); err != nil {
		return nil, err
	}
	return wirecodec.Marshal(t)
}
func (e *Engine) DecodeTransaction(data []byte) (core.Transaction, error) {
	if len(data) > 1<<20 {
		return nil, fmt.Errorf("utxo transaction too large")
	}
	var t Transaction
	if err := wirecodec.Unmarshal(data, &t); err != nil {
		return nil, err
	}

	tx, err := Wrap(t)
	if err != nil {
		return nil, err
	}
	if err := verify(t, e.network); err != nil {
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
	if err != nil {
		return fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
	}
	return nil
}
func (e *Engine) Execute(ctx context.Context, parent core.StateReader, txs []core.Transaction) (model.Transition, error) {
	if e.maturity != 0 {
		return model.Transition{}, fmt.Errorf("utxo maturity requires height context")
	}
	return e.execute(ctx, parent, txs, 0)
}
func (e *Engine) ExecuteInContext(ctx context.Context, parent core.StateReader, txs []core.Transaction, execution model.ExecutionContext) (model.Transition, error) {
	h, ok := execution.(model.HeightContext)
	if !ok {
		return model.Transition{}, fmt.Errorf("utxo requires height context")
	}
	return e.execute(ctx, parent, txs, h.Height())
}
func (e *Engine) execute(ctx context.Context, parent core.StateReader, txs []core.Transaction, height uint64) (model.Transition, error) {
	// Reads go through a key-addressed view; the transition below keeps its own
	// net-change bookkeeping so in-block create+spend leaves no persisted delete.
	state := view.New(parent)
	var err error
	out := model.Transition{Writes: map[string][]byte{}}
	deleted := map[string]bool{}
	spent := map[string]bool{}
	var fees uint64
	seenTx := map[core.ID]bool{}
	for _, tx := range txs {
		if err := e.ValidateTransaction(ctx, tx); err != nil {
			return model.Transition{}, err
		}
		t, _ := Unwrap(tx)
		reject := func(d core.TransactionDisposition, cause string) (model.Transition, error) {
			return model.Transition{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf("%s", cause)}
		}
		if seenTx[tx.ID()] {
			return reject(core.TransactionRejected, "duplicate transaction")
		}
		seenTx[tx.ID()] = true
		var inputs, outputs uint64
		for _, input := range t.Inputs {
			k := outputKey(input.Previous)
			data, exists, err := state.Get(ctx, k)
			if err != nil {
				return model.Transition{}, err
			}
			if !exists {
				if spent[k] {
					return reject(core.TransactionRejected, "in-block double spend")
				}
				return reject(core.TransactionDeferred, "input unavailable")
			}
			coin, err := decode(data)
			if err != nil {
				return model.Transition{}, err
			}
			if coin.To != asset.AddressOf(input.PublicKey) {
				return reject(core.TransactionRejected, "input ownership mismatch")
			}
			metadata, exists, err := state.Get(ctx, maturityKey(k))
			if err != nil {
				return model.Transition{}, err
			}
			if exists {
				if len(metadata) != 16 {
					return model.Transition{}, fmt.Errorf("corrupt coinbase metadata")
				}
				if height < binary.BigEndian.Uint64(metadata[8:]) {
					return reject(core.TransactionDeferred, "coinbase immature")
				}
				state.Delete(maturityKey(k))
				deleted[maturityKey(k)] = true
			}
			inputs, err = asset.AddUint64(inputs, coin.Amount)
			if err != nil {
				return reject(core.TransactionRejected, "input amount overflow")
			}
			state.Delete(k)
			ik := ownerKey(coin.To, k)
			state.Delete(ik)
			if _, created := out.Writes[ik]; created {
				delete(out.Writes, ik)
			} else {
				deleted[ik] = true
			}
			spent[k] = true
			// Outputs produced and consumed inside one execution need no persisted delete.
			if _, created := out.Writes[k]; created {
				delete(out.Writes, k)
			} else {
				deleted[k] = true
			}
		}
		points, _ := Outpoints(tx)
		for i, coin := range t.Outputs {
			outputs, err = asset.AddUint64(outputs, coin.Amount)
			if err != nil {
				return reject(core.TransactionRejected, "output amount overflow")
			}
			k := outputKey(points[i])
			exists, err := state.Has(ctx, k)
			if err != nil {
				return model.Transition{}, err
			}
			if exists || deleted[k] {
				return reject(core.TransactionRejected, "output collision")
			}
			encoded := encode(coin)
			state.Set(k, encoded)
			out.Writes[k] = bytes.Clone(encoded)
			ik := ownerKey(coin.To, k)
			state.Set(ik, []byte{1})
			out.Writes[ik] = []byte{1}
		}
		if outputs > inputs {
			return reject(core.TransactionRejected, "outputs exceed inputs")
		}
		fees, err = asset.AddUint64(fees, inputs-outputs)
		if err != nil {
			return reject(core.TransactionRejected, "fee total overflow")
		}
		out.Receipts = append(out.Receipts, core.Receipt{TransactionID: tx.ID(), Data: []byte{1}})
	}
	for k := range deleted {
		out.Deletes = append(out.Deletes, k)
	}
	sort.Strings(out.Deletes)
	out.Effects = []model.Effect{asset.Fee(assetcap.Units(fees))}
	return out, nil
}
func (e *Engine) Credit(ctx context.Context, parent core.StateReader, mint assetcap.Mint) (model.Transition, error) {
	if e.maturity != 0 {
		return model.Transition{}, fmt.Errorf("utxo mint requires height context")
	}
	return e.CreditAtHeight(ctx, parent, mint, 0)
}
func (e *Engine) CreditAtHeight(ctx context.Context, parent core.StateReader, mint assetcap.Mint, height uint64) (model.Transition, error) {
	if err := ctx.Err(); err != nil {
		return model.Transition{}, err
	}
	amount, err := nativeAmount(mint.Amount)
	if err != nil {
		return model.Transition{}, err
	}
	if mint.ID == "" || amount == 0 {
		return model.Transition{}, fmt.Errorf("invalid mint")
	}
	hash := sha256.Sum256(append([]byte("gochainkit/utxo/mint/v1\x00"), []byte(mint.ID)...))
	k := outputKey(Outpoint{TransactionID: hash})
	state := view.New(parent)
	marker := "model/utxo/mint/" + string(mint.ID)
	if exists, err := state.Has(ctx, marker); err != nil {
		return model.Transition{}, err
	} else if exists {
		return model.Transition{}, fmt.Errorf("mint already applied")
	}
	if exists, err := state.Has(ctx, k); err != nil {
		return model.Transition{}, err
	} else if exists {
		return model.Transition{}, fmt.Errorf("mint output collision")
	}
	if height > ^uint64(0)-e.maturity {
		return model.Transition{}, fmt.Errorf("coinbase maturity overflow")
	}
	writes := map[string][]byte{k: encode(Output{To: mint.To, Amount: amount}), ownerKey(mint.To, k): []byte{1}, marker: []byte{1}}
	if e.maturity != 0 {
		writes[maturityKey(k)] = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, height), height+e.maturity)
	}
	return model.Transition{Writes: writes}, nil
}

var _ assetcap.Currency = (*Engine)(nil)

// CheckAdmission executes the single transaction at head with execution rules.
// Unavailable inputs and immature coinbase stay deferred, as in execution. The
// quota key is the owner of the first input, which the signature binds.
func (e *Engine) CheckAdmission(ctx context.Context, s core.StateReader, tx core.Transaction, execution model.ExecutionContext) (core.Admission, error) {
	if err := e.ValidateTransaction(ctx, tx); err != nil {
		return core.Admission{}, err
	}
	var height uint64
	if h, ok := execution.(model.HeightContext); ok {
		height = h.Height()
	} else if e.maturity != 0 {
		return core.Admission{}, fmt.Errorf("utxo maturity requires height context")
	}
	t, _ := Unwrap(tx)
	owner := asset.AddressOf(t.Inputs[0].PublicKey)
	out := core.Admission{Sender: string(owner[:])}
	_, err := e.execute(ctx, s, []core.Transaction{tx}, height)
	if err == nil {
		return out, nil
	}
	var disposition *core.TransactionError
	if errors.As(err, &disposition) && disposition.Disposition == core.TransactionDeferred {
		out.Deferred = true
		return out, nil
	}
	return core.Admission{}, err
}

var _ model.Admitter = (*Engine)(nil)

func (e *Engine) Lookup(ctx context.Context, s core.StateReader, p Outpoint) (Output, error) {
	return Lookup(ctx, s, p)
}

// nativeAmount narrows an amount for a 64-bit model, refusing larger values.
func nativeAmount(a assetcap.Amount) (uint64, error) {
	v, ok := a.Uint64()
	if !ok {
		return 0, fmt.Errorf("%w: %s exceeds this model's 64-bit values", assetcap.ErrAmountOverflow, a)
	}
	return v, nil
}
