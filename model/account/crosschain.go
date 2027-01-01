package account

import (
	"context"
	"errors"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	capcontract "github.com/lengzhao/GoChainKit/cap/contract"
	"github.com/lengzhao/GoChainKit/cap/model"
	query "github.com/lengzhao/GoChainKit/cap/query/account"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	capstate "github.com/lengzhao/GoChainKit/cap/state"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/system"
)

// Adjacent contract calls (docs/sharding/contracts.md)
//
//   - Send: a contract call on a sharded block may queue calls with the
//     crosschain library (contract/crosschain). Each becomes a call
//     envelope to a live neighbor, addressed to a VM contract
//     on that shard, numbered Seq 0, 1, ... within each transaction or inbound call. The
//     envelopes ride in the receipt (Receipt.Messages) and the block commits
//     them in ReceiptsRoot. A failed invocation sends
//     nothing.
//   - Budget: the source admits a message only within the block's budget
//     toward its target: the per-pair message quota shared with transfers and
//     GasSchedule.CrossGas of total call gas. A send beyond it fails the
//     sending transaction, so no message is ever truncated at the target.
//     Targets reject a source block whose list exceeds either limit.
//   - Execution: the target consumes every inbound message of a block before
//     its own transactions, placeholder blocks included, in list order. A call runs
//     on the contract at Call.Contract with Gas as its budget, caller
//     capcontract.CrossChainCaller(origin) and no fee; the source paid for it.
//     A failure (revert, out of gas, missing contract, no runtime) rolls back
//     that call only and does not block later messages. Delivered calls can send to a direct neighbor
//     using their remaining gas and the shared block quota.
//   - Result: every consumed call leaves MessageResult under its message ID, so
//     a message is consumed once on a branch (a second consumption makes the
//     block invalid) and wallets query it by ID. Results are state: a rolled
//     back branch takes them with it and replay recreates them. There is no
//     callback or receipt transaction.

// CallStatus values of MessageResult.
const (
	CallSuccess  = "success"
	CallFailed   = "failed"
	CallOutOfGas = "outOfGas"
)

// MessageResult is the minimal result a shard keeps for a consumed call.
type MessageResult = query.MessageResult

// ReadMessageResult implements query.MessageReader.
func (e *Engine) ReadMessageResult(ctx context.Context, s core.StateReader, id [shardcap.HashSize]byte) (MessageResult, bool, error) {
	return ReadMessageResult(ctx, s, id)
}

var _ query.MessageReader = (*Engine)(nil)

func ReadMessageResult(ctx context.Context, s core.StateReader, id [32]byte) (MessageResult, bool, error) {
	return execution.ReadMessageResult(ctx, s, id)
}

// blockCross is the cross-chain state of one block execution.
type blockCross struct {
	e       *Engine
	b       *shardcap.Block
	quota   *shardcap.Quota
	gas     map[uint64]uint64 // call gas admitted toward each target
	limit   uint64            // GasSchedule.CrossGas
	derived []core.Receipt
}

func (e *Engine) crossGas() uint64 {
	if e.contracts != nil {
		return e.contracts.gas.CrossGas
	}
	return DefaultGasSchedule.CrossGas
}

// xchain is the CrossChain context of one top-level contract call.
type xchain struct {
	bc      *blockCross
	source  core.ID
	inbound *shardcap.Envelope // set for delivered calls
	sender  *execution.Sender
}

var _ capcontract.CrossChain = (*xchain)(nil)

func (x *xchain) Shard() uint64 { return x.bc.b.Layout.Shard }

func (x *xchain) Neighbor(target uint64) bool {
	return x.bc.b.Layout.LiveNeighbor(x.bc.b.Slot, target)
}

func (x *xchain) SourceContract() core.ID { return x.source }
func (x *xchain) Inbound() (uint64, [32]byte, bool) {
	if x.inbound == nil {
		return 0, [32]byte{}, false
	}
	return x.inbound.Origin, x.inbound.ID(), true
}

