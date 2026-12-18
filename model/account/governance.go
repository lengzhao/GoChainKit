package account

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/asset"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// Stake voting and member recovery (2026-12-16-architecture.md §4 故障恢复).
//
// A parent shard's stakers lock balance as stake and vote to replace the
// member set of a child whose referenced block ends a streak of at least
// FaultSlots fault empty blocks. Each staker votes once per (child, epoch).
// The tally is recomputed from the voters' current stake at every vote, so
// stake withdrawn and staked again by another account never counts twice.
// When the voters hold more than two thirds of the shard's total stake the
// deciding vote emits one KindMembers envelope; the child switches at
// slot + ActivationDelay. The root shard has no parent, so its own members
// are never governed; its MinStake is the root stake threshold.

// Governance transaction kinds; receipts start with the kind, except the
// deciding vote's, which carries its envelope (6 is the envelope tag).
const (
	KindStake   uint8 = 7
	KindUnstake uint8 = 8
	KindVote    uint8 = 9
)

// GovernanceConfig enables stake voting on a shard. It is a chain rule and
// enters the protocol version.
type GovernanceConfig struct {
	// MinStake is the least stake an account may hold and vote with; a
	// staker drops to zero or stays at or above it. On the root shard this
	// is the root stake threshold.
	MinStake assetcap.Amount `json:"minStake"`
	// FaultSlots is the fault streak a child's referenced block must reach
	// before votes against its members are accepted.
	FaultSlots uint64 `json:"faultSlots"`
	// ActivationDelay is the number of slots from the deciding vote to the
	// child's switch; it must exceed the reference delay K so the child
	// executes the change before it takes effect.
	ActivationDelay uint64 `json:"activationDelay"`
}

func (g *GovernanceConfig) validate() error {
	if g.MinStake.IsZero() || g.FaultSlots == 0 || g.ActivationDelay == 0 {
		return fmt.Errorf("governance needs positive minStake, faultSlots and activationDelay")
	}
	return nil
}

func (g *GovernanceConfig) binding() string {
	data, _ := json.Marshal(g)
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h[:8])
}

// Vote is the KindVote payload: replace the members of child DstShard with
// Members as epoch Epoch (the child's last epoch + 1).
type Vote struct {
	Epoch   uint64
	Members []valcap.Member
}

func (v *Vote) clone() *Vote {
	if v == nil {
		return nil
	}
	out := &Vote{Epoch: v.Epoch, Members: make([]valcap.Member, len(v.Members))}
	for i, m := range v.Members {
		out.Members[i] = m
		out.Members[i].Key.Bytes = bytes.Clone(m.Key.Bytes)
	}
	return out
}

func (t Transaction) isGovernance() bool {
	return t.Kind == KindStake || t.Kind == KindUnstake || t.Kind == KindVote
}

// checkGovernanceShape is the stateless layout of governance kinds.
func (t Transaction) checkGovernanceShape() error {
	if t.To != (assetcap.Address{}) || len(t.Code) != 0 || len(t.Input) != 0 || t.GasLimit != 0 {
		return fmt.Errorf("invalid governance transaction")
	}
	switch t.Kind {
	case KindStake, KindUnstake:
		if t.Amount.IsZero() || t.Vote != nil || t.DstShard != nil {
			return fmt.Errorf("stake transactions move a positive amount only")
		}
	case KindVote:
		if !t.Amount.IsZero() || t.Vote == nil || t.DstShard == nil || t.Vote.Epoch == 0 {
			return fmt.Errorf("vote needs a child shard, epoch and members")
		}
		if e := shardcap.CheckMembers(t.Vote.Members); e != nil {
			return e
		}
		if len(shardcap.MemberChange{Epoch: t.Vote.Epoch, Members: t.Vote.Members}.Encode()) > shardcap.MaxPayload {
			return fmt.Errorf("vote member set exceeds the envelope payload")
		}
	}
	_, err := t.cost()
	return err
}

func stakeKey(a assetcap.Address) string { return "shard/gov/stake/" + string(a[:]) }

const totalStakeKey = "shard/gov/total"

