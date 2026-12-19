package system

import (
	"context"
	"fmt"
	"slices"

	"github.com/lengzhao/GoChainKit/model/execution"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	shard "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

const (
	createFeeKey = "shard/governance/create-fee"
)

type SetCreateFeeArgs struct{ CreateFee asset.Amount }

// createFee reads the state of this branch, including earlier calls in the
// same block. The manifest only supplies the genesis value.
func (m *Management) createFee(ctx context.Context, g getter) (asset.Amount, error) {
	raw, ok, err := g.Get(ctx, createFeeKey)
	if err != nil || !ok {
		return m.CreateFee, err
	}
	return asset.AmountFromBytes(raw)
}

func (e *Engine) setCreateFee(ctx context.Context, st store, tx core.Transaction, t Invocation, rule FeeRule, b *shard.Block) ([]byte, asset.Amount, error) {
	reject := func(d core.TransactionDisposition, why string) ([]byte, asset.Amount, error) {
		return nil, asset.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf("%s", why)}
	}
	if b == nil {
		return reject(core.TransactionRejected, "governance requires root block context")
	}
	if err := t.CheckFee(rule); err != nil {
		return reject(core.TransactionRejected, err.Error())
	}
	balance, n, err := execution.Read(ctx, st, t.Sender())
	if err != nil {
		return nil, asset.Amount{}, err
	}
	if t.Nonce <= n {
		return reject(core.TransactionRejected, "nonce already consumed")
	}
	if t.Nonce != n+1 {
		return reject(core.TransactionDeferred, "nonce predecessor missing")
	}
	left, err := balance.Sub(t.Fee)
	if err != nil {
		return reject(core.TransactionDeferred, "insufficient balance")
	}
	if err = st.Set(ctx, execution.Key(t.Sender()), execution.EncodeAccount(left, t.Nonce)); err != nil {
		return nil, asset.Amount{}, err
	}
	if err = st.Set(ctx, createFeeKey, t.Amount().Bytes()); err != nil {
		return nil, asset.Amount{}, err
	}
	return t.Amount().Bytes(), t.Fee, nil
}

type ShardInfo struct{ ID, Parent, Activation uint64 }
type GovernanceParameters struct {
	CreateFee      asset.Amount
	PublicitySlots uint64
	Governor       asset.Address
	NativeVersion  uint8
}

// ReadSystem is the read-only native ABI at a specific ledger snapshot.
// Only GetShard accepts an ID. Genesis and runtime registrations share a view.
func (e *Engine) ReadSystem(ctx context.Context, s core.StateReader, address asset.Address, method string, id uint64) (any, error) {
	if e.shard == nil || !IsSystemAddress(address) || (method != "GetShard" && id != 0) {
		return nil, core.ErrNotFound
	}
	switch address {
	case Treasury.Address():
		if method == "GetSupply" {
			return ReadSupply(ctx, s)
		}
	case Election.Address():
		if method == "GetTopN" && e.ElectionEnabled() {
			rows, err := ReadRanking(ctx, s)
			return rows[:min(len(rows), int(e.election().Seats))], err
		}
		if method == "GetElection" && e.ElectionEnabled() {
			return e.Election(ctx, s)
		}
	case Governance.Address(), ShardManager.Address():
		m := e.shard.Management
		if e.shard.ID != RootShard || m == nil {
			return nil, core.ErrNotFound
		}
		g := view.New(s)
		if address == Governance.Address() {
			if method != "GetParameters" {
				return nil, core.ErrNotFound
			}
			fee, err := m.createFee(ctx, g)
			return GovernanceParameters{fee, m.PublicitySlots, m.Governor, 1}, err
		}
		if method == "GetCreateFee" {
			return m.createFee(ctx, g)
		}
		if method != "GetShard" && method != "ListShards" {
			return nil, core.ErrNotFound
		}
		topo, err := readTopology(ctx, g)
		if err != nil {
			return nil, err
		}
		for k, a := range m.Initial {
			topo[k] = a
		}
		if method == "GetShard" {
			a, ok := topo[id]
			if !ok {
				return nil, core.ErrNotFound
			}
			return ShardInfo{id, id >> 1, a}, nil
		}
		ids := make([]uint64, 0, len(topo))
		for k := range topo {
			ids = append(ids, k)
		}
		slices.Sort(ids)
		out := make([]ShardInfo, 0, len(ids))
		for _, k := range ids {
			out = append(out, ShardInfo{k, k >> 1, topo[k]})
		}
		return out, nil
	}
	return nil, core.ErrNotFound
}
