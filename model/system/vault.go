package system

import (
	"context"
	"encoding/binary"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/model/execution"
)

// Candidate vaults (docs/sharding/validator-election.md §3–§4).
//
// A candidate registers a block-signing member and funds its own vault. Each
// vault is identified by (shard, candidate address) and keeps B (currency,
// including what pending withdrawals are entitled to), T (all shares not yet
// burned) and P (shares requested for withdrawal). Holders deposit currency
// and receive shares at the vault's net value: 10,000 share units per
// currency unit into an empty vault, else floor(x·T/B). Unbonding moves
// shares into a numbered ticket and out of the vote at once; the ticket
// matures one full term later and redeems floor(q·B/T) at redemption time, so
// it shares rewards and penalties until then. Shares are not transferable.
//
// A neighbor shard's account votes by sending currency: "Delegate" with a
// DstShard debits the source and emits a "Stake" envelope. The target mints
// shares at the net value when it executes the message (empty blocks
// included); when that fails (unknown or resigned candidate, zero shares,
// overflow) the principal is credited to the voter's balance on the target.
// Either way the result is kept under the message ID.
//
// Supply: Σ balances + Σ vault B + Σ legacy stake + Burned + Out − In −
// Rewarded + Slashed = Σ genesis allocations on every shard taken together
// (ReadElectionFlow; rewards and penalties come with elections).

// Vault is one candidate vault. Effective shares are T − P.
type Vault struct {
	Balance assetcap.Amount `json:"balance"` // B
	Total   assetcap.Shares `json:"total"`   // T
	Pending assetcap.Shares `json:"pending"` // P
}

// Active is T − P, the shares that count for the election.
func (v Vault) Active() assetcap.Shares {
	a, _ := v.Total.Sub(v.Pending) // P <= T by construction
	return a
}

// Value is floor(B·s/T), the currency value of s shares; zero for an empty vault.
func (v Vault) Value(s assetcap.Shares) (assetcap.Amount, error) {
	if v.Total.IsZero() {
		return assetcap.Amount{}, nil
	}
	return assetcap.Redeem(s, v.Balance, v.Total)
}

// Effective is V = floor(B·(T−P)/T), the vault's stake that counts.
func (v Vault) Effective() (assetcap.Amount, error) { return v.Value(v.Active()) }

// Deposit mints shares for x at the current net value.
func (v *Vault) Deposit(x assetcap.Amount) (assetcap.Shares, error) {
	if v.Balance.IsZero() && !v.Total.IsZero() {
		return assetcap.Shares{}, fmt.Errorf("vault lost all its assets; deposits are paused")
	}
	m, err := assetcap.Issue(x, v.Balance, v.Total)
	if err != nil {
		return assetcap.Shares{}, err
	}
	b, err := v.Balance.Add(x)
	if err != nil {
		return assetcap.Shares{}, fmt.Errorf("vault balance overflow")
	}
	t, err := v.Total.Add(m) // Issue checked the new total
	if err != nil {
		return assetcap.Shares{}, err
	}
	v.Balance, v.Total = b, t
	return m, nil
}

func (t Invocation) isVault() bool { return t.spec.contract == Election && !t.isGovernance() }
func (t Invocation) checkVaultShape() error {
	switch p := t.Args.(type) {
	case *CandidatePayload:
		if p.Candidate == nil || p.Stake.IsZero() {
			return fmt.Errorf("candidate registration needs a self-stake")
		}
		if n := len(p.Candidate.Proof); n == 0 || n > MaxCandidateProof {
			return fmt.Errorf("invalid member key's proof")
		}
		return shardcap.CheckMembers([]valcap.Member{p.Candidate.Member})
	case *DelegatePayload:
		if p.Amount.IsZero() || p.Candidate == (assetcap.Address{}) {
			return fmt.Errorf("delegation needs a candidate and a positive amount")
		}
	case *UnbondPayload:
		if p.Shares == nil || p.Shares.IsZero() || p.Candidate == (assetcap.Address{}) {
			return fmt.Errorf("invalid unbond")
		}
	case *RedeemPayload:
		if p.TicketID == 0 || p.Candidate == (assetcap.Address{}) {
			return fmt.Errorf("invalid redemption")
		}
	}
	return nil
}