func epochKey(child uint64) string { return seqKey("shard/gov/epoch/", child) }
func ballotKey(child, epoch uint64, a assetcap.Address) string {
	return seqKey("shard/gov/ballot/", child) + string(binary.BigEndian.AppendUint64(nil, epoch)) + string(a[:])
}
func votersKey(child, epoch uint64, proposal []byte) string {
	return seqKey("shard/gov/voters/", child) + string(binary.BigEndian.AppendUint64(nil, epoch)) + string(proposal)
}

func readU64(ctx context.Context, st getter, k string) (uint64, error) {
	v, ok, err := st.Get(ctx, k)
	if err != nil || !ok {
		return 0, err
	}
	if len(v) != 8 {
		return 0, fmt.Errorf("corrupt governance value %q", k)
	}
	return binary.BigEndian.Uint64(v), nil
}
func setU64(ctx context.Context, st store, k string, v uint64) error {
	return st.Set(ctx, k, binary.BigEndian.AppendUint64(nil, v))
}

// Stakes are 16-byte amounts; absent means zero.
func readAmount(ctx context.Context, st getter, k string) (assetcap.Amount, error) {
	v, ok, err := st.Get(ctx, k)
	if err != nil || !ok {
		return assetcap.Amount{}, err
	}
	a, err := assetcap.AmountFromBytes(v)
	if err != nil {
		return assetcap.Amount{}, fmt.Errorf("corrupt governance value %q", k)
	}
	return a, nil
}
func setAmount(ctx context.Context, st store, k string, v assetcap.Amount) error {
	return st.Set(ctx, k, v.Bytes())
}

// proposalID identifies the member set a vote supports.
func proposalID(ms []valcap.Member) []byte {
	id := shardcap.SetID(ms)
	return []byte(id)
}

// govern executes one stake, unstake or vote transaction. Like a transfer it
// consumes the next nonce and pays Fee; failures before the state changes
// reject or defer the transaction.
func (e *Engine) govern(ctx context.Context, st store, tx core.Transaction, t Transaction, rule FeeRule, b *shardcap.Block, quota *shardcap.Quota) ([]byte, assetcap.Amount, error) {
	reject := func(d core.TransactionDisposition, f string, a ...any) ([]byte, assetcap.Amount, error) {
		return nil, assetcap.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf(f, a...)}
	}
	g := e.governance()
	if g == nil {
		return reject(core.TransactionRejected, "governance is not enabled on this chain")
	}
	sender := asset.AddressOf(t.PublicKey)
	balance, nonce, err := read(ctx, st, sender)
	if err != nil {
		return nil, assetcap.Amount{}, err
	}
	if nonce == ^uint64(0) || t.Nonce <= nonce {
		return reject(core.TransactionRejected, "nonce already consumed")
	}
	if t.Nonce != nonce+1 {
		return reject(core.TransactionDeferred, "nonce predecessor missing")
	}
	if err := e.checkFee(t, rule); err != nil {
		return reject(core.TransactionRejected, "%v", err)
	}
	cost, _ := t.cost()
	if balance.Less(cost) {
		return reject(core.TransactionDeferred, "insufficient balance")
	}
	stake, err := readAmount(ctx, st, stakeKey(sender))
	if err != nil {
		return nil, assetcap.Amount{}, err
	}
	total, err := readAmount(ctx, st, totalStakeKey)
	if err != nil {
		return nil, assetcap.Amount{}, err
	}
	var receipt []byte
	switch t.Kind {
	case KindStake:
		next, err := stake.Add(t.Amount)
		if err != nil {
			return reject(core.TransactionRejected, "stake overflow")
		}
		if next.Less(g.MinStake) {
			return reject(core.TransactionRejected, "stake %s below the minimum %s", next, g.MinStake)
		}
		if total, err = total.Add(t.Amount); err != nil {
			return reject(core.TransactionRejected, "total stake overflow")
		}
		stake = next
		receipt = []byte{KindStake}
	case KindUnstake:
		left, err := stake.Sub(t.Amount)
		if err != nil {
			return reject(core.TransactionRejected, "unstake %s above the stake %s", t.Amount, stake)
		}
		if !left.IsZero() && left.Less(g.MinStake) {
			return reject(core.TransactionRejected, "remaining stake %s below the minimum %s", left, g.MinStake)
		}
		if total, err = total.Sub(t.Amount); err != nil {
			return nil, assetcap.Amount{}, fmt.Errorf("corrupt total stake: %w", err)
		}
		if balance, err = balance.Add(t.Amount); err != nil {
			return reject(core.TransactionRejected, "balance overflow")
		}
		stake = left
		receipt = []byte{KindUnstake}
	case KindVote:
		if stake.Less(g.MinStake) {
			return reject(core.TransactionRejected, "voting needs a stake of at least %s", g.MinStake)
		}
		var d core.TransactionDisposition
		var cause error
		if receipt, d, cause = e.vote(ctx, st, tx, t, sender, total, b, quota); cause != nil {
			return reject(d, "%v", cause)
		}
	}
	left, err := balance.Sub(cost) // cost <= balance, checked above
	if err != nil {
		return nil, assetcap.Amount{}, err
	}
	if err := st.Set(ctx, key(sender), encodeAccount(left, t.Nonce)); err != nil {
		return nil, assetcap.Amount{}, err
	}
	if err := setAmount(ctx, st, stakeKey(sender), stake); err != nil {
		return nil, assetcap.Amount{}, err
	}
	if err := setAmount(ctx, st, totalStakeKey, total); err != nil {
		return nil, assetcap.Amount{}, err
	}
	return receipt, t.Fee, nil
}

