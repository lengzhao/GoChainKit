package account

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"
)

const TransactionVersion = 9

// Transaction is both the signing and execution envelope. Version is fixed by
// the codec. Payload is one of three closed types, never a business operation.
type Transaction struct {
	Kind      uint8
	Shard     *uint64 `json:",omitempty"`
	Nonce     uint64
	Fee       asset.Amount
	Payload   execution.Payload
	PublicKey []byte
	Signature []byte `json:",omitempty"`
}
type TransferPayload = execution.TransferPayload
type DeployPayload = execution.DeployPayload
type CallPayload = execution.CallPayload

type envelope Transaction
type wire struct {
	Version uint8
	envelope
}

func (t Transaction) MarshalJSON() ([]byte, error) {
	return json.Marshal(wire{TransactionVersion, envelope(t)})
}
func (t *Transaction) UnmarshalJSON(data []byte) error {
	v, err := decodeBody(data)
	if err != nil {
		return err
	}
	if v.nativeAddress() {
		if _, err := v.decodeNative(); err != nil {
			return err
		}
	}
	*t = v
	return nil
}

// Decode the header once and decode only the selected payload.
func decodeBody(data []byte) (Transaction, error) {
	var w struct {
		Version, Kind        uint8
		Shard                *uint64
		Nonce                uint64
		Fee                  asset.Amount
		Payload              json.RawMessage
		PublicKey, Signature []byte
	}
	if err := jsoncodec.Strict(data, &w); err != nil {
		return Transaction{}, err
	}
	if w.Version != TransactionVersion || len(w.Payload) == 0 || bytes.Equal(w.Payload, []byte("null")) {
		return Transaction{}, fmt.Errorf("invalid account envelope version or payload")
	}
	v := Transaction{Kind: w.Kind, Shard: w.Shard, Nonce: w.Nonce, Fee: w.Fee, PublicKey: w.PublicKey, Signature: w.Signature}
	if err := v.selectPayload(); err != nil {
		return Transaction{}, err
	}
	if err := jsoncodec.Strict(w.Payload, v.Payload); err != nil {
		return Transaction{}, err
	}
	return v, nil
}

func (v *Transaction) selectPayload() error {
	switch v.Kind {
	case KindTransfer:
		v.Payload = new(TransferPayload)
	case KindDeploy:
		v.Payload = new(DeployPayload)
	case KindCall:
		v.Payload = new(CallPayload)
	default:
		return fmt.Errorf("unknown transaction kind %d", v.Kind)
	}

	return nil
}

// binaryTransaction keeps the discriminated payload as a bounded CBOR
// byte string. Only the type selected by Kind is decoded.
type binaryTransaction struct {
	Version, Kind        uint8
	Shard                *uint64 `cbor:",omitempty"`
	Nonce                uint64
	Fee                  asset.Amount
	Payload              []byte
	PublicKey, Signature []byte
}

func (t Transaction) MarshalCBOR() ([]byte, error) {
	payload, err := wirecodec.Marshal(t.Payload)
	if err != nil {
		return nil, err
	}
	return wirecodec.Marshal(binaryTransaction{TransactionVersion, t.Kind, t.Shard, t.Nonce, t.Fee, payload, t.PublicKey, t.Signature})
}

func decodeBinaryBody(data []byte) (Transaction, error) {
	var w binaryTransaction
	if err := wirecodec.Unmarshal(data, &w); err != nil {
		return Transaction{}, err
	}
	if w.Version != TransactionVersion {
		return Transaction{}, fmt.Errorf("unsupported account version %d", w.Version)
	}
	v := Transaction{Kind: w.Kind, Shard: w.Shard, Nonce: w.Nonce, Fee: w.Fee, PublicKey: w.PublicKey, Signature: w.Signature}
	if err := v.selectPayload(); err != nil {
		return Transaction{}, err
	}
	if err := wirecodec.Unmarshal(w.Payload, v.Payload); err != nil {
		return Transaction{}, err
	}
	return v, nil
}
func (t *Transaction) UnmarshalCBOR(data []byte) error { return t.UnmarshalCanonicalCBOR(data) }

