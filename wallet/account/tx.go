package accountwallet

import (
	"errors"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/model/account"
)

const (
	KindTransfer = iota + 1
	KindXTransfer
	KindPublish
	KindCall
)

// Tx is a wallet intent. Only the canonical account.Transaction is signed and submitted.
type Tx struct {
	Kind                         int
	Allowance                    asset.Amount
	Shard, DstShard              *uint64
	Nonce, Amount, Fee, GasLimit uint64
	To                           asset.Address
	Method                       string
	Args, PublicKey, Signature   []byte
}

// operation is selected by kind. Only contract operations provide
// contractReview. Payment confirmation uses the transfer path exclusively.
type operation interface {
	call(Tx) (account.Call, asset.Amount, error)
	check(Signed, Tx, Receipt) error
}

type contractReview interface {
	review(Tx, *Contract, string) (string, error)
}

func (t Tx) operation() operation {
	switch t.Kind {
	case KindTransfer:
		return transferOp{}
	case KindXTransfer:
		return transferOp{cross: true}
	case KindPublish:
		return publishOp{}
	case KindCall:
		return writeOp{}
	default:
		return nil
	}
}

// IsTransfer reports whether the operation can use payment confirmation.
func (t Tx) IsTransfer() bool {
	_, ok := t.operation().(transferOp)
	return ok
}

func (t Tx) Transaction() (account.Transaction, error) {
	op := t.operation()
	if op == nil {
		return account.Transaction{}, errors.New("invalid kind")
	}
	call, allowance, err := op.call(t)
	if err != nil {
		return account.Transaction{}, err
	}
	v, err := account.NewCall(t.Shard, t.Nonce, asset.Units(t.Fee), call)
	if err != nil {
		return account.Transaction{}, err
	}
	v.Allowance = allowance
	v.PublicKey = t.PublicKey
	v.Signature = t.Signature
	return v, nil
}

type contractOp struct{}

func (contractOp) check(_ Signed, _ Tx, r Receipt) error {
	if r.Contract == nil || r.Transfer {
		return errReceiptKind
	}
	return nil
}

func contractCall(t Tx) (account.Call, asset.Amount, error) {
	if t.DstShard != nil || t.Amount != 0 || t.GasLimit == 0 {
		return account.Call{}, asset.Amount{}, errors.New("invalid contract call")
	}
	return account.Call{Contract: t.To, Method: t.Method, Args: t.Args, GasLimit: t.GasLimit}, t.Allowance, nil
}

func (t Tx) SigningPayload() ([]byte, error) {
	v, e := t.Transaction()
	if e != nil {
		return nil, e
	}
	return v.SigningPayload()
}

func fromWire(v account.Transaction) (Tx, error) {
	fee, ok := v.MaxFee.Uint64()
	if !ok || (!v.Allowance.IsZero() && (v.IsTransfer() || v.IsPublish())) {
		return Tx{}, errors.New("unsupported fee or allowance")
	}
	t := Tx{Allowance: v.Allowance, Shard: v.Shard, Nonce: v.Nonce, Fee: fee, PublicKey: v.PublicKey, Signature: v.Signature, Kind: KindCall, To: v.Contract, Method: v.Method, Args: v.Args, GasLimit: v.GasLimit}
	if v.IsPublish() {
		t.Kind = KindPublish
	}
	if v.IsTransfer() || v.CrossTransfer() {
		return decodeTransfer(v, t)
	}
	return t, nil
}