// vaultOp executes one vault transaction: like a transfer it consumes the
// next nonce and pays Fee. moved is the principal sent to another shard.
func (e *Engine) vaultOp(ctx context.Context, st store, tx core.Transaction, t Invocation, rule FeeRule, b *shardcap.Block, outbound *execution.Sender) (receipt []byte, fee, moved assetcap.Amount, err error) {
	reject := func(d core.TransactionDisposition, f string, a ...any) ([]byte, assetcap.Amount, assetcap.Amount, error) {
		return nil, assetcap.Amount{}, assetcap.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf(f, a...)}
	}
	cfg := e.election()
	if cfg == nil && !(t.Method == "Delegate" && t.Destination() != nil) {
		return reject(core.TransactionRejected, "elections are not enabled on this chain")
	}
	if b == nil {
		return reject(core.TransactionRejected, "vault transactions execute in sharded blocks only")
	}
	sender := asset.AddressOf(t.PublicKey)
	balance, nonce, err := execution.Read(ctx, st, sender)
	if err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	if nonce == ^uint64(0) || t.Nonce <= nonce {
		return reject(core.TransactionRejected, "nonce already consumed")
	}
	if t.Nonce != nonce+1 {
		return reject(core.TransactionDeferred, "nonce predecessor missing")
	}
	if err := t.CheckFee(rule); err != nil {
		return reject(core.TransactionRejected, "%v", err)
	}
	cost, _ := t.Cost()
	left, err := balance.Sub(cost)
	if err != nil {
		return reject(core.TransactionDeferred, "insufficient balance")
	}
	// Receipts start with the kind, then the shares minted, the ticket
	// number or the currency redeemed; a cross-shard vote's carries its
	// envelope like a cross-shard transfer.
	var data []byte
	switch t.Method {
	case "RegisterCandidate":
		m, err := e.register(ctx, st, sender, t, b.Slot)
		if err != nil {
			return reject(core.TransactionRejected, "%v", err)
		}
		data = append(data, m.Bytes()...)
	case "Delegate":
		if t.Destination() != nil {
			payload := shardcap.Transfer{From: sender, To: t.Target(), Amount: t.Amount()}.Encode()
			m, err := Election.send(outbound, *t.Destination(), ReceiveStake, payload)
			if err == execution.ErrQuota {
				return reject(core.TransactionDeferred, "%v", err)
			}
			if err != nil {
				return reject(core.TransactionRejected, "%v", err)
			}

			data, moved = m, t.Amount()
			break
		}
		m, err := depositInto(ctx, st, t.Target(), sender, t.Amount())
		if err != nil {
			return reject(core.TransactionRejected, "%v", err)
		}
		data = append(data, m.Bytes()...)
	case "Unbond":
		n, err := unbond(ctx, st, t.Target(), sender, *t.Args.(*UnbondPayload).Shares, b.Slot, cfg)
		if err != nil {
			return reject(core.TransactionRejected, "%v", err)
		}
		data = binary.BigEndian.AppendUint64(data, n)
	case "Redeem":
		y, err := redeem(ctx, st, t.Target(), sender, t.Args.(*RedeemPayload).TicketID, b.Slot)
		if err != nil {
			return reject(core.TransactionRejected, "%v", err)
		}
		if left, err = left.Add(y); err != nil {
			return reject(core.TransactionRejected, "balance overflow")
		}
		data = append(data, y.Bytes()...)
	case "Resign":
		c, ok, err := readCandidate(ctx, st, sender)
		if err != nil {
			return nil, assetcap.Amount{}, assetcap.Amount{}, err
		}
		if !ok || c.Resigned != 0 {
			return reject(core.TransactionRejected, "sender is not a standing candidate")
		}
		c.Resigned = b.Slot
		if err := st.Set(ctx, candidateKey(sender), c.encode()); err != nil {
			return nil, assetcap.Amount{}, assetcap.Amount{}, err
		}
	}
	if t.Destination() == nil {
		target := t.Target()
		if t.Method == "RegisterCandidate" || t.Method == "Resign" {
			target = sender
		}
		if err := e.updateRanking(ctx, st, target); err != nil {
			return nil, assetcap.Amount{}, assetcap.Amount{}, err
		}
	}
	if err := st.Set(ctx, execution.Key(sender), execution.EncodeAccount(left, t.Nonce)); err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	return data, t.Fee, moved, nil
}