// Both the outer record and its typed payload are canonicalized in decodeBinaryBody.
func (t *Transaction) UnmarshalCanonicalCBOR(data []byte) error {
	v, err := decodeBinaryBody(data)
	if err != nil {
		return err
	}
	if v.nativeAddress() {
		if _, err = v.decodeNative(); err != nil {
			return err
		}
	}
	*t = v
	return nil
}

func (t Transaction) metadata() execution.Metadata {
	return execution.Metadata{Shard: t.Shard, Nonce: t.Nonce, Fee: t.Fee, PublicKey: t.PublicKey, Signature: t.Signature}
}
func (t Transaction) nativeAddress() bool {
	p, ok := t.Payload.(*CallPayload)
	return ok && p != nil && t.Kind == KindCall && system.IsSystemAddress(p.Contract)
}
func (t Transaction) decodeNative() (system.Invocation, error) {
	p, ok := t.Payload.(*CallPayload)
	if !ok || p == nil {
		return system.Invocation{}, fmt.Errorf("expected call")
	}
	return system.Decode(t.metadata(), *p)
}
func (t Transaction) Native() (system.Invocation, bool) {
	if !t.nativeAddress() {
		return system.Invocation{}, false
	}
	v, err := t.decodeNative()
	return v, err == nil
}

func (t Transaction) isContract() bool {
	return t.Kind == KindDeploy || t.Kind == KindCall && !t.nativeAddress()
}
func (t Transaction) Gas() uint64 {
	switch p := t.Payload.(type) {
	case *DeployPayload:
		return p.GasLimit
	case *CallPayload:
		return p.GasLimit
	}
	return 0
}
func (t Transaction) code() []byte {
	if p, ok := t.Payload.(*DeployPayload); ok {
		return p.Code
	}
	return nil
}
func (t Transaction) input() []byte {
	if p, ok := t.Payload.(*CallPayload); ok {
		return p.Input
	}
	return nil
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
	p := &transaction{value: t, cost: t.Fee}
	if err := p.validateShape(); err != nil {
		return nil, err
	}
	return p, nil
}
func (prepared *transaction) validateShape() error {
	t := prepared.value
	switch p := t.Payload.(type) {
	case *TransferPayload:
		if t.Kind != KindTransfer || p == nil || p.Amount.IsZero() {
			return fmt.Errorf("invalid account transfer")
		}

		var err error
		prepared.cost, err = p.Amount.Add(t.Fee)
		return err
	case *DeployPayload:
		if t.Kind != KindDeploy || p == nil || len(p.Code) == 0 {
			return fmt.Errorf("invalid deploy transaction")
		}
	case *CallPayload:
		if t.Kind != KindCall || p == nil || len(p.Input) == 0 || p.Contract == (asset.Address{}) {
			return fmt.Errorf("invalid call transaction")
		}
		if t.nativeAddress() {
			v, err := t.decodeNative()
			if err != nil {
				return err
			}
			if err := v.Validate(); err != nil {
				return err
			}
			prepared.native = &v
			prepared.cost, err = v.Cost()
			return err
		}
	default:
		return fmt.Errorf("invalid transaction payload")
	}
	if t.Gas() == 0 || t.Fee.IsZero() {
		return fmt.Errorf("contract transactions need gas and fee")
	}
	return nil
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
func (t Transaction) clone() Transaction {
	if t.Shard != nil {
		t.Shard = ShardID(*t.Shard)
	}
	t.PublicKey = bytes.Clone(t.PublicKey)
	t.Signature = bytes.Clone(t.Signature)
	switch p := t.Payload.(type) {
	case *TransferPayload:
		q := *p

		t.Payload = &q
	case *DeployPayload:
		q := *p
		q.Code = bytes.Clone(q.Code)
		t.Payload = &q
	case *CallPayload:
		q := *p
		q.Input = bytes.Clone(q.Input)
		t.Payload = &q
	}
	return t
}
func NewCall(shard *uint64, nonce uint64, fee asset.Amount, p CallPayload) (Transaction, error) {
	t := Transaction{Kind: KindCall, Shard: shard, Nonce: nonce, Fee: fee, Payload: &p}
	if t.nativeAddress() {
		if _, err := t.decodeNative(); err != nil {
			return Transaction{}, err
		}
	}
	return t, nil
}
