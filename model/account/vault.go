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
// A neighbor shard's account votes by sending currency: KindDelegate with a
// DstShard debits the source and emits a KindStake envelope. The target mints
// shares at the net value when it executes the message (empty blocks
// included); when that fails (unknown or resigned candidate, zero shares,
// overflow) the principal is credited to the voter's balance on the target.
// Either way the result is kept under the message ID.
//
// Supply: Σ balances + Σ vault B + Σ legacy stake + Burned + Out − In −
// Rewarded + Slashed = Σ genesis allocations on every shard taken together
// (ReadElectionFlow; rewards and penalties come with elections).

// Vault transaction kinds.
const (
	KindCandidate uint8 = 10 // register Candidate, self-stake Amount
	KindDelegate  uint8 = 11 // deposit Amount into candidate To's vault
	KindUnbond    uint8 = 12 // move Shares of vault To into a withdrawal ticket
	KindRedeem    uint8 = 13 // redeem matured Ticket of vault To
	KindResign    uint8 = 14 // the sender's candidacy ends
)

// ElectionConfig enables candidate vaults and term elections on a shard. It
// is a chain rule and enters the protocol version.
type ElectionConfig struct {
	// TermSlots is the term length in slots; the next term's set is locked
	// at the midpoint TermSlots/2. Unbonding locks for TermSlots.
	TermSlots uint64 `json:"termSlots"`
	// Seats is the number of members of a term.
	Seats uint64 `json:"seats"`
	// MinSelfStake is the exact registration bond. Its initial shares stay
	// locked separately from optional votes, including votes by the owner.
	MinSelfStake assetcap.Amount `json:"minSelfStake"`
	Reward       assetcap.Amount `json:"reward"`
	AbsencePPM   uint64          `json:"absencePPM"`
}

func (c *ElectionConfig) validate() error {
	if c.TermSlots < 2 || c.Seats == 0 || c.Seats > shardcap.MaxMembers || c.MinSelfStake.IsZero() {
		return fmt.Errorf("election needs termSlots >= 2, 1..%d seats and a positive minSelfStake", shardcap.MaxMembers)
	}
	if _, err := c.bondShares(); err != nil {
		return fmt.Errorf("registration bond: %w", err)
	}
	if c.AbsencePPM > 1_000_000 {
		return fmt.Errorf("absencePPM exceeds 1000000")
	}
	return nil
}

// Each candidate opens an empty vault. Its fixed bond can therefore be
// recovered exactly from the immutable configuration, without a new index.
func (c *ElectionConfig) bondShares() (assetcap.Shares, error) {
	return assetcap.Issue(c.MinSelfStake, assetcap.Amount{}, assetcap.Shares{})
}

func (c *ElectionConfig) binding() string {
	data, _ := json.Marshal(c)
	h := sha256.Sum256(data)
	return fmt.Sprintf("%x", h[:8])
}

// election returns the configuration, nil when disabled.
func (e *Engine) election() *ElectionConfig {
	if e.shard == nil {
		return nil
	}
	return e.shard.Election
}

// Candidate is the KindCandidate payload: the member that signs blocks when
// the candidate is elected.
type Candidate struct {
	Member valcap.Member
}

func (c *Candidate) clone() *Candidate {
	if c == nil {
		return nil
	}
	out := *c
	out.Member.Key.Bytes = bytes.Clone(c.Member.Key.Bytes)
	return &out
}

func (t Transaction) isVault() bool { return t.Kind >= KindCandidate && t.Kind <= KindResign }

