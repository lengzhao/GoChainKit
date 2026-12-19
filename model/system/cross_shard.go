package system

import (
	"bytes"
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
)

type TransferArgs struct {
	DstShard uint64
	To       asset.Address
	Amount   asset.Amount
}

const (
	Receive      = "Receive"
	ReceiveStake = "ReceiveStake"
	ApplyMembers = "ApplyMembers"
)

func (c SystemContract) Message(method string, args []byte) shard.Call {
	return shard.Call{From: c.Address(), Contract: c.Address(), Input: append([]byte(method+"\x00"), args...)}
}

// Only the corresponding source contract may invoke a native receiver.
// These methods are intentionally absent from the signed Call registry.
func Receiver(m shard.Envelope) (string, []byte, error) {
	call, err := shard.DecodeCall(m.Payload)
	if err != nil {
		return "", nil, err
	}
	return ReceiverCall(m, call)
}

// ReceiverCall checks the native receiver using an already decoded call.
func ReceiverCall(m shard.Envelope, call shard.Call) (string, []byte, error) {
	name, args, ok := bytes.Cut(call.Input, []byte{0})
	if !ok || call.Gas != 0 || call.From != call.Contract || m.Seq != 0 {
		return "", nil, fmt.Errorf("invalid native origin")
	}
	switch string(name) {
	case Receive:
		if call.Contract != CrossShard.Address() {
			return "", nil, fmt.Errorf("invalid transfer sender")
		}
	case ReceiveStake, ApplyMembers:
		if string(name) == ApplyMembers && m.Origin != m.Dst>>1 {
			return "", nil, fmt.Errorf("member change requires parent")
		}
		if call.Contract != Election.Address() {
			return "", nil, fmt.Errorf("invalid election sender")
		}
	default:
		return "", nil, fmt.Errorf("unknown receiver")
	}
	return string(name), args, nil
}

func (c SystemContract) send(s *execution.Sender, dst uint64, method string, args []byte) ([]byte, error) {
	id, err := s.Send(c.Address(), dst, c.Address(), 0, c.Message(method, args).Input)
	if err != nil {
		return nil, err
	}
	return id[:], nil
}

func (e *Engine) transfer(ctx context.Context, c *execution.Context, t Invocation) (r execution.Result, err error) {
	reject := func(d core.TransactionDisposition, cause error) (execution.Result, error) {
		return execution.Result{}, &core.TransactionError{TransactionID: c.TxID(), Disposition: d, Cause: cause}
	}
	if err = t.CheckFee(c.Rule); err != nil {
		return reject(core.TransactionRejected, err)
	}
	from := c.Caller()
	balance, nonce, err := execution.Read(ctx, c, from)
	if err != nil {
		return r, err
	}
	if t.Nonce <= nonce {
		return reject(core.TransactionRejected, fmt.Errorf("nonce already consumed"))
	}
	if t.Nonce != nonce+1 {
		return reject(core.TransactionDeferred, fmt.Errorf("nonce predecessor missing"))
	}
	cost, err := t.Cost()
	if err != nil {
		return reject(core.TransactionRejected, err)
	}
	left, err := balance.Sub(cost)
	if err != nil {
		return reject(core.TransactionDeferred, fmt.Errorf("insufficient balance"))
	}
	dst := *t.Destination()
	args := shard.Transfer{From: from, To: t.Target(), Amount: t.Amount()}
	m, err := CrossShard.send(c.Outbound, dst, Receive, args.Encode())
	if err == execution.ErrQuota {
		return reject(core.TransactionDeferred, err)
	}
	if err != nil {
		return reject(core.TransactionRejected, err)
	}

	r.Receipt.Output = m
	r.Fee, r.Out = t.Fee, t.Amount()
	return r, c.Set(ctx, execution.Key(from), execution.EncodeAccount(left, t.Nonce))
}

func (e *Engine) Deliver(ctx context.Context, st execution.Store, b *shard.Block, m shard.Envelope, call shard.Call) (asset.Amount, []byte, error) {
	var zero asset.Amount
	method, args, err := ReceiverCall(m, call)
	if err != nil {
		return zero, nil, err
	}
	switch method {
	case ReceiveStake:
		return e.creditStake(ctx, st, b, m, args)
	case ApplyMembers:
		return zero, nil, e.applyMembers(ctx, st, b, m, args)
	case Receive:
		p, err := shard.DecodeTransfer(args)
		if err != nil {
			return zero, nil, err
		}
		balance, nonce, err := execution.Read(ctx, st, p.To)
		if err != nil {
			return zero, nil, err
		}
		balance, err = balance.Add(p.Amount)
		if err != nil {
			return zero, nil, err
		}
		return p.Amount, nil, st.Set(ctx, execution.Key(p.To), execution.EncodeAccount(balance, nonce))
	}
	return zero, nil, fmt.Errorf("unsupported receiver")
}