// vote records one ballot and, when the proposal passes, returns the receipt
// carrying the KindMembers envelope. Errors are the rejection cause.
func (e *Engine) vote(ctx context.Context, st store, tx core.Transaction, t Transaction, sender assetcap.Address, total assetcap.Amount, b *shardcap.Block, quota *shardcap.Quota) ([]byte, core.TransactionDisposition, error) {
	g := e.governance()
	child := *t.DstShard
	if b == nil {
		return nil, core.TransactionRejected, fmt.Errorf("votes execute in sharded blocks only")
	}
	if child>>1 != e.shard.ID {
		return nil, core.TransactionRejected, fmt.Errorf("shard %d is not a child of shard %d", child, e.shard.ID)
	}
	faults, ok := b.Faults[child]
	if !ok || faults < g.FaultSlots {
		return nil, core.TransactionRejected, fmt.Errorf("child shard %d is producing: fault streak %d below %d", child, faults, g.FaultSlots)
	}
	issued, err := readU64(ctx, st, epochKey(child))
	if err != nil {
		return nil, 0, err
	}
	if t.Vote.Epoch != issued+1 {
		return nil, core.TransactionRejected, fmt.Errorf("vote for epoch %d, open epoch of shard %d is %d", t.Vote.Epoch, child, issued+1)
	}
	if _, voted, err := st.Get(ctx, ballotKey(child, t.Vote.Epoch, sender)); err != nil {
		return nil, 0, err
	} else if voted {
		return nil, core.TransactionRejected, fmt.Errorf("staker already voted for shard %d epoch %d", child, t.Vote.Epoch)
	}
	proposal := proposalID(t.Vote.Members)
	vk := votersKey(child, t.Vote.Epoch, proposal)
	voters, _, err := st.Get(ctx, vk)
	if err != nil {
		return nil, 0, err
	}
	voters = append(bytes.Clone(voters), sender[:]...)
	var yes assetcap.Amount
	for i := 0; i+32 <= len(voters); i += 32 {
		s, err := readAmount(ctx, st, stakeKey(assetcap.Address(voters[i:i+32])))
		if err != nil {
			return nil, 0, err
		}
		if yes, err = yes.Add(s); err != nil { // every stake is part of total
			return nil, 0, err
		}
	}
	var receipt []byte
	if (assetcap.Ratio{Num: 2, Den: 3}).Exceeds(yes, total) {
		var id [shardcap.HashSize]byte
		copy(id[:], tx.ID())
		activation := b.Slot + g.ActivationDelay
		if activation <= b.Slot+b.Layout.Delay {
			return nil, core.TransactionRejected, fmt.Errorf("activation delay %d must exceed the reference delay %d", g.ActivationDelay, b.Layout.Delay)
		}
		change := shardcap.MemberChange{Epoch: t.Vote.Epoch, Activation: activation, Members: t.Vote.Members}
		m, err := b.Layout.Route(b.Slot, shardcap.KindMembers, id, child, change.Encode())
		if err != nil {
			return nil, core.TransactionRejected, err
		}
		if quota.Reserve(child) != nil {
			return nil, core.TransactionDeferred, fmt.Errorf("pair quota of this slot used up")
		}
		if err := setU64(ctx, st, epochKey(child), t.Vote.Epoch); err != nil {
			return nil, 0, err
		}
		receipt = append([]byte{receiptEnvelope}, m.Encode()...)
	} else {
		receipt = []byte{KindVote}
	}
	if err := st.Set(ctx, ballotKey(child, t.Vote.Epoch, sender), proposal); err != nil {
		return nil, 0, err
	}
	return receipt, 0, st.Set(ctx, vk, voters)
}