func (x *xchain) Send(contract, destination core.ID, target, gas uint64, input []byte) ([32]byte, error) {
	var zero [32]byte
	if x.sender == nil {
		return zero, fmt.Errorf("sending is disabled in this context")
	}
	if destination == "" {
		destination = contract
	}
	to, err := ContractAddress(destination)
	if err != nil {
		return zero, err
	}
	if gas == 0 || system.Reserved(to) {
		return zero, fmt.Errorf("invalid VM target or budget")
	}
	address, err := ContractAddress(contract)
	if err != nil {
		return zero, err
	}
	if system.IsSystemAddress(address) {
		return zero, fmt.Errorf("native contracts require a local transaction")
	}
	return x.sender.Send(address, target, to, gas, input)
}

// host is the contract host of one top-level call: the block's journal and
// context, its events and, on sharded blocks, the cross-chain context.
type host struct {
	contracts         *contracts
	stack             []assetcap.Address
	fault             error
	failed, exhausted bool
	collected         assetcap.Amount
	out, burn         assetcap.Amount
	state             capstate.Journal
	invocation        *execution.Context
	x                 *xchain
}

func (h *host) State() capstate.Journal         { return h.state }
func (h *host) Context() model.ExecutionContext { return h.invocation.Env }
func (h *host) Emit(ctx context.Context, e capcontract.Event) error {
	return h.invocation.Emit(ctx, e)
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
	for _, msg := range b.Inputs {
		m, c := msg.Unpack()
		if m.Dst != e.shard.ID {
			return assetcap.Amount{}, fmt.Errorf("inbound message %d/%x is not for shard %d", m.Origin, m.OriginTx[:4], e.shard.ID)
		}
		if gas[m.Origin] += c.Gas; gas[m.Origin] < c.Gas || gas[m.Origin] > bc.limit {
			return total, fmt.Errorf("calls from shard %d exceed the cross-chain gas budget %d", m.Origin, bc.limit)
		}
		id := msg.ID()
		if _, found, err := st.Get(ctx, execution.MessageKey(id)); err != nil {
			return total, err
		} else if found {
			return total, fmt.Errorf("message %x already consumed", id[:8])
		}
		r := MessageResult{Status: CallFailed}
		if system.IsSystemAddress(c.Contract) {
			amount, output, err := e.native.Deliver(ctx, st, b, m, c)
			r.Output = output
			if err != nil {
				return total, err
			}
			if total, err = total.Add(amount); err != nil {
				return total, err
			}
			r.Status = CallSuccess
		} else if c.Gas == 0 || system.IsSystemAddress(c.From) {
			return total, fmt.Errorf("invalid VM call source or budget")
		} else if e.contracts != nil && e.contracts.runtime != nil && j != nil {
			sender := &execution.Sender{Block: b, ParentMessage: &id, Quota: bc.quota, UsedGas: bc.gas, Limit: bc.limit}
			h := &host{
				contracts: e.contracts, state: j,
				invocation: &execution.Context{Store: j, Env: env, Contract: c.Contract, Block: b, GasLimit: c.Gas},
				x:          &xchain{bc: bc, source: ContractID(c.From), inbound: &m, sender: sender},
			}
			receipt, err := h.execute(ctx, c.Input, nil)
			if err != nil {
				return total, err
			}
			r.GasUsed = receipt.GasUsed
			switch receipt.Status {
			case StatusSuccess:
				if len(sender.Messages) > 0 {
					record := Receipt{Status: StatusSuccess, GasUsed: receipt.GasUsed}
					if err := publishMessages(sender, &record); err != nil {
						return total, err
					}
					raw, err := wirecodec.Marshal(record)
					if err != nil {
						return total, err
					}
					bc.derived = append(bc.derived, core.Receipt{TransactionID: derivedKey(id), Data: raw})
				}
				r.Output = receipt.Output
				r.Status = CallSuccess
			case StatusOutOfGas:
				r.Status = CallOutOfGas
			}
		}
		data, err := execution.EncodeMessageResult(r)
		if err != nil {
			return total, err
		}
		if err = st.Set(ctx, execution.MessageKey(id), data); err != nil {
			return total, err
		}
	}
	return total, nil
}

