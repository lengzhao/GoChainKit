package account

import (
	"bytes"
	"compress/flate"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"strings"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/capability"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/internal/view"
	"github.com/lengzhao/GoChainKit/model/system"
)

// Contract transaction rules
//
// All transactions carry an explicit contract, method and arguments.
//   - Address: the code address of the package (contract.Address), the same
//     on every chain and shard; chain, shard, deployer, nonce and initial state
//     never enter it. A package deploys once per chain, without upgrade or
//     replacement; a second deployment reverts. The signed Shard alone
//     selects the chain, and each chain keeps its own
//     state for the address.
//   - Reservation: GasLimit*GasPrice, bounded by MaxFee, is debited and
//     the nonce advanced before execution. Too little balance, a nonce gap or
//     a full block gas budget defers the transaction; nothing is charged.
//   - VM gas: CallGas + ByteGas*(len(Method)+len(Args)) for calls; DeployGas +
//     ByteGas*len(Code) + StoreByteGas*len(package) for deployments. Intrinsic
//     gas above GasLimit is OutOfGas.
//   - Settlement: the charge is GasUsed*GasPrice, where GasPrice is the
//     chain's fee table price at the block height (fees.go), else the gas
//     schedule's. It joins the block fee effect; the reservation minus the charge is
//     refunded.
//     OutOfGas uses the whole limit.
//   - Rollback: the state and events of a Revert/OutOfGas transaction are
//     discarded, while the nonce and fee stay. A failing nested call fails the
//     whole call tree in the vm, so it rolls back the entire transaction.
//     Earlier transactions of the block are unaffected.
//   - Receipt: canonical CBOR Receipt. Shared by all transaction kinds.
//   - Local faults (storage, cancellation, timeouts) abort block execution and
//     never become receipts.

// MaxContractTransactionBytes bounds one encoded contract transaction. Deploy
// packages are carried compressed; a 4.8 MB Go contract compresses to about
// 1.3 MB.
const MaxContractTransactionBytes = 3 << 20