// governance returns the configuration, nil when disabled.
func (e *Engine) governance() *GovernanceConfig {
	if e.shard == nil {
		return nil
	}
	return e.shard.Governance
}

// applyMembers executes a member change from the parent. It is forced input:
// a change that does not continue the epoch sequence or activates too late
// is ignored, never failing the block. Returns whether it was accepted.
func (e *Engine) applyMembers(ctx context.Context, st store, b *shardcap.Block, m shardcap.Envelope) error {
	if e.election() != nil {
		return fmt.Errorf("parent-directed member changes disabled under term elections")
	}
	if m.Origin != e.shard.ID>>1 || e.shard.ID == 1 {
		return fmt.Errorf("member change from shard %d is not from the parent of shard %d", m.Origin, e.shard.ID)
	}
	c, err := shardcap.DecodeMemberChange(m.Payload)
	if err != nil {
		return err
	}
	g, err := shardcap.ReadGoverned(ctx, st.Get)
	if err != nil {
		return err
	}
	self := activation(b)
	if c.Epoch != g.LastEpoch()+1 || c.Activation <= b.Slot || c.Activation < self {
		return nil // stale, replayed or late: no effect
	}
	return st.Set(ctx, shardcap.PendingKey, shardcap.EncodePending(c.Epoch, c.Activation-self, c.Members))
}

// promoteMembers makes a pending change active once the block reaches its
// height, so later changes start from the new epoch.
func (e *Engine) promoteMembers(ctx context.Context, st store, height uint64) error {
	g, err := shardcap.ReadGoverned(ctx, st.Get)
	if err != nil || g.Pending == nil || height < g.PendingHeight {
		return err
	}
	if err := st.Set(ctx, shardcap.MembersKey, shardcap.EncodeActive(g.PendingEpoch, g.Pending)); err != nil {
		return err
	}
	return st.Set(ctx, shardcap.PendingKey, shardcap.NoPending)
}

// ReadStake returns an account's stake and the shard's total stake.
func ReadStake(ctx context.Context, s core.StateReader, a assetcap.Address) (stake, total assetcap.Amount, err error) {
	v := view.New(s)
	if stake, err = readAmount(ctx, v, stakeKey(a)); err != nil {
		return assetcap.Amount{}, assetcap.Amount{}, err
	}
	total, err = readAmount(ctx, v, totalStakeKey)
	return stake, total, err
}

// ReadGoverned returns the shard's governed member state.
func ReadGoverned(ctx context.Context, s core.StateReader) (shardcap.Governed, error) {
	return shardcap.ReadGoverned(ctx, view.New(s).Get)
}

// IssuedEpoch is the last epoch this parent issued for child.
func IssuedEpoch(ctx context.Context, s core.StateReader, child uint64) (uint64, error) {
	return readU64(ctx, view.New(s), epochKey(child))
}

// activation is the global slot at which the executing shard started: the
// boundary between global slots and local heights of member changes.
func activation(b *shardcap.Block) uint64 { return b.Layout.Chains[b.Layout.Shard].Activation }