// checkVaultShape is the stateless layout of vault kinds.
func (t Transaction) checkVaultShape() error {
	if len(t.Code) != 0 || len(t.Input) != 0 || t.GasLimit != 0 || t.Vote != nil || t.Create != nil {
		return fmt.Errorf("invalid vault transaction")
	}
	if (t.Kind == KindCandidate) != (t.Candidate != nil) || (t.Kind == KindUnbond) != (t.Shares != nil) || (t.Kind == KindRedeem) != (t.Ticket != 0) {
		return fmt.Errorf("vault payload does not match its kind")
	}
	if t.DstShard != nil && t.Kind != KindDelegate && t.Kind != KindCandidate {
		return fmt.Errorf("only delegations and registrations go to another shard")
	}
	none := assetcap.Address{}
	switch t.Kind {
	case KindCandidate:
		if t.Amount.IsZero() || t.To != none {
			return fmt.Errorf("candidate registration needs a self-stake and no recipient")
		}
		if err := shardcap.CheckMembers([]valcap.Member{t.Candidate.Member}); err != nil {
			return err
		}
	case KindDelegate:
		if t.Amount.IsZero() || t.To == none {
			return fmt.Errorf("delegation needs a candidate and a positive amount")
		}
	case KindUnbond:
		if !t.Amount.IsZero() || t.To == none || t.Shares.IsZero() {
			return fmt.Errorf("unbonding needs a candidate and positive shares")
		}
	case KindRedeem:
		if !t.Amount.IsZero() || t.To == none {
			return fmt.Errorf("redemption needs a candidate and a ticket")
		}
	case KindResign:
		if !t.Amount.IsZero() || t.To != none {
			return fmt.Errorf("resignation carries no amount or recipient")
		}
	}
	_, err := t.cost()
	return err
}

