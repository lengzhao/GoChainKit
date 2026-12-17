package account

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"strings"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// Contract transaction rules
//
// A contract transaction is signed by an account like a transfer and consumes
// the next nonce. KindDeploy carries Code; KindCall carries Input for the
// contract at To, whose vm address is ContractID(To).
//
//   - Address: the code address of the package (contract.Address), the same
//     on every chain and shard; chain, shard, deployer, nonce and initial state
//     never enter it. A package deploys once per chain, without upgrade or
//     replacement; a second deployment reverts. The signed Shard alone
//     selects the chain (protocol.md D4–D8), and each chain keeps its own
//     state for the address.
//   - Reservation: Fee, which must cover GasLimit*GasPrice, is debited and
//     the nonce advanced before execution. Too little balance, a nonce gap or
//     a full block gas budget defers the transaction; nothing is charged.
//   - Intrinsic gas: CallGas + ByteGas*len(Input) for calls; DeployGas +
//     ByteGas*len(Code) + StoreByteGas*len(package) for deployments. Intrinsic
//     gas above GasLimit is OutOfGas.
//   - Settlement: the charge is GasUsed*GasPrice, where GasPrice is the
//     chain's fee table price at the block height (fees.go), else the gas
//     schedule's. It joins the block fee effect; Fee minus the charge is
//     refunded.
//     OutOfGas uses the whole limit.
//   - Rollback: the state and events of a Revert/OutOfGas transaction are
//     discarded, while the nonce and fee stay. A failing nested call fails the
//     whole call tree in the vm, so it rolls back the entire transaction.
//     Earlier transactions of the block are unaffected.
//   - Receipt: canonical JSON Receipt. Transfers keep the one-byte receipt 1.
//   - Local faults (storage, cancellation, timeouts) abort block execution and
//     never become receipts.

// MaxContractTransactionBytes bounds one encoded contract transaction. Deploy
// packages are carried compressed; a 4.8 MB Go contract compresses to about
// 1.3 MB.
const MaxContractTransactionBytes = 3 << 20

// maxEncoded bounds the encoding of one transaction kind.
func maxEncoded(kind uint8) int {
	switch kind {
	case KindClaim:
		return MaxClaimBytes
	case KindDeploy, KindCall:
		return MaxContractTransactionBytes
	}
	return MaxTransactionBytes
}

// maxEncoded bounds any encoding this engine may accept, before decoding.
func (e *Engine) maxEncoded() int {
	if e.contracts != nil {
		return max(MaxClaimBytes, MaxContractTransactionBytes)
	}
	return MaxClaimBytes
}

const (
	// MaxCodeBytes bounds the compressed package in a deploy transaction.
	MaxCodeBytes = 2 << 20
	// MaxPackageBytes bounds the decompressed package (contract.MaxPackage).
	MaxPackageBytes = 32 << 20
	// MaxInputBytes bounds call input (contract.MaxInput).
	MaxInputBytes = 128 << 10
)

// GasSchedule holds consensus gas rules. Zero fields take the defaults.
type GasSchedule struct {
	// MaxGas bounds GasLimit of one transaction; BlockGas bounds the sum of
	// GasLimit over a block's contract transactions (MaxGas <= BlockGas).
	MaxGas   uint64 `json:"maxGas"`
	BlockGas uint64 `json:"blockGas"`
	// GasPrice is the fixed price of one gas unit; it is never zero, so
	// failing transactions always cost their sender.
	GasPrice     assetcap.Amount `json:"gasPrice"`
	CallGas      uint64          `json:"callGas"`
	DeployGas    uint64          `json:"deployGas"`
	ByteGas      uint64          `json:"byteGas"`
	StoreByteGas uint64          `json:"storeByteGas"`
	// CrossGas bounds the total gas of the calls one block sends to one
	// neighbor, and that a block accepts from one neighbor (crosschain.go).
	CrossGas uint64 `json:"crossGas"`
}

