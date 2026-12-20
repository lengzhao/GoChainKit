package system

import (
	"context"
	"errors"
	"strings"

	"github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
)

// The scoped store only accepts keys owned by this contract. The raw
// backend stays private to the dispatcher and its typed capabilities.
var errScope = errors.New("contract store access denied")

// Bind the owner inside closures. Changing a copy of a frame cannot
// re-target its store. Only the dispatcher retains the backing store.
func owns(owner SystemContract, key string) bool {
	switch owner {
	case Treasury:
		return key == supplyKey
	case Asset:
		return strings.HasPrefix(key, "model/account/address/") && len(key) == len("model/account/address/")+32
	case Election:
		return strings.HasPrefix(key, "shard/elect/")
	case ShardManager:
		return key == topologyKey || strings.HasPrefix(key, registryPrefix) || strings.HasPrefix(key, memberKeyIndex)
	case Governance:
		return key == createFeeKey
	}
	return false
}

type getFunc func(context.Context, string) ([]byte, bool, error)

func (get getFunc) Get(ctx context.Context, k string) ([]byte, bool, error) { return get(ctx, k) }
func bindRead(st getter, owner SystemContract) getFunc {
	return func(ctx context.Context, k string) ([]byte, bool, error) {
		if !owns(owner, k) {
			return nil, false, errScope
		}
		return st.Get(ctx, k)
	}
}

type scopedStore struct {
	getFunc
	put    func(context.Context, string, []byte) error
	remove func(context.Context, string) error
	roster func(context.Context) (shard.Governed, error)
	fee    func(context.Context) (asset.Amount, error)
}

func (s scopedStore) Set(ctx context.Context, k string, b []byte) error { return s.put(ctx, k, b) }
func (s scopedStore) Delete(ctx context.Context, k string) error        { return s.remove(ctx, k) }
func (e *Engine) scope(st store, owner SystemContract) scopedStore {
	s := scopedStore{getFunc: bindRead(st, owner),
		put: func(ctx context.Context, k string, b []byte) error {
			if !owns(owner, k) {
				return errScope
			}
			return st.Set(ctx, k, b)
		},
		remove: func(ctx context.Context, k string) error {
			if !owns(owner, k) {
				return errScope
			}
			return st.Delete(ctx, k)
		}}
	if owner == Election {
		s.roster = consensusRoster(st)
	}
	if owner == ShardManager {
		s.fee = e.governanceFee(st)
	}
	return s
}

func consensusRoster(st getter) func(context.Context) (shard.Governed, error) {
	return func(ctx context.Context) (shard.Governed, error) { return shard.ReadGoverned(ctx, st.Get) }
}
func readRoster(ctx context.Context, st getter) (shard.Governed, error) {
	if s, ok := st.(scopedStore); ok && s.roster != nil {
		return s.roster(ctx)
	}
	return shard.Governed{}, errScope
}

// Fixed internal dependencies are priced in the caller's method tariff.
// Resolve them through their registered views against the same snapshot.
func (e *Engine) governanceFee(st getter) func(context.Context) (asset.Amount, error) {
	return func(ctx context.Context) (asset.Amount, error) {
		v, _, err := e.ReadMethod(ctx, st, Governance.Address(), "GetParameters", 0, QueryBudget)
		if err != nil {
			return asset.Amount{}, err
		}
		return v.(GovernanceParameters).CreateFee, nil
	}
}
func (e *Engine) frame(st getter, owner SystemContract, m *readMeter) readFrame {
	f := readFrame{source: bindRead(st, owner), owner: owner, meter: m}
	if owner == ShardManager {
		f.fee = e.governanceFee(st)
	}
	if owner == Election {
		f.roster = consensusRoster(st)
		f.supply = func(ctx context.Context) (Supply, error) {
			v, _, err := e.ReadMethod(ctx, st, Treasury.Address(), "GetSupply", 0, QueryBudget)
			if err != nil {
				return Supply{}, err
			}
			return v.(Supply), nil
		}
	}
	return f
}

// Read frames carry no Set/Delete capability. Charge variable work before
// decoding a collection or expanding its rows.
type readFrame struct {
	source getFunc
	roster func(context.Context) (shard.Governed, error)
	fee    func(context.Context) (asset.Amount, error)
	supply func(context.Context) (Supply, error)
	owner  SystemContract
	meter  *readMeter
}
type readMeter struct{ used, limit uint64 }

var errReadGas = errors.New("native read budget exhausted")

func (m *readMeter) charge(n uint64) error {
	if n > m.limit-m.used {
		m.used = m.limit
		return errReadGas
	}
	m.used += n
	return nil
}
func (f readFrame) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if !owns(f.owner, key) {
		return nil, false, errScope
	}
	data, ok, err := f.source.Get(ctx, key)
	if err != nil || !ok {
		return nil, ok, err
	}
	n := uint64(0)
	switch key {
	case topologyKey:
		n = uint64(len(data) / 16)
	case candidatesKey:
		n = uint64(len(data)/32) * 4
	case rankingKey:
		n = uint64((len(data) + 63) / 64)
	}
	if err = f.meter.charge(n); err != nil {
		return nil, false, err
	}
	return data, true, nil
}
