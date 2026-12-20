package system

import (
	"context"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
)

// Treasury's protocol-only hooks never appear in the callable method table.
// Only block processing can grant rewards or account for fees and issuance.
func SettleTreasury(ctx context.Context, state store, f Flow, fees, creationBurn assetcap.Amount) error {
	var err error
	if f.Burned, err = fees.Add(creationBurn); err != nil {
		return err
	}

	if f == (Flow{}) {
		return nil
	}
	data, ok, err := state.Get(ctx, supplyKey)
	if err != nil {
		return err
	}
	var s Supply
	if ok {
		if s, err = decodeSupply(data); err != nil {
			return err
		}
	}
	// Cumulative flows are checked: a long-lived shard whose total would
	// pass 2^128-1 fails the block instead of wrapping.
	if s.Out, err = s.Out.Add(f.Out); err != nil {
		return fmt.Errorf("shard outflow total: %w", err)
	}
	if s.In, err = s.In.Add(f.In); err != nil {
		return fmt.Errorf("shard inflow total: %w", err)
	}
	if s.Burned, err = s.Burned.Add(f.Burned); err != nil {
		return fmt.Errorf("shard burned total: %w", err)
	}
	return state.Set(ctx, supplyKey, s.Burned.Append(s.In.Append(s.Out.Bytes())))
}

var treasuryMethods = map[string]definition{
	"GetSupply": define[noArgs](1, runRead, View),
}

func supplyFrom(ctx context.Context, g getter) (Supply, error) {
	data, ok, err := g.Get(ctx, supplyKey)
	if err != nil || !ok {
		return Supply{}, err
	}
	return decodeSupply(data)
}
