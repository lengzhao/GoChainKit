package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"

	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/core"
)

// Adjacent contract calls (docs/sharding/2026-12-16-architecture.md §3)
//
//   - Send: a contract call on a sharded block may queue calls with the
//     crosschain library (contract/crosschain). Each becomes a KindCall
//     envelope to a live neighbor, addressed to the sending contract's own
//     code address there, numbered Seq 0, 1, ... within the transaction. The
//     envelopes ride in the receipt (Receipt.Messages) and the block commits
//     them in its out roots like transfers. A failed transaction sends
//     nothing.
//   - Budget: the source admits a message only within the block's budget
//     toward its target: the per-pair message quota shared with transfers and
//     GasSchedule.CrossGas of total call gas. A send beyond it fails the
//     sending transaction, so no message is ever truncated at the target.
//     Targets reject a source block whose list exceeds either limit.
//   - Execution: the target consumes every inbound message of a block before
//     its own transactions, empty blocks included, in list order. A call runs
//     on the contract at Call.Contract with Gas as its budget, caller
//     capcontract.CrossChainCaller(origin) and no fee; the source paid for it.
//     A failure (revert, out of gas, missing contract, no runtime) rolls back
//     that call only and does not block later messages. Delivered calls cannot
//     send further messages yet; such a send fails the call.
//   - Result: every consumed call leaves CallResult under its message ID, so
//     a message is consumed once on a branch (a second consumption makes the
//     block invalid) and wallets query it by ID. Results are state: a rolled
//     back branch takes them with it and replay recreates them. There is no
//     callback or receipt transaction.

// CallStatus values of CallResult.
const (
	CallSuccess  = "success"
	CallFailed   = "failed"
	CallOutOfGas = "outOfGas"
)

// CallResult is the minimal result a shard keeps for a consumed call.
type CallResult = query.CallResult

func callKey(id [shardcap.HashSize]byte) string { return "shard/call/" + string(id[:]) }

// ReadCallResult implements query.CallReader.
func (e *Engine) ReadCallResult(ctx context.Context, s core.StateReader, id [shardcap.HashSize]byte) (CallResult, bool, error) {
	return ReadCallResult(ctx, s, id)
}

var _ query.CallReader = (*Engine)(nil)

// ReadCallResult reads the result of message id on the shard whose state s is.
func ReadCallResult(ctx context.Context, s core.StateReader, id [shardcap.HashSize]byte) (CallResult, bool, error) {
	data, err := s.Get(ctx, []byte(callKey(id)))
	if errors.Is(err, core.ErrNotFound) {
		return CallResult{}, false, nil
	}
	if err != nil {
		return CallResult{}, false, err
	}
	var r CallResult
	if err := json.Unmarshal(data, &r); err != nil {
		return CallResult{}, false, fmt.Errorf("corrupt call result: %w", err)
	}
	return r, true, nil
}

// blockCross is the cross-chain state of one block execution.
type blockCross struct {
	e     *Engine
	b     *shardcap.Block
	quota *shardcap.Quota
	gas   map[uint64]uint64 // call gas admitted toward each target
	limit uint64            // GasSchedule.CrossGas
}

func (e *Engine) crossGas() uint64 {
	if e.contracts != nil {
		return e.contracts.gas.CrossGas
	}
	return DefaultGasSchedule.CrossGas
}

// queued is one Send of the running transaction.
type queued struct {
	target uint64
	call   shardcap.Call
}

// xchain is the CrossChain context of one top-level contract call.
type xchain struct {
	bc      *blockCross
	inbound *shardcap.Envelope // set for delivered calls
	sends   []queued
	gas     map[uint64]uint64 // pending call gas per target
	count   map[uint64]uint64 // pending messages per target
}

var _ capcontract.CrossChain = (*xchain)(nil)

func (x *xchain) Shard() uint64 { return x.bc.b.Layout.Shard }

func (x *xchain) Neighbor(target uint64) bool {
	probe := shardcap.Call{Gas: 1, Input: []byte{0}}.Encode()
	m, err := x.bc.b.Layout.Route(x.bc.b.Slot, shardcap.KindCall, [shardcap.HashSize]byte{}, target, probe)
	return err == nil && m.NextHop == m.Dst
}

