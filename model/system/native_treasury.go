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

// rewardVault adds x to c's vault without minting shares: every holder,
// pending withdrawals included, gains in proportion.
func (e *Engine) RewardVault(ctx context.Context, st store, c assetcap.Address, x assetcap.Amount) error {
	v, err := readVault(ctx, st, c)
	if err != nil {
		return err
	}
	if v.Total.IsZero() {
		return fmt.Errorf("vault %x has no shares to reward", c[:8])
	}
	if v.Balance, err = v.Balance.Add(x); err != nil {
		return fmt.Errorf("vault balance overflow")
	}
	if err := addVaultTotal(ctx, st, x, assetcap.Amount{}); err != nil {
		return err
	}
	if err := addFlow(ctx, st, x, assetcap.Amount{}); err != nil {
		return err
	}
	if err := st.Set(ctx, vaultKey(c), v.encode()); err != nil {
		return err
	}
	return e.updateRanking(ctx, st, c)
}