// State layout. Addresses are 32 bytes, so every key below is unambiguous.
const (
	candidatesKey = "shard/elect/candidates" // concatenated candidate addresses, registration order
	vaultTotalKey = "shard/elect/vaults"     // Σ B over all vaults
	flowKey       = "shard/elect/flow"       // ElectionFlow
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

// ReadElectionFlow returns the shard's cumulative rewards and penalties.
func ReadElectionFlow(ctx context.Context, s core.StateReader) (ElectionFlow, error) {
	return readFlow(ctx, view.New(s))
}

func candidateKey(c assetcap.Address) string { return "shard/elect/cand/" + string(c[:]) }
func memberIDKey(id core.ID) string {
	h := sha256.Sum256([]byte(id))
	return "shard/elect/id/" + string(h[:])
}
func memberKeyKey(k []byte, alg string) string {
	h := sha256.Sum256(append([]byte(alg+"\x00"), k...))
	return "shard/elect/key/" + string(h[:])
}
func vaultKey(c assetcap.Address) string { return "shard/elect/vault/" + string(c[:]) }
func holdingKey(c, owner assetcap.Address) string {
	return "shard/elect/hold/" + string(c[:]) + string(owner[:])
}
func ticketSeqKey(c, owner assetcap.Address) string {
	return "shard/elect/tseq/" + string(c[:]) + string(owner[:])
}
func ticketKey(c, owner assetcap.Address, n uint64) string {
	return "shard/elect/ticket/" + string(c[:]) + string(owner[:]) + string(binary.BigEndian.AppendUint64(nil, n))
}
func stakeMessageKey(id [shardcap.HashSize]byte) string { return "shard/elect/msg/" + string(id[:]) }

// Vault is one candidate vault. Effective shares are T − P.
type Vault struct {
	Balance assetcap.Amount `json:"balance"` // B
	Total   assetcap.Shares `json:"total"`   // T
	Pending assetcap.Shares `json:"pending"` // P
}

const vaultSize = 3 * assetcap.AmountSize

func (v Vault) encode() []byte {
	return v.Pending.Units().Append(v.Total.Units().Append(v.Balance.Bytes()))
}
func decodeVault(b []byte) (Vault, error) {
	const n = assetcap.AmountSize
	if len(b) != vaultSize {
		return Vault{}, fmt.Errorf("corrupt vault record")
	}
	bal, _ := assetcap.AmountFromBytes(b[:n])
	t, _ := assetcap.AmountFromBytes(b[n : 2*n])
	p, _ := assetcap.AmountFromBytes(b[2*n:])
	v := Vault{Balance: bal, Total: assetcap.SharesOf(t), Pending: assetcap.SharesOf(p)}
	if p.Cmp(t) > 0 {
		return Vault{}, fmt.Errorf("corrupt vault record: pending above total")
	}
	return v, nil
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

// deposit mints shares for x at the current net value.
func (v *Vault) deposit(x assetcap.Amount) (assetcap.Shares, error) {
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

// CandidateState is a registered candidate.
type CandidateState struct {
	Member valcap.Member `json:"member"`
	// Registered is the slot of registration; Resigned the slot of
	// resignation, zero while standing.
	Registered uint64 `json:"registered"`
	Resigned   uint64 `json:"resigned,omitempty"`
}

func (c CandidateState) encode() []byte {
	out := binary.BigEndian.AppendUint64(nil, c.Registered)
	out = binary.BigEndian.AppendUint64(out, c.Resigned)
	return shardcap.AppendMembers(out, []valcap.Member{c.Member})
}
func decodeCandidate(b []byte) (CandidateState, error) {
	if len(b) < 16 {
		return CandidateState{}, fmt.Errorf("corrupt candidate record")
	}
	ms, rest, err := shardcap.ReadMembers(b[16:])
	if err != nil || len(rest) != 0 || len(ms) != 1 {
		return CandidateState{}, fmt.Errorf("corrupt candidate record")
	}
	return CandidateState{Member: ms[0], Registered: binary.BigEndian.Uint64(b), Resigned: binary.BigEndian.Uint64(b[8:])}, nil
}

// Ticket is one withdrawal request: Shares leave the vote at once and can be
// redeemed from slot Unlock on, once.
type Ticket struct {
	Shares   assetcap.Shares `json:"shares"`
	Unlock   uint64          `json:"unlock"`
	Redeemed bool            `json:"redeemed,omitempty"`
}

func (k Ticket) encode() []byte {
	out := binary.BigEndian.AppendUint64(k.Shares.Units().Bytes(), k.Unlock)
	if k.Redeemed {
		out = append(out, 1)
	}
	return out
}
func decodeTicket(b []byte) (Ticket, error) {
	n := assetcap.AmountSize
	if len(b) != n+8 && !(len(b) == n+9 && b[n+8] == 1) {
		return Ticket{}, fmt.Errorf("corrupt withdrawal ticket")
	}
	s, _ := assetcap.AmountFromBytes(b[:n])
	return Ticket{Shares: assetcap.SharesOf(s), Unlock: binary.BigEndian.Uint64(b[n:]), Redeemed: len(b) == n+9}, nil
}

func readVault(ctx context.Context, st getter, c assetcap.Address) (Vault, error) {
	v, ok, err := st.Get(ctx, vaultKey(c))
	if err != nil || !ok {
		return Vault{}, err
	}
	return decodeVault(v)
}
func readCandidate(ctx context.Context, st getter, c assetcap.Address) (CandidateState, bool, error) {
	v, ok, err := st.Get(ctx, candidateKey(c))
	if err != nil || !ok {
		return CandidateState{}, false, err
	}
	s, err := decodeCandidate(v)
	return s, err == nil, err
}
func readShares(ctx context.Context, st getter, k string) (assetcap.Shares, error) {
	a, err := readAmount(ctx, st, k)
	return assetcap.SharesOf(a), err
}

// addVaultTotal moves Σ B by +add −sub.
func addVaultTotal(ctx context.Context, st store, add, sub assetcap.Amount) error {
	t, err := readAmount(ctx, st, vaultTotalKey)
	if err != nil {
		return err
	}
	if t, err = t.Add(add); err != nil {
		return fmt.Errorf("vault total overflow")
	}
	if t, err = t.Sub(sub); err != nil {
		return fmt.Errorf("corrupt vault total: %w", err)
	}
	return setAmount(ctx, st, vaultTotalKey, t)
}

// depositInto credits x to candidate c's vault for owner and returns the
// shares minted. Nothing is written on error.
func depositInto(ctx context.Context, st store, c, owner assetcap.Address, x assetcap.Amount) (assetcap.Shares, error) {
	cand, ok, err := readCandidate(ctx, st, c)
	if err != nil {
		return assetcap.Shares{}, err
	}
	if !ok || cand.Resigned != 0 {
		return assetcap.Shares{}, fmt.Errorf("%x is not a standing candidate", c[:8])
	}
	v, err := readVault(ctx, st, c)
	if err != nil {
		return assetcap.Shares{}, err
	}
	held, err := readShares(ctx, st, holdingKey(c, owner))
	if err != nil {
		return assetcap.Shares{}, err
	}
	m, err := v.deposit(x)
	if err != nil {
		return assetcap.Shares{}, err
	}
	if held, err = held.Add(m); err != nil { // held <= T, whose sum Issue checked
		return assetcap.Shares{}, err
	}
	if err := addVaultTotal(ctx, st, x, assetcap.Amount{}); err != nil {
		return assetcap.Shares{}, err
	}
	if err := st.Set(ctx, vaultKey(c), v.encode()); err != nil {
		return assetcap.Shares{}, err
	}
	return m, setAmount(ctx, st, holdingKey(c, owner), held.Units())
}

// vaultOp executes one vault transaction: like a transfer it consumes the
// next nonce and pays Fee. moved is the principal sent to another shard.
func (e *Engine) vaultOp(ctx context.Context, st store, tx core.Transaction, t Transaction, rule FeeRule, b *shardcap.Block, quota *shardcap.Quota) (receipt []byte, fee, moved assetcap.Amount, err error) {
	reject := func(d core.TransactionDisposition, f string, a ...any) ([]byte, assetcap.Amount, assetcap.Amount, error) {
		return nil, assetcap.Amount{}, assetcap.Amount{}, &core.TransactionError{TransactionID: tx.ID(), Disposition: d, Cause: fmt.Errorf(f, a...)}
	}
	cfg := e.election()
	if cfg == nil && t.DstShard == nil {
		return reject(core.TransactionRejected, "elections are not enabled on this chain")
	}
	if b == nil {
		return reject(core.TransactionRejected, "vault transactions execute in sharded blocks only")
	}
	sender := asset.AddressOf(t.PublicKey)
	balance, nonce, err := read(ctx, st, sender)
	if err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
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
	left, err := balance.Sub(cost)
	if err != nil {
		return reject(core.TransactionDeferred, "insufficient balance")
	}
	// Receipts start with the kind, then the shares minted, the ticket
	// number or the currency redeemed; a cross-shard vote's carries its
	// envelope like a cross-shard transfer.
	data := []byte{t.Kind}
	switch t.Kind {
	case KindCandidate:
		if t.DstShard != nil {
			id, err := txHash(tx)
			if err != nil {
				return nil, assetcap.Amount{}, assetcap.Amount{}, err
			}
			payload := shardcap.Registration{From: sender, Amount: t.Amount, Member: t.Candidate.Member}.Encode()
			m, err := b.Layout.Route(b.Slot, shardcap.KindCandidate, id, *t.DstShard, payload)
			if err != nil {
				return reject(core.TransactionRejected, "%v", err)
			}
			if m.NextHop != m.Dst {
				return reject(core.TransactionRejected, "shard %d is not a neighbor of shard %d", m.Dst, e.shard.ID)
			}
			if quota.Reserve(m.Dst) != nil {
				return reject(core.TransactionDeferred, "pair quota of this slot used up")
			}
			data, moved = append([]byte{receiptEnvelope}, m.Encode()...), t.Amount
			break
		}
		m, err := e.register(ctx, st, sender, t.Candidate.Member, t.Amount, b.Slot)
		if err != nil {
			return reject(core.TransactionRejected, "%v", err)
		}
		data = append(data, m.Bytes()...)
	case KindDelegate:
		if t.DstShard != nil {
			id, err := txHash(tx)
			if err != nil {
				return nil, assetcap.Amount{}, assetcap.Amount{}, err
			}
			payload := shardcap.Transfer{From: sender, To: t.To, Amount: t.Amount}.Encode()
			m, err := b.Layout.Route(b.Slot, shardcap.KindStake, id, *t.DstShard, payload)
			if err != nil {
				return reject(core.TransactionRejected, "%v", err)
			}
			if m.NextHop != m.Dst {
				return reject(core.TransactionRejected, "shard %d is not a neighbor of shard %d", m.Dst, e.shard.ID)
			}
			if quota.Reserve(m.Dst) != nil {
				return reject(core.TransactionDeferred, "pair quota of this slot used up")
			}
			data, moved = append([]byte{receiptEnvelope}, m.Encode()...), t.Amount
			break
		}
		m, err := depositInto(ctx, st, t.To, sender, t.Amount)
		if err != nil {
			return reject(core.TransactionRejected, "%v", err)
		}
		data = append(data, m.Bytes()...)
	case KindUnbond:
		n, err := unbond(ctx, st, t.To, sender, *t.Shares, b.Slot, cfg)
		if err != nil {
			return reject(core.TransactionRejected, "%v", err)
		}
		data = binary.BigEndian.AppendUint64(data, n)
	case KindRedeem:
		y, err := redeem(ctx, st, t.To, sender, t.Ticket, b.Slot)
		if err != nil {
			return reject(core.TransactionRejected, "%v", err)
		}
		if left, err = left.Add(y); err != nil {
			return reject(core.TransactionRejected, "balance overflow")
		}
		data = append(data, y.Bytes()...)
	case KindResign:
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
	if err := st.Set(ctx, key(sender), encodeAccount(left, t.Nonce)); err != nil {
		return nil, assetcap.Amount{}, assetcap.Amount{}, err
	}
	return data, t.Fee, moved, nil
}

func txHash(tx core.Transaction) ([shardcap.HashSize]byte, error) {
	var id [shardcap.HashSize]byte
	if len(tx.ID()) != len(id) {
		return id, fmt.Errorf("transaction ID must be %d bytes", len(id))
	}
	copy(id[:], tx.ID())
	return id, nil
}

// register records a new candidate and its self-stake.
// It writes nothing when a rule fails, so an inbound registration can fall
// back to crediting the bond.
func (e *Engine) register(ctx context.Context, st store, c assetcap.Address, m valcap.Member, amount assetcap.Amount, slot uint64) (assetcap.Shares, error) {
	if amount != e.election().MinSelfStake {
		return assetcap.Shares{}, fmt.Errorf("self-stake %s must equal the registration bond %s", amount, e.election().MinSelfStake)
	}
	if _, ok, err := st.Get(ctx, candidateKey(c)); err != nil || ok {
		if err == nil {
			err = fmt.Errorf("candidate already registered")
		}
		return assetcap.Shares{}, err
	}
	keys := []string{memberIDKey(m.ID), memberKeyKey(m.Key.Bytes, m.Key.Algorithm)}
	for _, k := range keys {
		if _, ok, err := st.Get(ctx, k); err != nil || ok {
			if err == nil {
				err = fmt.Errorf("member ID or key already registered")
			}
			return assetcap.Shares{}, err
		}
	}
	for _, k := range keys {
		if err := st.Set(ctx, k, c[:]); err != nil {
			return assetcap.Shares{}, err
		}
	}
	if err := st.Set(ctx, candidateKey(c), CandidateState{Member: m, Registered: slot}.encode()); err != nil {
		return assetcap.Shares{}, err
	}
	list, _, err := st.Get(ctx, candidatesKey)
	if err != nil {
		return assetcap.Shares{}, err
	}
	if err := st.Set(ctx, candidatesKey, append(bytes.Clone(list), c[:]...)); err != nil {
		return assetcap.Shares{}, err
	}
	return depositInto(ctx, st, c, c, amount)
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
	for _, m := range g.Members {
		if m.ID == candidate.Member.ID {
			return true, nil
		}
	}
	for _, m := range g.Pending {
		if m.ID == candidate.Member.ID {
			return true, nil
		}
	}
	return false, nil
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

// Stake message outcomes (StakeResult.Status).
const (
	StakeMinted     = "minted"
	StakeCredited   = "credited"
	StakeRegistered = "registered" // an inbound registration created its candidate
)

// StakeResult is what a shard keeps for an executed inbound vote or
// registration; a registration's Voter and Candidate are both the sender.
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
func (e *Engine) creditStake(ctx context.Context, st store, b *shardcap.Block, m shardcap.Envelope) (assetcap.Amount, error) {
	p, err := shardcap.DecodeTransfer(m.Payload)
	if err != nil {
		return assetcap.Amount{}, err
	}
	id := m.ID()
	if _, found, err := st.Get(ctx, stakeMessageKey(id)); err != nil {
		return assetcap.Amount{}, err
	} else if found {
		return assetcap.Amount{}, fmt.Errorf("stake message %x already consumed", id[:8])
	}
	r := StakeResult{Status: StakeMinted, Origin: m.Origin, Voter: p.From, Candidate: p.To, Amount: p.Amount, Slot: b.Slot}
	var minted assetcap.Shares
	if e.election() == nil {
		err = fmt.Errorf("elections are not enabled on shard %d", e.shard.ID)
	} else {
		// depositInto writes nothing when it fails.
		minted, err = depositInto(ctx, st, p.To, p.From, p.Amount)
	}
	if err != nil {
		r.Status, r.Reason = StakeCredited, err.Error()
		if err := creditBalance(ctx, st, p.From, p.Amount); err != nil {
			return assetcap.Amount{}, err
		}
	}
	r.Shares = minted
	data, err := json.Marshal(r)
	if err != nil {
		return assetcap.Amount{}, err
	}
	return p.Amount, st.Set(ctx, stakeMessageKey(id), data)
}

// creditCandidate executes one inbound registration (KindCandidate): a new
// candidate with its bond as the first deposit, or, when registration fails,
// the bond to the sender's balance. Empty blocks execute it too, so a shard
// whose genesis members never sign can still elect its first term. The
// outcome is kept under the message ID like an inbound vote's.
func (e *Engine) creditCandidate(ctx context.Context, st store, b *shardcap.Block, m shardcap.Envelope) (assetcap.Amount, error) {
	p, err := shardcap.DecodeRegistration(m.Payload)
	if err != nil {
		return assetcap.Amount{}, err
	}
	id := m.ID()
	if _, found, err := st.Get(ctx, stakeMessageKey(id)); err != nil {
		return assetcap.Amount{}, err
	} else if found {
		return assetcap.Amount{}, fmt.Errorf("registration message %x already consumed", id[:8])
	}
	r := StakeResult{Status: StakeRegistered, Origin: m.Origin, Voter: p.From, Candidate: p.From, Amount: p.Amount, Slot: b.Slot}
	var minted assetcap.Shares
	if e.election() == nil {
		err = fmt.Errorf("elections are not enabled on shard %d", e.shard.ID)
	} else {
		minted, err = e.register(ctx, st, p.From, p.Member, p.Amount, b.Slot)
	}
	if err != nil {
		r.Status, r.Reason = StakeCredited, err.Error()
		if err := creditBalance(ctx, st, p.From, p.Amount); err != nil {
			return assetcap.Amount{}, err
		}
	}
	r.Shares = minted
	data, err := json.Marshal(r)
	if err != nil {
		return assetcap.Amount{}, err
	}
	return p.Amount, st.Set(ctx, stakeMessageKey(id), data)
}

func creditBalance(ctx context.Context, st store, a assetcap.Address, x assetcap.Amount) error {
	balance, nonce, err := read(ctx, st, a)
	if err != nil {
		return err
	}
	if balance, err = balance.Add(x); err != nil {
		return fmt.Errorf("inbound stake overflows the sender balance")
	}
	return st.Set(ctx, key(a), encodeAccount(balance, nonce))
}

// Queries.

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

func readCandidates(ctx context.Context, st getter) ([]assetcap.Address, error) {
	list, _, err := st.Get(ctx, candidatesKey)
	if err != nil {
		return nil, err
	}
	if len(list)%32 != 0 {
		return nil, fmt.Errorf("corrupt candidate list")
	}
	out := make([]assetcap.Address, 0, len(list)/32)
	for i := 0; i < len(list); i += 32 {
		out = append(out, assetcap.Address(list[i:i+32]))
	}
	return out, nil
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
	v, ok, err := view.New(s).Get(ctx, stakeMessageKey(id))
	if err != nil || !ok {
		return StakeResult{}, false, err
	}
	var r StakeResult
	if err := json.Unmarshal(v, &r); err != nil {
		return StakeResult{}, false, fmt.Errorf("corrupt stake result: %w", err)
	}
	return r, true, nil
}

// ReadVaultTotal returns Σ B over the shard's vaults.
func ReadVaultTotal(ctx context.Context, s core.StateReader) (assetcap.Amount, error) {
	return readAmount(ctx, view.New(s), vaultTotalKey)
}

// rewardVault adds x to c's vault without minting shares: every holder,
// pending withdrawals included, gains in proportion.
func rewardVault(ctx context.Context, st store, c assetcap.Address, x assetcap.Amount) error {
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
	return st.Set(ctx, vaultKey(c), v.encode())
}

// slashVault takes floor(B·r) from c's vault, computed on the whole balance
// before the penalty, pending withdrawals included; no shares are burned.
func slashVault(ctx context.Context, st store, c assetcap.Address, r assetcap.Ratio) (assetcap.Amount, error) {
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
	if err := addVaultTotal(ctx, st, assetcap.Amount{}, cut); err != nil {
		return assetcap.Amount{}, err
	}
	if err := addFlow(ctx, st, assetcap.Amount{}, cut); err != nil {
		return assetcap.Amount{}, err
	}
	return cut, st.Set(ctx, vaultKey(c), v.encode())
}