func (x *xchain) Inbound() (uint64, [32]byte, bool) {
	if x.inbound == nil {
		return 0, [32]byte{}, false
	}
	return x.inbound.Origin, x.inbound.ID(), true
}

func (x *xchain) Send(contract core.ID, target, gas uint64, input []byte) error {
	if x.inbound != nil {
		return fmt.Errorf("delivered calls cannot send messages")
	}
	address, err := ContractAddress(contract)
	if err != nil {
		return err
	}
	if !x.Neighbor(target) {
		return fmt.Errorf("shard %d is not a live neighbor", target)
	}
	if x.bc.quota.Available(target) <= x.count[target] {
		return fmt.Errorf("message quota toward shard %d used up in this block", target)
	}
	used := x.bc.gas[target] + x.gas[target]
	if gas > x.bc.limit || used > x.bc.limit-gas {
		return fmt.Errorf("cross-chain gas budget toward shard %d used up in this block", target)
	}
	if len(x.sends) >= shardcap.MaxCallsPerTransaction {
		return fmt.Errorf("more than %d messages in one transaction", shardcap.MaxCallsPerTransaction)
	}
	if x.gas == nil {
		x.gas, x.count = map[uint64]uint64{}, map[uint64]uint64{}
	}
	x.gas[target] += gas
	x.count[target]++
	x.sends = append(x.sends, queued{target, shardcap.Call{Contract: address, Gas: gas, Input: input}})
	return nil
}

// commit admits the queued sends of a successful transaction tx and returns
// their encoded envelopes.
func (x *xchain) commit(tx core.Transaction) ([][]byte, error) {
	if len(x.sends) == 0 {
		return nil, nil
	}
	var id [shardcap.HashSize]byte
	if len(tx.ID()) != len(id) {
		return nil, fmt.Errorf("transaction ID must be %d bytes", len(id))
	}
	copy(id[:], tx.ID())
	out := make([][]byte, 0, len(x.sends))
	for i, q := range x.sends {
		m, err := x.bc.b.Layout.Route(x.bc.b.Slot, shardcap.KindCall, id, q.target, q.call.Encode())
		if err != nil {
			return nil, err
		}
		m.Seq = uint32(i)
		if err := x.bc.quota.Reserve(q.target); err != nil {
			return nil, err // checked in Send
		}
		x.bc.gas[q.target] += q.call.Gas
		out = append(out, m.Encode())
	}
	return out, nil
}

// host is the contract host of one top-level call: the block's journal and
// context, its events and, on sharded blocks, the cross-chain context.
type host struct {
	state  capstate.Journal
	env    model.ExecutionContext
	events []ReceiptEvent
	x      *xchain
}

func (h *host) State() capstate.Journal         { return h.state }
func (h *host) Context() model.ExecutionContext { return h.env }
func (h *host) Emit(ctx context.Context, e capcontract.Event) error {
	h.events = append(h.events, ReceiptEvent{Kind: e.Kind, Data: append([]byte(nil), e.Data...)})
	return ctx.Err()
}

// crossHost is a host with a cross-chain context.
type crossHost struct{ *host }

func (h crossHost) CrossChain() capcontract.CrossChain { return h.x }

func (h *host) contract() capcontract.Host {
	if h.x != nil {
		return crossHost{h}
	}
	return h
}