// DefaultGasSchedule fits the reference 4.8 MB Go contract (about 10.2M gas to
// deploy) and three such deployments per block within default journal limits.
var DefaultGasSchedule = GasSchedule{MaxGas: 20_000_000, BlockGas: 30_000_000, GasPrice: assetcap.Units(1), CallGas: 21_000, DeployGas: 100_000, ByteGas: 4, StoreByteGas: 1, CrossGas: 10_000_000}

func (g GasSchedule) withDefaults() GasSchedule {
	d := DefaultGasSchedule
	if g.GasPrice.IsZero() {
		g.GasPrice = d.GasPrice
	}
	for _, f := range []struct{ v, d *uint64 }{{&g.MaxGas, &d.MaxGas}, {&g.BlockGas, &d.BlockGas}, {&g.CallGas, &d.CallGas}, {&g.DeployGas, &d.DeployGas}, {&g.ByteGas, &d.ByteGas}, {&g.StoreByteGas, &d.StoreByteGas}, {&g.CrossGas, &d.CrossGas}} {
		if *f.v == 0 {
			*f.v = *f.d
		}
	}
	return g
}

// ContractConfig enables contract transactions. Runtime executes and deploys;
// Journals provides per-block rollback journals (normally storage/journal,
// whose limits must be identical on every node).
type ContractConfig struct {
	Runtime  capcontract.Engine
	Journals capstate.Factory
	Gas      GasSchedule
}

type contracts struct {
	runtime  capcontract.Engine
	journals capstate.Factory
	gas      GasSchedule
	binding  string
}

func newContracts(c ContractConfig) (*contracts, error) {
	if c.Runtime == nil || c.Journals == nil {
		return nil, errors.New("account contracts require a runtime and a journal factory")
	}
	g := c.Gas.withDefaults()
	if g.MaxGas > g.BlockGas {
		return nil, errors.New("account contracts: maxGas exceeds blockGas")
	}
	data, err := json.Marshal(struct {
		Runtime capcontract.RuntimeID
		Gas     GasSchedule
	}{c.Runtime.Identity(), g})
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	return &contracts{runtime: c.Runtime, journals: c.Journals, gas: g, binding: hex.EncodeToString(sum[:])}, nil
}

func (t Transaction) isContract() bool { return t.Kind == KindDeploy || t.Kind == KindCall }

// checkShape enforces the engine-independent layout of signed kinds.
func (t Transaction) checkShape() error {
	if (t.Kind == KindCreateShard) != (t.Create != nil) {
		return fmt.Errorf("creation payload only on shard creation requests")
	}
	if !t.isVault() && (t.Candidate != nil || t.Shares != nil || t.Ticket != 0) {
		return fmt.Errorf("vault payload only on vault transactions")
	}
	switch {
	case t.isVault():
		return t.checkVaultShape()
	case t.isGovernance():
		return t.checkGovernanceShape()
	case t.Kind == KindCreateShard:
		if t.Amount.IsZero() || t.To != (assetcap.Address{}) || len(t.Code) != 0 || len(t.Input) != 0 || t.GasLimit != 0 {
			return fmt.Errorf("invalid shard creation request")
		}
		if err := t.Create.checkShape(); err != nil {
			return err
		}
	case !t.isContract():
		if t.Amount.IsZero() || len(t.Code) != 0 || len(t.Input) != 0 || t.GasLimit != 0 {
			return fmt.Errorf("invalid account transfer")
		}
	case t.Kind == KindDeploy && (len(t.Code) == 0 || len(t.Input) != 0 || t.To != (assetcap.Address{})):
		return fmt.Errorf("invalid deploy transaction")
	case t.Kind == KindCall && (len(t.Input) == 0 || len(t.Code) != 0 || t.To == (assetcap.Address{})):
		return fmt.Errorf("invalid call transaction")
	case !t.Amount.IsZero() || t.GasLimit == 0 || t.Fee.IsZero():
		return fmt.Errorf("contract transactions need gas and fee and move no amount")
	}
	_, err := t.cost()
	return err
}

