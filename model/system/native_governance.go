package system

import (
	"context"
	"errors"
	"fmt"
	"slices"

	asset "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/replication"
	shard "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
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

func (e *Engine) setCreateFee(ctx context.Context, st store, tx core.Transaction, t Invocation, b *shard.Block) ([]byte, error) {
	reject := func(d core.TransactionDisposition, why string) ([]byte, error) {
		return nil, &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf("%s", why)}
	}
	if b == nil {
		return reject(core.TransactionRejected, "governance requires root block context")
	}
	if err := st.Set(ctx, createFeeKey, t.Amount().Bytes()); err != nil {
		return nil, err
	}
	return t.Amount().Bytes(), nil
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
	value, _, err := e.ReadMethod(ctx, view.New(s), address, method, id, QueryBudget)
	return value, err
}

// ReadMethod is shared by the HTTP snapshot, signed calls and nested frames.
func (e *Engine) ReadMethod(ctx context.Context, source getter, address asset.Address, name string, id, limit uint64) (any, uint64, error) {
	owner := SystemContract(address[31])
	d, ok := methods[owner][name]
	if !ok || !IsSystemAddress(address) {
		return nil, 0, core.ErrNotFound
	}
	if !d.policy.Has(View) || d.policy.Has(Ledger) || id != 0 && !d.policy.Has(Indexed) {
		return nil, 0, core.ErrNotFound
	}
	meter := &readMeter{limit: limit}
	if err := meter.charge(d.gas); err != nil {
		return nil, limit, err
	}
	v, err := e.readSystem(ctx, e.frame(source, owner, meter), address, name, id)
	return v, meter.used, err
}
func IsReadGas(err error) bool { return errors.Is(err, errReadGas) }
func (e *Engine) readSystem(ctx context.Context, g readFrame, address asset.Address, method string, id uint64) (any, error) {
	if e.shard == nil || !IsSystemAddress(address) {
		return nil, core.ErrNotFound
	}
	switch address {
	case Treasury.Address():
		if method == "GetSupply" {
			return supplyFrom(ctx, g)
		}
	case Election.Address():
		if method == "GetTopN" && e.ElectionEnabled() {
			rows, err := readRanking(ctx, g)
			return rows[:min(len(rows), int(e.election().Seats))], err
		}
		if method == "GetElection" && e.ElectionEnabled() {
			return e.electionView(ctx, g)
		}
	case Governance.Address(), ShardManager.Address():
		m := e.shard.Management
		if e.shard.ID != RootShard || m == nil {
			return nil, core.ErrNotFound
		}

		if address == Governance.Address() {
			if method != "GetParameters" {
				return nil, core.ErrNotFound
			}
			fee, err := m.createFee(ctx, g)
			return GovernanceParameters{fee, m.PublicitySlots, m.Governor, 1}, err
		}
		if method == "GetCreateFee" {
			return g.fee(ctx)
		}
		if method != "GetShard" && method != "ListShards" {
			return nil, core.ErrNotFound
		}
		if err := g.meter.charge(uint64(len(m.Initial))); err != nil {
			return nil, err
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

var governanceMethods = map[string]definition{
	"GetParameters": define[noArgs](2, runRead, View),
	"SetCreateFee":  define[SetCreateFeeArgs](2, runGovernance, GovernorOnly),
}

func runGovernance(ctx context.Context, e *Engine, c *execution.Context, t Invocation, r execution.Result) (execution.Result, error) {
	var err error
	r.Receipt.Output, err = e.setCreateFee(ctx, c.Store, c.Tx, t, c.Block)
	return r, err
}

func runRead(ctx context.Context, e *Engine, c *execution.Context, t Invocation, r execution.Result) (execution.Result, error) {
	var id uint64
	if arg, ok := t.Args.(*uint64); ok {
		id = *arg
	}
	value, used, err := e.ReadMethod(ctx, c.Store, c.Contract, t.Method, id, c.GasLimit)
	r.Receipt.GasUsed = used
	if IsReadGas(err) {
		r.Receipt.Status = "outOfGas"
		r.Receipt.Contract = ""
		return r, nil
	}
	if replication.OnlyMissing(err) {
		r.Receipt.Status = "revert"
		r.Receipt.Contract = ""
		return r, nil
	}
	if err != nil {
		return r, err
	}
	r.Receipt.Output, err = wirecodec.Marshal(value)
	return r, err
}
