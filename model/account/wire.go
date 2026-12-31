package account

import (
	"bytes"
	"encoding/json"
	"fmt"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	codec "github.com/lengzhao/GoChainKit/common/contractabi"
	"github.com/lengzhao/GoChainKit/common/jsoncodec"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"
)

const TransactionVersion = 1

type Call = execution.Call
type Transaction struct {
	Shard     *uint64 `json:",omitempty" cbor:",omitempty"`
	Nonce     uint64
	MaxFee    asset.Amount
	Allowance asset.Amount
	Call
	PublicKey []byte
	Signature []byte `json:",omitempty"`
}
type envelope Transaction
type wire struct {
	Version uint8
	envelope
}

func (t Transaction) MarshalJSON() ([]byte, error) {
	return json.Marshal(wire{TransactionVersion, envelope(t)})
}
func (t Transaction) MarshalCBOR() ([]byte, error) {
	return wirecodec.Marshal(wire{TransactionVersion, envelope(t)})
}
func (w wire) transaction() (Transaction, error) {
	if w.Version != TransactionVersion || !capcontract.ValidMethod(w.Method) {
		return Transaction{}, fmt.Errorf("invalid account version or method")
	}
	return Transaction(w.envelope), nil
}
func decodeBinaryBody(data []byte) (Transaction, error) {
	var w wire
	if err := wirecodec.Unmarshal(data, &w); err != nil {
		return Transaction{}, err
	}
	return w.transaction()
}
func (t *Transaction) UnmarshalJSON(data []byte) error {
	var w wire
	if err := jsoncodec.Strict(data, &w); err != nil {
		return err
	}
	v, err := w.transaction()
	if err == nil {
		*t = v
	}
	return err
}
func (t *Transaction) UnmarshalCBOR(data []byte) error { return t.UnmarshalCanonicalCBOR(data) }
func (t *Transaction) UnmarshalCanonicalCBOR(data []byte) error {
	v, err := decodeBinaryBody(data)
	if err == nil {
		*t = v
	}
	return err
}
func EncodedCall(to asset.Address, raw []byte, gas uint64) Call {
	method, args, err := codec.SplitCall(raw)
	if err != nil {
		return Call{}
	}
	return Call{Contract: to, Method: method, Args: args, GasLimit: gas}
}
func TransferCall(to asset.Address, amount asset.Amount) Call {
	return system.Asset.MustCall("Transfer", system.Transfer{To: to, Amount: amount})
}
func DeployCall(code []byte, gas uint64) Call {
	return Call{Contract: system.ContractManager.Address(), Method: "Deploy", Args: code, GasLimit: gas}
}
func (t Transaction) IsDeploy() bool {
	return t.Contract == system.ContractManager.Address() && t.Method == "Deploy"
}
func (t Transaction) IsTransfer() bool {
	return t.Contract == system.Asset.Address() && t.Method == "Transfer"
}

// TransferAmount reads the fixed local Asset.Transfer payload using its registered decoder.
func (t Transaction) TransferAmount() (asset.Amount, error) {
	transfer, err := t.LocalTransfer()
	return transfer.Amount, err
}

// LocalTransfer decodes the recipient and amount with the registered Asset decoder.
func (t Transaction) LocalTransfer() (system.Transfer, error) {
	if !t.IsTransfer() {
		return system.Transfer{}, fmt.Errorf("not a local transfer")
	}
	v, err := t.decodeNative()
	if err != nil {
		return system.Transfer{}, err
	}
	transfer, ok := v.Args.(*system.Transfer)
	if !ok {
		return system.Transfer{}, fmt.Errorf("invalid local transfer")
	}
	return *transfer, nil
}