// maxEncoded bounds any encoding this engine may accept, before decoding.
func (e *Engine) maxEncoded() int {
	if e.contracts != nil {
		return MaxContractTransactionBytes
	}
	return 64 << 10 // maximum native call size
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
	// ObjectBlockSeconds converts lease durations to heights on this chain.
	ObjectBlockSeconds uint64 `json:"objectBlockSeconds,omitempty"`
	ObjectGasPerKiBDay uint64 `json:"objectGasPerKiBDay,omitempty"`
	// MaxGas bounds GasLimit of one transaction; BlockGas bounds the sum of
	// GasLimit over all account transactions in a block (MaxGas <= BlockGas).
	MaxGas   uint64 `json:"maxGas"`
	BlockGas uint64 `json:"blockGas"`
	// GasPrice is the fallback when the fee table does not set a price.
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
// deploy) within the default journal limits.
var DefaultGasSchedule = GasSchedule{ObjectBlockSeconds: 1, ObjectGasPerKiBDay: 1000, MaxGas: 20_000_000, BlockGas: 30_000_000, GasPrice: assetcap.Units(1), CallGas: 21_000, DeployGas: 100_000, ByteGas: 4, StoreByteGas: 1, CrossGas: 10_000_000}

func (g GasSchedule) withDefaults() GasSchedule {
	d := DefaultGasSchedule
	if g.GasPrice.IsZero() {
		g.GasPrice = d.GasPrice
	}
	for _, f := range []struct{ v, d *uint64 }{{&g.ObjectBlockSeconds, &d.ObjectBlockSeconds}, {&g.ObjectGasPerKiBDay, &d.ObjectGasPerKiBDay}, {&g.MaxGas, &d.MaxGas}, {&g.BlockGas, &d.BlockGas}, {&g.CallGas, &d.CallGas}, {&g.DeployGas, &d.DeployGas}, {&g.ByteGas, &d.ByteGas}, {&g.StoreByteGas, &d.StoreByteGas}, {&g.CrossGas, &d.CrossGas}} {
		if *f.v == 0 {
			*f.v = *f.d
		}
	}
	return g
}

// ContractConfig enables Go extensions independently of the optional VM.
// Journals provides per-block rollback journals (normally storage/journal,
// whose limits must be identical on every node).
type ContractConfig struct {
	Source       *SourceConfig
	Resolver     SourceResolver
	MaxCallDepth int
	Native       []GoContract
	Runtime      capcontract.Engine
	Journals     capstate.Factory
	Gas          GasSchedule
}

type contracts struct {
	engine    *Engine
	source    *SourceConfig
	resolver  SourceResolver
	depth     int
	directory *goDirectory
	runtime   capcontract.Engine
	journals  capstate.Factory
	gas       GasSchedule
	binding   string
}

func newContracts(c ContractConfig) (*contracts, error) {
	if capability.IsNil(c.Journals) || c.Runtime == nil && len(c.Native) == 0 {
		return nil, errors.New("contracts require journals and a VM or native methods")
	}
	depth := c.MaxCallDepth
	var identity capcontract.RuntimeID
	if c.Runtime != nil {
		if capability.IsNil(c.Runtime) {
			return nil, errors.New("nil contract runtime")
		}
		identity = c.Runtime.Identity()
		if identity == "" {
			return nil, errors.New("contract runtime identity required")
		}
		if d, ok := c.Runtime.(capcontract.DepthLimit); ok {
			if depth != 0 && depth != d.MaxCallDepth() {
				return nil, errors.New("inconsistent call depth")
			}
			depth = d.MaxCallDepth()
		}
	}
	if depth == 0 {
		depth = 8
	}
	if depth < 1 {
		return nil, errors.New("invalid call depth")
	}
	g := c.Gas.withDefaults()
	// Bound the product of bytes, lease seconds and rate in uint64.
	if g.ObjectBlockSeconds > leaseDay || g.ObjectGasPerKiBDay > 100000 {
		return nil, errors.New("invalid object lease parameters")
	}
	if g.MaxGas > g.BlockGas {
		return nil, errors.New("account contracts: maxGas exceeds blockGas")
	}
	native, specs, err := registerGo(c.Native)
	if err != nil {
		return nil, err
	}
	data, err := wirecodec.Marshal(struct {
		Depth   int
		Native  map[uint8]goSpec
		Runtime capcontract.RuntimeID
		Gas     GasSchedule
	}{depth, specs, identity, g})
	if err != nil {
		return nil, err
	}
	source, err := c.Source.normalized()
	if err != nil {
		return nil, err
	}
	if source != nil {
		if capability.IsNil(c.Resolver) || capability.IsNil(c.Runtime) {
			return nil, errors.New("source publishing requires runtime and resolver")
		}
		data, err = wirecodec.Marshal([]any{"source/v1", data, source})
		if err != nil {
			return nil, err
		}
	}
	sum := sha256.Sum256(data)
	return &contracts{source: source, resolver: c.Resolver, depth: depth, directory: &goDirectory{methods: native}, runtime: c.Runtime, journals: c.Journals, gas: g, binding: hex.EncodeToString(sum[:])}, nil
}

// validate applies the stateless contract rules; price is the gas price when
// it does not depend on the height, else 0 and execution checks the fee.
func (c *contracts) validate(t Transaction, price assetcap.Amount) error {
	if c.runtime == nil && (t.IsDeploy() || !system.Reserved(t.Contract)) {
		return fmt.Errorf("VM disabled")
	}
	if system.Reserved(t.Contract) && !t.IsDeploy() && !t.IsPublish() && c.directory.methods[t.Contract][t.Method].Gas == 0 {
		return fmt.Errorf("unknown native method")
	}
	least, err := gasFee(t.Gas(), price)
	switch {
	case t.Gas() > c.gas.MaxGas:
		return fmt.Errorf("gas limit above %d", c.gas.MaxGas)
	case err != nil || t.MaxFee.Less(least):
		return fmt.Errorf("fee below gas limit times gas price %d", price)
	case len(t.code()) > MaxCodeBytes:
		return fmt.Errorf("deploy code too large")
	case t.IsPublish():
		return c.source.validate(t.Args)
	case len(t.input()) > MaxInputBytes:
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

type Receipt = execution.Receipt
type ReceiptEvent = execution.Event

func DecodeReceipt(data []byte) (Receipt, error) { return execution.DecodeReceipt(data) }

// SenderID is the contract-visible identity of an account address: lowercase
// hex, also the Sender of its deployments.
func SenderID(address assetcap.Address) core.ID { return core.ID(hex.EncodeToString(address[:])) }

// The caller has reserved gas and consumed the nonce outside this checkpoint.
func (c *contracts) execute(ctx context.Context, j capstate.Journal, call *execution.Context, input []byte, bc *blockCross, run entry) (execution.Result, error) {
	h := &host{contracts: c, invocation: call, state: j}
	if bc != nil {
		h.x = &xchain{bc: bc, sender: call.Outbound}
	}
	r, err := h.execute(ctx, input, run)
	result := execution.Result{Receipt: r}
	if err == nil && r.Status == StatusSuccess {
		result.Out = h.out
		result.Burn = h.burn
	}
	return result, err
}

// All journal-backed invocations, including inbound messages, settle their
// host flags before releasing the outer checkpoint.
func (h *host) execute(ctx context.Context, input []byte, run entry) (Receipt, error) {
	c, call, j := h.contracts, h.invocation, h.state
	cp, err := j.Checkpoint(ctx)
	if err != nil {
		return Receipt{}, err
	}
	r := Receipt{Status: StatusSuccess}
	if h.x != nil && h.x.inbound != nil {
		if system.Reserved(call.Contract) {
			r.Status = StatusRevert
		} else {
			err = c.invokeVM(ctx, h, capcontract.Request{Caller: capcontract.CrossChainCaller(h.x.inbound.Origin), Contract: ContractID(call.Contract), Input: input, Budget: call.GasLimit}, &r)
		}
	} else {
		err = run(ctx, h, input, &r)
	}
	if h.fault != nil {
		err = h.fault
	}
	if h.exhausted {
		r.Status = StatusOutOfGas
		r.GasUsed = call.GasLimit
	} else if h.failed && r.Status == StatusSuccess {
		r.Status = StatusRevert
	}
	if err != nil {
		return Receipt{}, errors.Join(err, j.Revert(ctx, cp))
	}
	if r.Status != StatusSuccess {
		if err := j.Revert(ctx, cp); err != nil {
			return Receipt{}, err
		}
		r.Contract, r.Output = "", nil
		call.Outbound = nil
	} else {
		if err := j.Release(ctx, cp); err != nil {
			return Receipt{}, err
		}
		r.Events = call.Events()

	}

	return r, nil
}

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

func (c *contracts) deploy(ctx context.Context, j capstate.Journal, call *execution.Context, input []byte, r *Receipt) error {
	g := c.gas
	if !intrinsic(call.GasLimit, r, [2]uint64{1, g.DeployGas}, [2]uint64{g.ByteGas, uint64(len(input))}) {
		return nil
	}
	pkg, err := decompress(input)
	if err != nil {
		r.Status = StatusRevert
		return nil
	}
	if !intrinsic(call.GasLimit, r, [2]uint64{1, g.DeployGas}, [2]uint64{g.ByteGas, uint64(len(input))}, [2]uint64{g.StoreByteGas, uint64(len(pkg))}) {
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
	if a, decodeErr := ContractAddress(address); decodeErr == nil && system.Reserved(a) {
		r.Status = StatusRevert
		return nil
	}
	if c.source != nil {
		a, err := ContractAddress(address)
		if err != nil {
			return err
		}
		if _, found, err := j.Get(ctx, SourceKey(a)); err != nil {
			return err
		} else if found {
			r.Status = StatusRevert
			return nil
		}
	}
	r.Contract = string(address)
	return nil
}

func (c *contracts) call(ctx context.Context, h *host, call *execution.Context, input []byte, r *Receipt) error {
	g := c.gas
	if !intrinsic(call.GasLimit, r, [2]uint64{1, g.CallGas}, [2]uint64{g.ByteGas, uint64(len(input) + len(call.Method))}) {
		return nil
	}
	base := r.GasUsed
	return c.invokeVM(ctx, h, capcontract.Request{Caller: SenderID(call.Caller()), Contract: ContractID(call.Address()), Method: call.Method, Input: input, Budget: call.GasLimit - base}, r)
}

func (c *contracts) invokeVM(ctx context.Context, h *host, req capcontract.Request, r *Receipt) error {
	base, call := r.GasUsed, h.invocation
	res, err := c.runtime.Execute(ctx, req, h.contract())
	if err != nil {
		return err
	}
	if res.Used > call.GasLimit-base {
		return fmt.Errorf("contract runtime used %d gas over budget %d", res.Used, call.GasLimit-base)
	}
	r.GasUsed = base + res.Used
	switch res.Status {
	case capcontract.Success:
		r.Output = res.Output
	case capcontract.OutOfGas:
		r.Status, r.GasUsed = StatusOutOfGas, call.GasLimit
	default:
		r.Status = StatusRevert
	}
	return nil
}

// getter and store let transfers run on a view or on a journal.
type store = execution.Store
type viewStore struct{ *view.View }

func (v viewStore) Delete(_ context.Context, k string) error { v.View.Delete(k); return nil }
func (v viewStore) Set(_ context.Context, k string, value []byte) error {
	v.View.Set(k, value)
	return nil
}

// stateReader adapts a core snapshot to the journal baseline interface.
type stateReader struct{ s core.StateReader }

func (r stateReader) Get(ctx context.Context, k string) ([]byte, bool, error) {
	return view.Read(ctx, r.s, k)
}