// ReceiptMessages decodes every transaction kind in send order.
func ReceiptMessages(data []byte, platform [32]byte) ([]shardcap.Envelope, error) {
	r, err := DecodeReceipt(data)
	if err != nil {
		return nil, err
	}
	if len(r.Messages) > 0 && r.Status != StatusSuccess {
		return nil, errors.New("unsuccessful receipt contains outbound messages")
	}
	out := make([]shardcap.Envelope, 0, len(r.Messages))
	for _, raw := range r.Messages {
		m, err := shardcap.DecodeEnvelope(raw, platform, 0)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, nil
}

func hasCall(b *shardcap.Block) bool {
	if b == nil {
		return false
	}
	for _, msg := range b.Inputs {
		if !system.IsSystemAddress(msg.Target()) {
			return true
		}
	}
	return false
}

// IndexMessages derives source locations from canonical receipt order.
func (e *Engine) IndexMessages(block core.ID, receipts []core.Receipt) (map[[32]byte]query.MessageLocation, error) {
	var out map[[32]byte]query.MessageLocation
	if e.shard == nil {
		return nil, nil
	}
	for i, r := range receipts {
		msgs, err := ReceiptMessages(r.Data, [32]byte(e.shard.Platform))
		if err != nil {
			return nil, err
		}
		source := r.TransactionID
		derived := isDerivedKey(source)
		if derived {
			source = source[1:]
		}
		for j, m := range msgs {
			if m.Origin != e.shard.ID || core.ID(m.OriginTx[:]) != source || m.Seq != uint32(j) {
				return nil, fmt.Errorf("message identity mismatch in receipt %d", i)
			}
			if out == nil {
				out = make(map[[32]byte]query.MessageLocation)
			}
			out[m.ID()] = query.MessageLocation{Block: block, Index: uint64(i), Tx: source, Derived: derived, Seq: m.Seq, Origin: m.Origin}
		}
	}
	return out, nil
}

// A disjoint 33-byte key keeps a parent message out of the 32-byte transaction namespace.
func derivedKey(id [32]byte) core.ID { return "\x01" + core.ID(id[:]) }
func isDerivedKey(key core.ID) bool  { return len(key) == 33 && key[0] == 1 }

// IsBlockReceipt recognizes only successful, directly addressed derived VM outputs.
func (e *Engine) IsBlockReceipt(r core.Receipt) bool {
	if !isDerivedKey(r.TransactionID) || e.shard == nil || e.contracts == nil || e.contracts.runtime == nil {
		return false
	}
	ms, err := ReceiptMessages(r.Data, [32]byte(e.shard.Platform))
	if err != nil || len(ms) == 0 || len(ms) > shardcap.MaxCallsPerTransaction {
		return false
	}
	for i, m := range ms {
		c, err := shardcap.DecodeCall(m.Payload)
		if err != nil || c.Gas == 0 || system.Reserved(c.Contract) || system.Reserved(c.From) || m.Origin != e.shard.ID || derivedKey(m.OriginTx) != r.TransactionID || m.Seq != uint32(i) || m.NextHop != m.Dst {
			return false
		}
	}
	return true
}

func publishMessages(s *execution.Sender, r *Receipt) error {
	if s == nil || len(s.Messages) == 0 {
		return nil
	}
	if err := s.Commit(); err != nil {
		return err
	}
	for _, m := range s.Messages {
		raw, err := s.Block.Output.Append(s.Block.Layout, s.Block.Slot, m)
		if err != nil {
			return err
		}
		r.Messages = append(r.Messages, raw)
	}
	return nil
}
