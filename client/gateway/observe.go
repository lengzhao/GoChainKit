package gateway

import (
	"context"
	"encoding/hex"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
)

// Observation values of a DestinationObservation. Neither says the transfer
// arrived: a balance is not bound to a transaction.
const (
	BalanceIncreaseObserved = "balance_increase_observed"
	NoIncreaseObserved      = "no_increase_observed"
)

// DestinationObservation is what the wallet can see of a cross-shard
// transfer's destination before S6: the recipient's balance on the
// destination chain, sampled before submission and after the source block.
// It is never a verdict on this transaction (Verified is always false): an
// unrelated credit of the same amount can raise the balance while this
// transfer is still in flight or was rolled back, and a spend right after the
// credit can hide it. Per-transaction arrival comes with S6, bound by
// Transaction ID to a canonical destination block.
type DestinationObservation struct {
	Shard  uint64          `json:"shard"`
	To     string          `json:"to"`
	Amount assetcap.Amount `json:"amount"` // credited in full when it arrives: only the source chain charges
	// BalanceBefore and BalanceAfter are the recipient's balance before
	// submission and at the last sample; Increase is their difference
	// (negative when the balance fell).
	BalanceBefore assetcap.Amount `json:"balanceBefore"`
	BalanceAfter  assetcap.Amount `json:"balanceAfter"`
	Increase      string          `json:"increase"`
	Observation   string          `json:"observation"`
	Verified      bool            `json:"verified"`
	Note          string          `json:"note"`
}

const observationNote = "unverified balance change, not bound to this transaction; per-transaction arrival needs S6"

func NewObservation(shard uint64, to assetcap.Address, amount, before assetcap.Amount) *DestinationObservation {
	return &DestinationObservation{Shard: shard, To: hex.EncodeToString(to[:]), Amount: amount, BalanceBefore: before, BalanceAfter: before, Increase: "0", Observation: NoIncreaseObserved, Note: observationNote}
}

// Sample records balance as the latest observation.
func (o *DestinationObservation) Sample(balance assetcap.Amount) {
	o.BalanceAfter = balance
	o.Observation = NoIncreaseObserved
	if up, err := balance.Sub(o.BalanceBefore); err == nil {
		o.Increase = up.String()
		if !up.Less(o.Amount) {
			o.Observation = BalanceIncreaseObserved
		}
	} else {
		down, _ := o.BalanceBefore.Sub(balance)
		o.Increase = "-" + down.String()
	}
}

// ObserveDestination samples the recipient's destination balance until it
// has grown by at least Amount or window ends.
func (g *Gateway) ObserveDestination(ctx context.Context, o *DestinationObservation, window time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, window)
	defer cancel()
	raw, err := hex.DecodeString(o.To)
	if err != nil || len(raw) != len(assetcap.Address{}) {
		return
	}
	to := assetcap.Address(raw)
	for {
		if st, e := g.Account(ctx, o.Shard, to); e == nil {
			o.Sample(st.Balance)
			if o.Observation == BalanceIncreaseObserved {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(g.interval()):
		}
	}
}
