package system

import (
	"context"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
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

// StakeResult is what a shard keeps for an executed inbound election deposit.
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

// creditStake executes one inbound election deposit: shares in the candidate's vault, or,
// when that fails, the principal to the voter's balance. It returns the
// amount that entered the shard.
func (e *Engine) creditStake(ctx context.Context, st store, b *shardcap.Block, m shardcap.Envelope, method string, args []byte) (assetcap.Amount, []byte, error) {
	p, member, err := DecodeStake(method, args)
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
		if member != nil {
			minted, err = e.register(ctx, st, p.From, *member, p.Amount, b.Slot)
		} else {
			minted, err = depositInto(ctx, st, p.To, p.From, p.Amount)
		}
		if err != nil {
			var rejected depositRejected
			if !errors.As(err, &rejected) {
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
			return assetcap.Amount{}, nil, fmt.Errorf("inbound election deposit overflows the voter balance")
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

// DecodeStake reads an election deposit. Registration carries exactly one
// member and always funds the sender's own vault.
func DecodeStake(method string, args []byte) (shardcap.Transfer, *valcap.Member, error) {
	if method == ReceiveStake {
		p, err := shardcap.DecodeTransfer(args)
		return p, nil, err
	}
	if method != ReceiveCandidate || len(args) <= shardcap.TransferSize {
		return shardcap.Transfer{}, nil, fmt.Errorf("invalid election deposit")
	}
	p, err := shardcap.DecodeTransfer(args[:shardcap.TransferSize])
	if err != nil {
		return p, nil, err
	}
	ms, rest, err := shardcap.ReadMembers(args[shardcap.TransferSize:])
	if err != nil || len(rest) != 0 || len(ms) != 1 || p.From != p.To {
		return p, nil, fmt.Errorf("invalid candidate deposit")
	}
	return p, &ms[0], nil
}