// consume applies the inbound messages of b before any transaction (D11):
// transfers add their amount to the recipient without touching a nonce or
// charging a fee; calls run as described above. It returns the total
// credited. j is the block journal when calls may run, else nil.
func (e *Engine) consume(ctx context.Context, st store, j capstate.Journal, env model.ExecutionContext, bc *blockCross) (assetcap.Amount, error) {
	if bc == nil {
		return assetcap.Amount{}, nil
	}
	b := bc.b
	var total assetcap.Amount
	gas := map[uint64]uint64{}
	for _, m := range b.Credits {
		if m.Dst != e.shard.ID {
			return assetcap.Amount{}, fmt.Errorf("inbound message %d/%x is not for shard %d", m.Origin, m.OriginTx[:4], e.shard.ID)
		}
		switch m.Kind {
		case shardcap.KindTransfer:
			amount, err := e.creditTransfer(ctx, st, m)
			if err != nil {
				return assetcap.Amount{}, err
			}
			if total, err = addAmount(total, amount); err != nil {
				return assetcap.Amount{}, fmt.Errorf("inbound credits overflow")
			}
		case shardcap.KindStake:
			amount, err := e.creditStake(ctx, st, b, m)
			if err != nil {
				return assetcap.Amount{}, err
			}
			if total, err = addAmount(total, amount); err != nil {
				return assetcap.Amount{}, fmt.Errorf("inbound credits overflow")
			}
		case shardcap.KindCandidate:
			amount, err := e.creditCandidate(ctx, st, b, m)
			if err != nil {
				return assetcap.Amount{}, err
			}
			if total, err = addAmount(total, amount); err != nil {
				return assetcap.Amount{}, fmt.Errorf("inbound credits overflow")
			}
		case shardcap.KindMembers:
			if err := e.applyMembers(ctx, st, b, m); err != nil {
				return assetcap.Amount{}, err
			}
		case shardcap.KindCall:
			c, err := shardcap.DecodeCall(m.Payload)
			if err != nil {
				return assetcap.Amount{}, err
			}
			if gas[m.Origin] += c.Gas; gas[m.Origin] < c.Gas || gas[m.Origin] > bc.limit {
				return assetcap.Amount{}, fmt.Errorf("calls from shard %d exceed the cross-chain gas budget %d", m.Origin, bc.limit)
			}
			if err := e.deliver(ctx, st, j, env, bc, m, c); err != nil {
				return assetcap.Amount{}, err
			}
		default:
			return assetcap.Amount{}, fmt.Errorf("inbound message kind %d unknown", m.Kind)
		}
	}
	return total, nil
}

// deliver runs one inbound call and records its result.
func (e *Engine) deliver(ctx context.Context, st store, j capstate.Journal, env model.ExecutionContext, bc *blockCross, m shardcap.Envelope, c shardcap.Call) error {
	id := m.ID()
	if _, found, err := st.Get(ctx, callKey(id)); err != nil {
		return err
	} else if found {
		return fmt.Errorf("message %x already consumed", id[:8])
	}
	r := CallResult{Status: CallFailed, Origin: m.Origin, Slot: bc.b.Slot}
	if e.contracts != nil && j != nil {
		h := &host{state: j, env: env, x: &xchain{bc: bc, inbound: &m}}
		res, err := e.contracts.runtime.Execute(ctx, capcontract.Request{Caller: capcontract.CrossChainCaller(m.Origin), Contract: ContractID(c.Contract), Input: c.Input, Budget: c.Gas}, h.contract())
		if err != nil {
			return err
		}
		if res.Used > c.Gas {
			return fmt.Errorf("contract runtime used %d gas over budget %d", res.Used, c.Gas)
		}
		r.GasUsed = res.Used
		switch res.Status {
		case capcontract.Success:
			r.Status = CallSuccess
		case capcontract.OutOfGas:
			r.Status, r.GasUsed = CallOutOfGas, c.Gas
		}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return st.Set(ctx, callKey(id), data)
}

// receiptMessages returns the envelopes a contract receipt sends.
func receiptMessages(data []byte) ([]shardcap.Envelope, error) {
	if len(data) == 0 || data[0] != '{' {
		return nil, nil
	}
	r, err := DecodeReceipt(data)
	if err != nil {
		return nil, err
	}
	if len(r.Messages) > 0 && r.Status != StatusSuccess {
		return nil, errors.New("unsuccessful receipt contains outbound messages")
	}
	out := make([]shardcap.Envelope, 0, len(r.Messages))
	for _, raw := range r.Messages {
		m, err := shardcap.DecodeEnvelope(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

// ReceiptMessages returns the cross-chain messages a receipt sends, in Seq
// order: the transfer envelope of a cross-shard transfer or the calls of a
// contract transaction.
func ReceiptMessages(data []byte) ([]shardcap.Envelope, error) {
	if m, ok, err := ReceiptEnvelope(data); ok || err != nil {
		return []shardcap.Envelope{m}, err
	}
	return receiptMessages(data)
}

func hasCall(b *shardcap.Block) bool {
	if b == nil {
		return false
	}
	for _, m := range b.Credits {
		if m.Kind == shardcap.KindCall {
			return true
		}
	}
	return false
}
