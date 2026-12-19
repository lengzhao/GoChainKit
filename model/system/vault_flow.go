package system

import (
	"context"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
)

// ElectionFlow is a shard's cumulative currency created by block rewards and
// removed by penalties since genesis.
type ElectionFlow struct {
	Rewarded assetcap.Amount `json:"rewarded"`
	Slashed  assetcap.Amount `json:"slashed"`
}

func addFlow(ctx context.Context, st store, rewarded, slashed assetcap.Amount) error {
	f, err := readFlow(ctx, st)
	if err != nil {
		return err
	}
	if f.Rewarded, err = f.Rewarded.Add(rewarded); err != nil {
		return fmt.Errorf("reward total: %w", err)
	}
	if f.Slashed, err = f.Slashed.Add(slashed); err != nil {
		return fmt.Errorf("penalty total: %w", err)
	}
	return st.Set(ctx, flowKey, f.Slashed.Append(f.Rewarded.Bytes()))
}
func readFlow(ctx context.Context, st getter) (ElectionFlow, error) {
	v, ok, err := st.Get(ctx, flowKey)
	if err != nil || !ok {
		return ElectionFlow{}, err
	}
	const n = assetcap.AmountSize
	if len(v) != 2*n {
		return ElectionFlow{}, fmt.Errorf("corrupt election flow")
	}
	r, _ := assetcap.AmountFromBytes(v[:n])
	sl, _ := assetcap.AmountFromBytes(v[n:])
	return ElectionFlow{r, sl}, nil
}

// RewardVault adds x to c's vault without minting shares: every holder,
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
	if err := writeVaultFlow(ctx, st, c, v, ElectionFlow{Rewarded: x}); err != nil {
		return err
	}
	return e.updateRanking(ctx, st, c)
}

// SlashVault takes floor(B·r) from c's vault, computed on the whole balance
// before the penalty, pending withdrawals included; no shares are burned.
func (e *Engine) SlashVault(ctx context.Context, st store, c assetcap.Address, r assetcap.Ratio) (assetcap.Amount, error) {
	v, err := readVault(ctx, st, c)
	if err != nil {
		return assetcap.Amount{}, err
	}
	if r.Den == 0 || r.Num > r.Den {
		return assetcap.Amount{}, fmt.Errorf("penalty ratio %d/%d outside [0, 1]", r.Num, r.Den)
	}
	cut, err := r.Apply(v.Balance)
	if err != nil {
		return assetcap.Amount{}, err
	}
	if v.Balance, err = v.Balance.Sub(cut); err != nil {
		return assetcap.Amount{}, err
	}
	if err := writeVaultFlow(ctx, st, c, v, ElectionFlow{Slashed: cut}); err != nil {
		return assetcap.Amount{}, err
	}
	return cut, e.updateRanking(ctx, st, c)
}

// Rewards and penalties change the share price, never the share count.
// Write the aggregate balance and supply counters before updating the ranking.
func writeVaultFlow(ctx context.Context, st store, c assetcap.Address, v Vault, delta ElectionFlow) error {
	if err := addVaultTotal(ctx, st, delta.Rewarded, delta.Slashed); err != nil {
		return err
	}
	if err := addFlow(ctx, st, delta.Rewarded, delta.Slashed); err != nil {
		return err
	}
	return st.Set(ctx, vaultKey(c), v.encode())
}