func (t Transaction) metadata() execution.Metadata {
	return execution.Metadata{Shard: t.Shard, Nonce: t.Nonce, Allowance: t.Allowance, PublicKey: t.PublicKey, Signature: t.Signature}
}
func (t Transaction) nativeAddress() bool {
	return system.IsSystemAddress(t.Contract) && !t.IsDeploy() && !t.IsPublish() && t.Contract != system.Asset.Address()
}
func (t Transaction) decodeNative() (system.Invocation, error) {
	return system.Decode(t.metadata(), t.Call)
}
func (t Transaction) Native() (system.Invocation, bool) {
	if !t.nativeAddress() {
		return system.Invocation{}, false
	}
	v, err := t.decodeNative()
	return v, err == nil
}

func (t Transaction) isContract() bool {
	return t.IsPublish() || t.IsDeploy() || !system.IsSystemAddress(t.Contract)
}
func (t Transaction) Gas() uint64 { return t.GasLimit }
func (t Transaction) code() []byte {
	if t.IsDeploy() {
		return t.Args
	}
	return nil
}
func (t Transaction) input() []byte {
	if t.IsDeploy() {
		return nil
	}
	return t.Args
}
func (t Transaction) Destination() *uint64 {

	if v, ok := t.Native(); ok {
		return v.Destination()
	}
	return nil
}
func (t Transaction) CrossTransfer() bool { v, ok := t.Native(); return ok && v.Method == "Transfer" }
func (t Transaction) checkShape() error   { _, err := t.describe(); return err }
func (t Transaction) describe() (*transaction, error) {
	p := &transaction{value: t}
	if t.Contract == (asset.Address{}) || !capcontract.ValidMethod(t.Method) || t.GasLimit == 0 {
		return nil, fmt.Errorf("invalid contract, method or gas limit")
	}
	switch {
	case t.IsDeploy():
		if len(t.Args) == 0 {
			return nil, fmt.Errorf("invalid deploy")
		}
	case t.IsPublish():
		if t.Shard == nil || *t.Shard == 0 || !t.Allowance.IsZero() || t.MaxFee.IsZero() {
			return nil, fmt.Errorf("invalid publish envelope")
		}
		if _, err := DecodePublish(t.Args); err != nil {
			return nil, err
		}
	case t.Contract == system.ContractManager.Address():
		return nil, fmt.Errorf("unknown contract manager method")
	case system.IsSystemAddress(t.Contract):
		v, err := t.decodeNative()
		if err != nil {
			return nil, err
		}
		if err = v.Validate(); err != nil {
			return nil, err
		}
		// SPC quotes exactly the signed principal, never a governance
		// parameter or an arbitrary extra authorization.
		if len(t.PublicKey) == 65 && t.Allowance != v.Principal() {
			return nil, fmt.Errorf("SPC allowance must equal system principal")
		}
		p.native = &v
		p.cost = v.DirectSpend()
	default:
		if t.MaxFee.IsZero() || len(t.Args) == 0 {
			return nil, fmt.Errorf("missing arguments")
		}
	}
	return p, nil
}
func (p *transaction) maxEncoded() int {
	t := p.value
	if p.native != nil {
		return p.native.MaxBytes()
	}
	if t.isContract() {
		return MaxContractTransactionBytes
	}
	return MaxTransactionBytes
}

// Clone returns a transaction with independently owned buffers and shard.
func (t Transaction) Clone() Transaction { return t.clone() }

func (t Transaction) clone() Transaction {
	if t.Shard != nil {
		t.Shard = ShardID(*t.Shard)
	}
	t.PublicKey = bytes.Clone(t.PublicKey)
	t.Signature = bytes.Clone(t.Signature)
	t.Args = bytes.Clone(t.Args)
	return t
}
func NewCall(shard *uint64, nonce uint64, fee asset.Amount, p Call) (Transaction, error) {
	t := Transaction{Shard: shard, Nonce: nonce, MaxFee: fee, Call: p}
	if t.nativeAddress() {
		if _, err := t.decodeNative(); err != nil {
			return Transaction{}, err
		}
	}
	return t, nil
}
