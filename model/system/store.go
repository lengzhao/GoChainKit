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
type scopedStore struct {
	backend store
	owner   SystemContract
}

func scope(st store, c SystemContract) store { return scopedStore{st, c} }

var errScope = errors.New("contract store access denied")

func (s scopedStore) allows(key string) bool {
	switch s.owner {
	case Treasury:
		return key == supplyKey
	case Asset:
		return strings.HasPrefix(key, "model/account/address/")
	case Election:
		return strings.HasPrefix(key, "shard/elect/")
	case ShardManager:
		return key == topologyKey || strings.HasPrefix(key, registryPrefix) || strings.HasPrefix(key, memberKeyIndex)
	case Governance:
		return key == createFeeKey
	}
	return false
}
func (s scopedStore) Get(ctx context.Context, k string) ([]byte, bool, error) {
	if !s.allows(k) {
		return nil, false, errScope
	}
	return s.backend.Get(ctx, k)
}
func (s scopedStore) Set(ctx context.Context, k string, v []byte) error {
	if !s.allows(k) {
		return errScope
	}
	return s.backend.Set(ctx, k, v)
}
func (s scopedStore) Delete(ctx context.Context, k string) error {
	if !s.allows(k) {
		return errScope
	}
	return s.backend.Delete(ctx, k)
}

// Read through Governance, including writes made earlier in this block.
func governanceFee(ctx context.Context, m *Management, g getter) (asset.Amount, error) {
	if s, ok := g.(scopedStore); ok {
		if s.owner != ShardManager {
			return asset.Amount{}, errScope
		}
		g = scope(s.backend, Governance)
	}
	return m.createFee(ctx, g)
}

// The redemption amount has already been removed from the vault.
func releaseVault(ctx context.Context, st store, to asset.Address, v asset.Amount) error {
	if s, ok := st.(scopedStore); ok {
		if s.owner != Election {
			return errScope
		}
		st = s.backend
	}
	return CreditBalance(ctx, st, to, v)
}

// readRoster exposes only the current and pending validator sets, never the
// backing store. Lifecycle hooks own writes to the consensus records.
func readRoster(ctx context.Context, st getter) (shard.Governed, error) {
	if s, ok := st.(scopedStore); ok {
		if s.owner != Election {
			return shard.Governed{}, errScope
		}
		st = s.backend
	}
	return shard.ReadGoverned(ctx, st.Get)
}

// Read frames carry no Set/Delete capability. Charge variable work before
// decoding a collection or expanding its rows.
type readFrame struct {
	source getter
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
	if !(scopedStore{owner: f.owner}).allows(key) {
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
func (f readFrame) roster(ctx context.Context) (shard.Governed, error) {
	if f.owner != Election {
		return shard.Governed{}, errScope
	}
	return shard.ReadGoverned(ctx, f.source.Get)
}
func (f readFrame) supply(ctx context.Context) (Supply, error) {
	if f.owner != Election {
		return Supply{}, errScope
	}
	f.owner = Treasury
	return supplyFrom(ctx, f)
}
func (f readFrame) fee(ctx context.Context, m *Management) (asset.Amount, error) {
	if f.owner != ShardManager && f.owner != Governance {
		return asset.Amount{}, errScope
	}
	f.owner = Governance
	return m.createFee(ctx, f)
}