// cost is the balance a transaction needs: Amount+Fee (a contract
// transaction's whole Fee is reserved).
// Unstaking pays its fee from the balance and moves no balance out.
func (t Transaction) cost() (assetcap.Amount, error) {
	if t.Kind == KindUnstake {
		return t.Fee, nil
	}
	return t.Amount.Add(t.Fee)
}

// validate applies the stateless contract rules; price is the gas price when
// it does not depend on the height, else 0 and execution checks the fee.
func (c *contracts) validate(t Transaction, price assetcap.Amount) error {
	least, err := price.MulUint64(t.GasLimit)
	switch {
	case t.GasLimit > c.gas.MaxGas:
		return fmt.Errorf("gas limit above %d", c.gas.MaxGas)
	case err != nil || t.Fee.Less(least):
		return fmt.Errorf("fee below gas limit times gas price %d", price)
	case len(t.Code) > MaxCodeBytes:
		return fmt.Errorf("deploy code too large")
	case len(t.Input) > MaxInputBytes:
		return fmt.Errorf("call input too large")
	}
	return nil
}

// ContractID is the vm address of the contract account address.
func ContractID(address assetcap.Address) core.ID {
	return core.ID("contract_" + hex.EncodeToString(address[:]))
}

// ContractAddress is the account address of a vm contract address.
func ContractAddress(id core.ID) (assetcap.Address, error) {
	var a assetcap.Address
	raw, ok := strings.CutPrefix(string(id), "contract_")
	if b, err := hex.DecodeString(raw); !ok || err != nil || len(b) != len(a) || hex.EncodeToString(b) != raw {
		return a, fmt.Errorf("invalid contract address %q", id)
	}
	b, _ := hex.DecodeString(raw)
	copy(a[:], b)
	return a, nil
}

func hasContract(txs []core.Transaction) bool {
	for _, tx := range txs {
		if t, ok := tx.(*transaction); ok && t != nil && t.value.isContract() {
			return true
		}
	}
	return false
}

