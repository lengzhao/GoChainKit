package system

import (
	"context"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
)

// Ticket is one withdrawal request: Shares leave the vote at once and can be
// redeemed from slot Unlock on, once.
type Ticket struct {
	Shares   assetcap.Shares `json:"shares"`
	Unlock   uint64          `json:"unlock"`
	Redeemed bool            `json:"redeemed,omitempty"`
}

// unbond moves q of owner's active shares in c's vault into the next ticket,
// redeemable from slot + lock.
func unbond(ctx context.Context, st store, c, owner assetcap.Address, q assetcap.Shares, slot uint64, cfg *ElectionConfig) (uint64, error) {
	held, err := readShares(ctx, st, holdingKey(c, owner))
	if err != nil {
		return 0, err
	}
	if held, err = held.Sub(q); err != nil {
		return 0, fmt.Errorf("unbonding %s shares above the %s held", q, held)
	}
	v, err := readVault(ctx, st, c)
	if err != nil {
		return 0, err
	}
	if c == owner {
		locked, err := bondLocked(ctx, st, c)
		if err != nil {
			return 0, err
		}
		if locked {
			bond, err := cfg.bondShares()
			if err != nil {
				return 0, err
			}
			if held.Cmp(bond) < 0 {
				return 0, fmt.Errorf("withdrawal must retain registration bond of %s shares", bond)
			}
		}
	}
	if v.Pending, err = v.Pending.Add(q); err != nil || v.Pending.Cmp(v.Total) > 0 {
		return 0, fmt.Errorf("corrupt vault: pending shares above total")
	}
	unlock := slot + cfg.TermSlots
	if unlock < slot {
		return 0, fmt.Errorf("unlock slot overflow")
	}
	n, err := readU64(ctx, st, ticketSeqKey(c, owner))
	if err != nil {
		return 0, err
	}
	n++
	if err := setU64(ctx, st, ticketSeqKey(c, owner), n); err != nil {
		return 0, err
	}
	if err := st.Set(ctx, ticketKey(c, owner, n), Ticket{Shares: q, Unlock: unlock}.encode()); err != nil {
		return 0, err
	}
	if err := setAmount(ctx, st, holdingKey(c, owner), held.Units()); err != nil {
		return 0, err
	}
	return n, st.Set(ctx, vaultKey(c), v.encode())
}

// Resignation only takes effect for the bond once neither the current
// nor the already elected next roster relies on the signer.
func bondLocked(ctx context.Context, st getter, c assetcap.Address) (bool, error) {
	candidate, ok, err := readCandidate(ctx, st, c)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, fmt.Errorf("missing candidate")
	}
	if candidate.Resigned == 0 {
		return true, nil
	}
	g, err := shardcap.ReadGoverned(ctx, st.Get)
	if err != nil {
		return false, err
	}
	return inRoster(g, candidate.Member), nil
}

// redeem pays a matured ticket at the vault's current net value.
func redeem(ctx context.Context, st store, c, owner assetcap.Address, n, slot uint64) (assetcap.Amount, error) {
	raw, ok, err := st.Get(ctx, ticketKey(c, owner, n))
	if err != nil {
		return assetcap.Amount{}, err
	}
	if !ok {
		return assetcap.Amount{}, fmt.Errorf("no withdrawal ticket %d", n)
	}
	k, err := decodeTicket(raw)
	if err != nil {
		return assetcap.Amount{}, err
	}
	if k.Redeemed {
		return assetcap.Amount{}, fmt.Errorf("withdrawal ticket %d already redeemed", n)
	}
	if slot < k.Unlock {
		return assetcap.Amount{}, fmt.Errorf("withdrawal ticket %d unlocks at slot %d", n, k.Unlock)
	}
	v, err := readVault(ctx, st, c)
	if err != nil {
		return assetcap.Amount{}, err
	}
	y, err := v.Value(k.Shares)
	if err != nil {
		return assetcap.Amount{}, err
	}
	if y.IsZero() {
		// Burning shares for nothing would silently destroy the holder's claim.
		return assetcap.Amount{}, fmt.Errorf("withdrawal ticket %d is worth zero at the current net value; it stays in the vault", n)
	}
	if v.Balance, err = v.Balance.Sub(y); err != nil {
		return assetcap.Amount{}, err
	}
	if v.Total, err = v.Total.Sub(k.Shares); err != nil {
		return assetcap.Amount{}, fmt.Errorf("corrupt vault total")
	}
	if v.Pending, err = v.Pending.Sub(k.Shares); err != nil {
		return assetcap.Amount{}, fmt.Errorf("corrupt vault pending shares")
	}
	k.Redeemed = true
	if err := st.Set(ctx, ticketKey(c, owner, n), k.encode()); err != nil {
		return assetcap.Amount{}, err
	}
	if err := addVaultTotal(ctx, st, assetcap.Amount{}, y); err != nil {
		return assetcap.Amount{}, err
	}
	return y, st.Set(ctx, vaultKey(c), v.encode())
}
