package accountwallet

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
)

type transferOp struct{ cross bool }

func (op transferOp) call(t Tx) (account.Call, asset.Amount, error) {
	if op.cross != (t.DstShard != nil) {
		return account.Call{}, asset.Amount{}, errors.New("invalid destination")
	}
	if t.Method != "" || len(t.Args) != 0 || t.GasLimit != 0 || !t.Allowance.IsZero() {
		return account.Call{}, asset.Amount{}, errors.New("unexpected transfer fields")
	}
	amount := asset.Units(t.Amount)
	if !op.cross {
		return account.TransferCall(t.To, amount), asset.Amount{}, nil
	}
	if t.Shard != nil && *t.Shard == *t.DstShard {
		return account.Call{}, asset.Amount{}, errors.New("transfer to own shard")
	}
	// The system contract may debit exactly the amount confirmed by the payer.
	return system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: *t.DstShard, To: t.To, Amount: amount}), amount, nil
}

func decodeTransfer(v account.Transaction, t Tx) (Tx, error) {
	t.Method, t.Args, t.GasLimit = "", nil, 0
	var ok bool
	if v.IsTransfer() {
		a, err := v.LocalTransfer()
		if err != nil {
			return Tx{}, err
		}
		t.Kind = KindTransfer
		t.To = a.To
		t.Amount, ok = a.Amount.Uint64()
	} else {
		x, native := v.Native()
		a, cross := x.Args.(*system.TransferArgs)
		if !native || !cross {
			return Tx{}, errors.New("unsupported transfer")
		}
		if v.Allowance != a.Amount {
			return Tx{}, errors.New("cross-shard allowance must match transfer amount")
		}
		t.Allowance = asset.Amount{} // derived from Amount when re-encoding
		t.Kind = KindXTransfer
		t.To = a.To
		t.DstShard = &a.DstShard
		t.Amount, ok = a.Amount.Uint64()
	}
	if !ok {
		return Tx{}, errors.New("unsupported transfer")
	}
	return t, nil
}

func (op transferOp) check(s Signed, t Tx, r Receipt) error {
	if op.cross {
		if r.Transfer || (r.Contract != nil && r.Contract.Status != account.StatusSuccess) {
			return errReceiptKind
		}
		return checkOutbound(s, t, r.Outbound)
	}
	if r.Outbound != nil || (r.Contract != nil && r.Contract.Status != account.StatusSuccess) || (r.Contract == nil && !r.Transfer) {
		return errReceiptKind
	}
	return nil
}

// checkOutbound binds a cross-shard receipt's envelope to the transaction:
// origin shard and transaction, destination, sender, recipient and amount.
func checkOutbound(s Signed, t Tx, m *shardcap.Envelope) error {
	if m == nil {
		return errors.New("gochainkit: cross-shard transfer receipt without envelope")
	}
	id, err := hex.DecodeString(s.ID)
	if err != nil || len(id) != len(m.OriginTx) {
		return errors.New("gochainkit: malformed transaction ID")
	}
	name, raw, err := system.Receiver(*m)
	if err != nil || name != system.Receive {
		return errors.New("invalid receiver")
	}
	pay, err := shardcap.DecodeTransfer(raw)
	v, errTx := t.Transaction()
	if errTx != nil {
		return errTx
	}
	switch {
	case err != nil:
		return fmt.Errorf("gochainkit: cross-shard receipt payload: %w", err)
	case m.Seq != 0 || m.Origin != s.Shard || !bytes.Equal(m.OriginTx[:], id):
		return errors.New("gochainkit: cross-shard receipt is for another transaction")
	case t.DstShard == nil || m.Dst != *t.DstShard:
		return errors.New("gochainkit: cross-shard receipt has another destination")
	case pay.From != v.Sender() || pay.To != t.To || pay.Amount != asset.Units(t.Amount):
		return errors.New("gochainkit: cross-shard receipt does not match sender, recipient or amount")
	}
	return nil
}

// BuildTransfer quotes a local or cross-shard transfer. The caller assigns the nonce.
func (p *Platform) BuildTransfer(shard uint64, dst *uint64, recipient string, amount uint64) (Tx, error) {
	to, err := ParseAddress(recipient)
	if err != nil {
		return Tx{}, err
	}
	t := Tx{Kind: KindTransfer, Shard: account.ShardID(shard), To: to, Amount: amount}
	if dst != nil && *dst != shard {
		t.Kind, t.DstShard = KindXTransfer, account.ShardID(*dst)
	}
	if t.Fee, err = p.Quote(t); err != nil {
		return Tx{}, err
	}
	return t, nil
}