// CompressCode encodes a contract package for a deploy transaction. Any valid
// DEFLATE stream of the package is accepted; this is the reference encoder.
func CompressCode(pkg []byte) ([]byte, error) {
	if len(pkg) == 0 || len(pkg) > MaxPackageBytes {
		return nil, fmt.Errorf("invalid contract package size")
	}
	var b bytes.Buffer
	w, err := flate.NewWriter(&b, flate.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(pkg); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// decompress inflates at most MaxPackageBytes; malformed or oversized code is
// an agreed deployment failure.
func decompress(code []byte) ([]byte, error) {
	r := flate.NewReader(bytes.NewReader(code))
	defer r.Close()
	pkg, err := io.ReadAll(io.LimitReader(r, MaxPackageBytes+1))
	if err != nil || len(pkg) == 0 || len(pkg) > MaxPackageBytes {
		return nil, fmt.Errorf("%w: invalid compressed code", capcontract.ErrRejected)
	}
	return pkg, nil
}

// Receipt statuses.
const (
	StatusSuccess  = "success"
	StatusRevert   = "revert"
	StatusOutOfGas = "outOfGas"
)

// Receipt is the canonical receipt of a contract transaction.
type Receipt struct {
	Status   string          `json:"status"`
	GasUsed  uint64          `json:"gasUsed"`
	Fee      assetcap.Amount `json:"fee"`
	Refund   assetcap.Amount `json:"refund"`
	Contract string          `json:"contract,omitempty"`
	Output   []byte          `json:"output,omitempty"`
	Events   []ReceiptEvent  `json:"events,omitempty"`
	// Messages are the encoded envelopes a successful call sends, in Seq
	// order (crosschain.go).
	Messages [][]byte `json:"messages,omitempty"`
}

// ReceiptEvent is one event of a successful contract transaction.
type ReceiptEvent struct {
	Kind string `json:"kind"`
	Data []byte `json:"data"`
}

// TransferReceipt is the receipt of every executed transfer.
var TransferReceipt = []byte{1}

// DecodeReceipt decodes a contract transaction receipt.
func DecodeReceipt(data []byte) (Receipt, error) {
	var r Receipt
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&r); err != nil {
		return Receipt{}, fmt.Errorf("invalid contract receipt: %w", err)
	}
	return r, nil
}

// SenderID is the contract-visible identity of an account address: lowercase
// hex, also the Sender of its deployments.
func SenderID(address assetcap.Address) core.ID { return core.ID(hex.EncodeToString(address[:])) }

// execute applies one contract transaction on j. blockGas accumulates the
// GasLimit of the block's contract transactions.
func (c *contracts) execute(ctx context.Context, e *Engine, j capstate.Journal, env model.ExecutionContext, tx core.Transaction, t Transaction, blockGas *uint64, rule FeeRule, bc *blockCross) ([]byte, assetcap.Amount, error) {
	if err := e.checkFee(t, rule); err != nil {
		return nil, assetcap.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: core.TransactionRejected, Cause: err}
	}
	price := e.gasPrice(rule)
	sender := asset.AddressOf(t.PublicKey)
	balance, nonce, err := read(ctx, j, sender)
	if err != nil {
		return nil, assetcap.Amount{}, err
	}
	reject := func(disposition core.TransactionDisposition, cause string) ([]byte, assetcap.Amount, error) {
		return nil, assetcap.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: disposition, Cause: fmt.Errorf("%s", cause)}
	}
	if nonce == ^uint64(0) || t.Nonce <= nonce {
		return reject(core.TransactionRejected, "nonce already consumed")
	}
	if t.Nonce != nonce+1 {
		return reject(core.TransactionDeferred, "nonce predecessor missing")
	}
	reserve := t.Fee
	left, err := balance.Sub(reserve)
	if err != nil {
		return reject(core.TransactionDeferred, "insufficient balance for gas")
	}
	if *blockGas+t.GasLimit > c.gas.BlockGas {
		return reject(core.TransactionDeferred, "block gas limit reached")
	}
	*blockGas += t.GasLimit
	if err := j.Set(ctx, key(sender), encodeAccount(left, t.Nonce)); err != nil {
		return nil, assetcap.Amount{}, err
	}

	cp, err := j.Checkpoint(ctx)
	if err != nil {
		return nil, assetcap.Amount{}, err
	}
	h := &host{state: j, env: env}
	if bc != nil {
		h.x = &xchain{bc: bc}
	}
	r := Receipt{Status: StatusSuccess}
	if t.Kind == KindDeploy {
		err = c.deploy(ctx, e, j, tx, sender, t, &r)
	} else {
		err = c.call(ctx, h, sender, t, &r)
	}
	if err != nil {
		return nil, assetcap.Amount{}, errors.Join(err, j.Revert(ctx, cp))
	}
	if r.Status != StatusSuccess {
		if err := j.Revert(ctx, cp); err != nil {
			return nil, assetcap.Amount{}, err
		}
		r.Contract, r.Output = "", nil
	} else {
		if err := j.Release(ctx, cp); err != nil {
			return nil, assetcap.Amount{}, err
		}
		r.Events = h.events
		if h.x != nil {
			if r.Messages, err = h.x.commit(tx); err != nil {
				return nil, assetcap.Amount{}, err
			}
		}
	}

	// Settle after execution: contracts cannot move native balances, but the
	// balance is re-read so settlement never depends on that assumption.
	// GasUsed <= GasLimit and GasLimit*price <= Fee, so neither step fails.
	if r.Fee, err = price.MulUint64(r.GasUsed); err != nil {
		return nil, assetcap.Amount{}, err
	}
	if r.Refund, err = reserve.Sub(r.Fee); err != nil {
		return nil, assetcap.Amount{}, err
	}
	if !r.Refund.IsZero() {
		balance, nonce, err := read(ctx, j, sender)
		if err != nil {
			return nil, assetcap.Amount{}, err
		}
		if balance, err = balance.Add(r.Refund); err != nil {
			return nil, assetcap.Amount{}, err
		}
		if err := j.Set(ctx, key(sender), encodeAccount(balance, nonce)); err != nil {
			return nil, assetcap.Amount{}, err
		}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return nil, assetcap.Amount{}, err
	}
	return data, r.Fee, nil
}

