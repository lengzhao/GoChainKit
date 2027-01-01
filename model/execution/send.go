package execution

import (
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// Sender stages calls in transaction order. Only a successful execution
// commits reservations and publishes the envelopes in its receipt.
type Sender struct {
	Block         *shard.Block
	Tx            core.Transaction
	ParentMessage *[32]byte
	Quota         *shard.Quota
	UsedGas       map[uint64]uint64
	Limit         uint64
	pending       map[uint64]uint64
	count         map[uint64]uint64
	Messages      []shard.Envelope
}

func (s *Sender) Send(from asset.Address, dst uint64, contract asset.Address, gas uint64, input []byte) ([32]byte, error) {
	var zero [32]byte
	if s == nil || s.Block == nil || s.Block.Layout == nil || (s.Tx == nil) == (s.ParentMessage == nil) {
		return zero, fmt.Errorf("send requires a sharded block and one origin")
	}
	if len(s.Messages) >= shard.MaxCallsPerTransaction {
		return zero, fmt.Errorf("message limit exceeded")
	}
	var origin [32]byte
	if s.ParentMessage != nil {
		origin = *s.ParentMessage
	} else {
		if len(s.Tx.ID()) != 32 {
			return zero, fmt.Errorf("invalid send transaction ID")
		}
		origin = [32]byte([]byte(s.Tx.ID()))
	}
	call := shard.Call{From: from, Contract: contract, Gas: gas, Input: input}
	m, err := s.Block.Layout.Route(s.Block.Slot, origin, dst, call.Encode())
	if err != nil {
		return zero, err
	}
	if m.NextHop != dst {
		return zero, fmt.Errorf("shard %d is not a neighbor of shard %d", dst, m.Origin)
	}
	if s.Quota == nil || s.Quota.Available(dst) <= s.count[dst] {
		return zero, ErrQuota
	}
	if gas > s.Limit || s.UsedGas[dst] > s.Limit-gas || s.pending[dst] > s.Limit-gas-s.UsedGas[dst] {
		return zero, fmt.Errorf("cross-chain gas budget toward shard %d used up in this block", dst)
	}
	if s.count == nil {
		s.count = map[uint64]uint64{}
		s.pending = map[uint64]uint64{}
	}
	s.count[dst]++
	s.pending[dst] += gas

	m.Seq = uint32(len(s.Messages))
	s.Messages = append(s.Messages, m)
	return m.ID(), nil
}

var ErrQuota = fmt.Errorf("pair quota of this slot used up")

// Commit runs once after a successful transaction or inbound call, in block execution order.
func (s *Sender) Commit() error {
	for dst, n := range s.count {
		if n > s.Quota.Available(dst) {
			return ErrQuota
		}
	}
	for _, m := range s.Messages {
		if err := s.Quota.Reserve(m.Dst); err != nil {
			return err
		}
	}
	for dst, gas := range s.pending {
		if gas > 0 {
			s.UsedGas[dst] += gas
		}
	}
	return nil
}
