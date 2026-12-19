package system

import (
	"context"
	"fmt"

	"github.com/lengzhao/GoChainKit/internal/wirecodec"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/model/execution"
)

// depositRejected is a deterministic rejection before any store write.
type depositRejected struct{ error }

// depositInto credits x to candidate c's vault for owner and returns the
// shares minted. Only business rejections are refundable, before any write.
func depositInto(ctx context.Context, st store, c, owner assetcap.Address, x assetcap.Amount) (assetcap.Shares, error) {
	cand, ok, err := readCandidate(ctx, st, c)
	if err != nil {
		return assetcap.Shares{}, err
	}
	if !ok || cand.Resigned != 0 {
		return assetcap.Shares{}, depositRejected{fmt.Errorf("%x is not a standing candidate", c[:8])}
	}
	v, err := readVault(ctx, st, c)
	if err != nil {
		return assetcap.Shares{}, err
	}
	held, err := readShares(ctx, st, holdingKey(c, owner))
	if err != nil {
		return assetcap.Shares{}, err
	}
	m, err := v.Deposit(x)
	if err != nil {
		return assetcap.Shares{}, depositRejected{err}
	}
	if held, err = held.Add(m); err != nil { // held <= T, whose sum Issue checked
		return assetcap.Shares{}, depositRejected{err}
	}
	if err := addVaultTotal(ctx, st, x, assetcap.Amount{}); err != nil {
		if err == errVaultTotalOverflow {
			return assetcap.Shares{}, depositRejected{err}
		}
		return assetcap.Shares{}, err
	}
	if err := st.Set(ctx, vaultKey(c), v.encode()); err != nil {
		return assetcap.Shares{}, err
	}
	return m, setAmount(ctx, st, holdingKey(c, owner), held.Units())
}

// Stake message outcomes (StakeResult.Status).
const (
	StakeMinted   = "minted"
	StakeCredited = "credited"
)

// StakeResult is what a shard keeps for an executed inbound vote.
type StakeResult struct {
	Status    string           `json:"status"`
	Origin    uint64           `json:"origin"`
	Voter     assetcap.Address `json:"voter"`
	Candidate assetcap.Address `json:"candidate"`
	Amount    assetcap.Amount  `json:"amount"`
	Shares    assetcap.Shares  `json:"shares"`
	Reason    string           `json:"reason,omitempty"`
	Slot      uint64           `json:"slot"`
}

// creditStake executes one inbound vote: shares in the candidate's vault, or,
// when that fails, the principal to the voter's balance. It returns the
// amount that entered the shard.
func (e *Engine) creditStake(ctx context.Context, st store, b *shardcap.Block, m shardcap.Envelope, args []byte) (assetcap.Amount, []byte, error) {
	p, err := shardcap.DecodeTransfer(args)
	if err != nil {
		return assetcap.Amount{}, nil, err
	}
	r := StakeResult{Status: StakeMinted, Origin: m.Origin, Voter: p.From, Candidate: p.To, Amount: p.Amount, Slot: b.Slot}
	var minted assetcap.Shares
	if e.election() == nil {
		err = fmt.Errorf("elections are not enabled on shard %d", e.shard.ID)
	} else {
		// A failed store write may already have changed the block view.
		// Abort the block instead of also crediting the principal.
		minted, err = depositInto(ctx, st, p.To, p.From, p.Amount)
		if err != nil {
			if _, ok := err.(depositRejected); !ok {
				return assetcap.Amount{}, nil, err
			}
		}
	}
	if err != nil {
		r.Status, r.Reason = StakeCredited, err.Error()
		balance, nonce, err := execution.Read(ctx, st, p.From)
		if err != nil {
			return assetcap.Amount{}, nil, err
		}
		if balance, err = balance.Add(p.Amount); err != nil {
			return assetcap.Amount{}, nil, fmt.Errorf("inbound vote overflows the voter balance")
		}
		if err := st.Set(ctx, execution.Key(p.From), execution.EncodeAccount(balance, nonce)); err != nil {
			return assetcap.Amount{}, nil, err
		}
	}
	if r.Status == StakeMinted {
		if err := e.updateRanking(ctx, st, p.To); err != nil {
			return assetcap.Amount{}, nil, err
		}
	}
	r.Shares = minted
	data, err := wirecodec.Marshal(r)
	if err != nil {
		return assetcap.Amount{}, nil, err
	}
	return p.Amount, data, nil
}