// intrinsic charges fixed gas; false means it exceeds the limit (OutOfGas).
func intrinsic(limit uint64, r *Receipt, parts ...[2]uint64) bool {
	var total uint64
	for _, p := range parts {
		hi, lo := bits.Mul64(p[0], p[1])
		sum, carry := bits.Add64(total, lo, 0)
		if hi != 0 || carry != 0 || sum > limit {
			r.Status, r.GasUsed = StatusOutOfGas, limit
			return false
		}
		total = sum
	}
	r.GasUsed = total
	return true
}

func (c *contracts) deploy(ctx context.Context, e *Engine, j capstate.Journal, tx core.Transaction, sender assetcap.Address, t Transaction, r *Receipt) error {
	g := c.gas
	if !intrinsic(t.GasLimit, r, [2]uint64{1, g.DeployGas}, [2]uint64{g.ByteGas, uint64(len(t.Code))}) {
		return nil
	}
	pkg, err := decompress(t.Code)
	if err != nil {
		r.Status = StatusRevert
		return nil
	}
	if !intrinsic(t.GasLimit, r, [2]uint64{1, g.DeployGas}, [2]uint64{g.ByteGas, uint64(len(t.Code))}, [2]uint64{g.StoreByteGas, uint64(len(pkg))}) {
		return nil
	}
	address, err := c.runtime.Deploy(ctx, j, pkg)
	if errors.Is(err, capcontract.ErrRejected) {
		r.Status = StatusRevert
		return nil
	}
	if err != nil {
		return err
	}
	r.Contract = string(address)
	return nil
}

func (c *contracts) call(ctx context.Context, h *host, sender assetcap.Address, t Transaction, r *Receipt) error {
	g := c.gas
	if !intrinsic(t.GasLimit, r, [2]uint64{1, g.CallGas}, [2]uint64{g.ByteGas, uint64(len(t.Input))}) {
		return nil
	}
	base := r.GasUsed
	res, err := c.runtime.Execute(ctx, capcontract.Request{Caller: SenderID(sender), Contract: ContractID(t.To), Input: t.Input, Budget: t.GasLimit - base}, h.contract())
	if err != nil {
		return err
	}
	if res.Used > t.GasLimit-base {
		return fmt.Errorf("contract runtime used %d gas over budget %d", res.Used, t.GasLimit-base)
	}
	r.GasUsed = base + res.Used
	switch res.Status {
	case capcontract.Success:
		r.Output = res.Output
	case capcontract.OutOfGas:
		r.Status, r.GasUsed = StatusOutOfGas, t.GasLimit
	default:
		r.Status = StatusRevert
	}
	return nil
}

// getter and store let transfers run on a view or on a journal.
type getter interface {
	Get(context.Context, string) ([]byte, bool, error)
}
type store interface {
	getter
	Set(context.Context, string, []byte) error
}
type viewStore struct{ *view.View }

func (v viewStore) Set(_ context.Context, k string, value []byte) error {
	v.View.Set(k, value)
	return nil
}

// stateReader adapts a core snapshot to the journal baseline interface.
type stateReader struct{ s core.StateReader }

func (r stateReader) Get(ctx context.Context, k string) ([]byte, bool, error) {
	if r.s == nil {
		return nil, false, ctx.Err()
	}
	v, err := r.s.Get(ctx, []byte(k))
	if errors.Is(err, core.ErrNotFound) {
		return nil, false, nil
	}
	return v, err == nil, err
}
