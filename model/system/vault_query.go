package system

import (
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/execution"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// ReadElectionFlow returns the shard's cumulative rewards and penalties.
func ReadElectionFlow(ctx context.Context, s core.StateReader) (ElectionFlow, error) {
	return readFlow(ctx, view.New(s))
}

// ReadVault returns candidate c's vault; a missing vault is empty.
func ReadVault(ctx context.Context, s core.StateReader, c assetcap.Address) (Vault, error) {
	return readVault(ctx, view.New(s), c)
}

// ReadCandidate returns candidate c, ok false when never registered.
func ReadCandidate(ctx context.Context, s core.StateReader, c assetcap.Address) (CandidateState, bool, error) {
	return readCandidate(ctx, view.New(s), c)
}

// ReadCandidates lists every registered candidate in registration order.
func ReadCandidates(ctx context.Context, s core.StateReader) ([]assetcap.Address, error) {
	return readCandidates(ctx, view.New(s))
}

// Holding is an owner's position in one vault.
type Holding struct {
	Active  assetcap.Shares `json:"active"`
	Value   assetcap.Amount `json:"value"` // floor(B·Active/T)
	Tickets []TicketState   `json:"tickets,omitempty"`
}

// TicketState is a ticket with its number and current value.
type TicketState struct {
	Number uint64 `json:"number"`
	Ticket
	Value assetcap.Amount `json:"value"`
}

// ReadHolding returns owner's active shares and withdrawal tickets in c's
// vault, redeemed tickets included.
func ReadHolding(ctx context.Context, s core.StateReader, c, owner assetcap.Address) (Holding, error) {
	st := view.New(s)
	v, err := readVault(ctx, st, c)
	if err != nil {
		return Holding{}, err
	}
	var h Holding
	if h.Active, err = readShares(ctx, st, holdingKey(c, owner)); err != nil {
		return Holding{}, err
	}
	if h.Value, err = v.Value(h.Active); err != nil {
		return Holding{}, err
	}
	n, err := readU64(ctx, st, ticketSeqKey(c, owner))
	if err != nil {
		return Holding{}, err
	}
	for i := uint64(1); i <= n; i++ {
		raw, ok, err := st.Get(ctx, ticketKey(c, owner, i))
		if err != nil || !ok {
			return Holding{}, fmt.Errorf("withdrawal ticket %d missing: %v", i, err)
		}
		k, err := decodeTicket(raw)
		if err != nil {
			return Holding{}, err
		}
		ts := TicketState{Number: i, Ticket: k}
		if !k.Redeemed {
			if ts.Value, err = v.Value(k.Shares); err != nil {
				return Holding{}, err
			}
		}
		h.Tickets = append(h.Tickets, ts)
	}
	return h, nil
}

// ReadStakeResult returns the outcome of inbound vote message id.
func ReadStakeResult(ctx context.Context, s core.StateReader, id [shardcap.HashSize]byte) (StakeResult, bool, error) {
	res, ok, err := execution.ReadMessageResult(ctx, s, id)
	v := res.Output
	ok = ok && res.Status == "success" && len(v) > 0
	if err != nil || !ok {
		return StakeResult{}, false, err
	}
	var r StakeResult
	if err := wirecodec.Unmarshal(v, &r); err != nil {
		return StakeResult{}, false, fmt.Errorf("corrupt stake result: %w", err)
	}
	return r, r.Status == StakeMinted || r.Status == StakeCredited, nil
}

// ReadVaultTotal returns Σ B over the shard's vaults.
func ReadVaultTotal(ctx context.Context, s core.StateReader) (assetcap.Amount, error) {
	return readAmount(ctx, view.New(s), vaultTotalKey)
}
