package system

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/lengzhao/GoChainKit/model/execution"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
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

// Vault transaction kinds.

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

func (c *ElectionConfig) Validate() error {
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

func (c *ElectionConfig) Binding() string {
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

// Candidate is the "RegisterCandidate" payload: the member that signs blocks when
// the candidate is elected. Proof is the member key's signature over
// CandidatePayload under CandidateDomain(chain): the block-signing key
// consents to this account, shard, chain and nonce, in addition to the
// account's own transaction signature.
type Candidate struct {
	Member valcap.Member
	Proof  []byte
}

// MaxCandidateProof bounds Proof before any signature suite sees it.
const MaxCandidateProof = 512

func (c *Candidate) clone() *Candidate {
	if c == nil {
		return nil
	}
	out := *c
	out.Member.Key.Bytes = bytes.Clone(c.Member.Key.Bytes)
	out.Proof = bytes.Clone(c.Proof)
	return &out
}

// CandidateDomain is the signing domain of a member's registration consent.
// chain is the shard's genesis binding, as for Domain, so a proof never
// verifies on another shard or platform; the purpose keeps it apart from
// blocks, votes and account transactions signed by the same key.
func CandidateDomain(chain core.ID) signcap.Domain {
	return signcap.Domain{Chain: chain, Purpose: "account/candidate", Version: "1"}
}

// CandidatePayload is what the member key signs: the executing shard, the
// registering account (sha256 of PublicKey), the registration's nonce and
// the member's ID and key. The nonce is consumed by the registration, so a
// proof registers once; a later registration of the same pair needs a new one.
func (t Invocation) CandidatePayload() ([]byte, error) {
	if t.Method != "RegisterCandidate" || t.Args.(*CandidatePayload).Candidate == nil || len(t.PublicKey) != ed25519.PublicKeySize || t.Nonce == 0 {
		return nil, fmt.Errorf("candidate payload needs a candidate registration with its account key and nonce")
	}
	var shard uint64
	if t.Shard != nil {
		shard = *t.Shard
	}
	sender := t.Sender()
	out := append([]byte("gochainkit/candidate/v1\x00"), binary.BigEndian.AppendUint64(nil, shard)...)
	out = append(out, sender[:]...)
	out = binary.BigEndian.AppendUint64(out, t.Nonce)
	return shardcap.AppendMembers(out, []valcap.Member{t.Args.(*CandidatePayload).Candidate.Member}), nil
}

// SignCandidate sets Candidate.Proof with the member's signer. Shard, Nonce
// and PublicKey must be final: the account signature (Sign) comes after and
// covers the proof.
func (t *Invocation) SignCandidate(ctx context.Context, member signcap.Signer, chain core.ID) error {
	if t == nil || member == nil || chain == "" {
		return fmt.Errorf("transaction, member signer and chain required")
	}
	payload, err := t.CandidatePayload()
	if err != nil {
		return err
	}
	key, err := member.PublicKey(ctx)
	if err != nil {
		return err
	}
	m := t.Args.(*CandidatePayload).Candidate.Member.Key
	if key.Algorithm != m.Algorithm || !bytes.Equal(key.Bytes, m.Bytes) {
		return fmt.Errorf("member signer key does not match the registered member key")
	}
	t.Args.(*CandidatePayload).Candidate.Proof, err = member.Sign(ctx, CandidateDomain(chain), payload)
	return err
}

// verifyCandidate checks the member's consent (account.go check).
func (e *Engine) verifyCandidate(ctx context.Context, t Invocation, chain core.ID) error {
	payload, err := t.CandidatePayload()
	if err != nil {
		return err
	}
	m := t.Args.(*CandidatePayload).Candidate.Member
	d := CandidateDomain(chain)
	if err := e.signatures.Verify(ctx, m.Key, d, payload, t.Args.(*CandidatePayload).Candidate.Proof); err != nil {
		return fmt.Errorf("invalid member proof: %w", err)
	}

	return nil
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
	m, err := v.Deposit(x)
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

// register records a candidate and its self-stake. An address registers
// again, and a member ID or key is registered again, only after the former
// candidacy fully exited (exited): nothing of the old vault carries over.
func (e *Engine) register(ctx context.Context, st store, c assetcap.Address, t Invocation, slot uint64) (assetcap.Shares, error) {
	if t.Amount() != e.election().MinSelfStake {
		return assetcap.Shares{}, fmt.Errorf("self-stake %s must equal the registration bond %s", t.Amount(), e.election().MinSelfStake)
	}
	old, again, err := readCandidate(ctx, st, c)
	if err != nil {
		return assetcap.Shares{}, err
	}
	if again {
		if err := exited(ctx, st, c, old); err != nil {
			return assetcap.Shares{}, fmt.Errorf("candidate already registered: %w", err)
		}
	}
	m := t.Args.(*CandidatePayload).Candidate.Member
	for _, k := range memberKeys(m) {
		v, ok, err := st.Get(ctx, k)
		if err != nil {
			return assetcap.Shares{}, err
		}
		if ok && !bytes.Equal(v, c[:]) {
			holder := assetcap.Address(v)
			prev, found, err := readCandidate(ctx, st, holder)
			if err != nil {
				return assetcap.Shares{}, err
			}
			if !found {
				return assetcap.Shares{}, fmt.Errorf("corrupt member index")
			}
			// An index entry is stale once its holder re-registered with
			// another identity; the state has no deletes, so it is overwritten.
			if holds(prev.Member, m) {
				if err := exited(ctx, st, holder, prev); err != nil {
					return assetcap.Shares{}, fmt.Errorf("member ID or key already registered: %w", err)
				}
			}
		}
		if err := st.Set(ctx, k, c[:]); err != nil {
			return assetcap.Shares{}, err
		}
	}
	if err := st.Set(ctx, candidateKey(c), CandidateState{Member: m, Registered: slot}.encode()); err != nil {
		return assetcap.Shares{}, err
	}
	if !again {
		list, _, err := st.Get(ctx, candidatesKey)
		if err != nil {
			return assetcap.Shares{}, err
		}
		if err := st.Set(ctx, candidatesKey, append(bytes.Clone(list), c[:]...)); err != nil {
			return assetcap.Shares{}, err
		}
	}
	return depositInto(ctx, st, c, c, t.Amount())
}

// holds reports whether x and m share the member ID or the key.
func holds(x, m valcap.Member) bool {
	return x.ID == m.ID || x.Key.Algorithm == m.Key.Algorithm && bytes.Equal(x.Key.Bytes, m.Key.Bytes)
}

func memberKeys(m valcap.Member) []string {
	return []string{memberIDKey(m.ID), memberKeyKey(m.Key.Bytes, m.Key.Algorithm)}
}

// exited reports why candidate c (state s) has not fully exited, nil once it
// has: it resigned, its member is neither in the current nor in the locked
// next roster, and its vault is settled, i.e. every holder redeemed every
// share (no active shares, no open withdrawal ticket, no balance). Until
// then the address, member ID and key stay bound to the old candidacy.
func exited(ctx context.Context, st getter, c assetcap.Address, s CandidateState) error {
	if s.Resigned == 0 {
		return fmt.Errorf("candidate %x is standing", c[:8])
	}
	g, err := shardcap.ReadGoverned(ctx, st.Get)
	if err != nil {
		return err
	}
	if inRoster(g, s.Member) {
		return fmt.Errorf("candidate %x is in the current or locked roster", c[:8])
	}
	v, err := readVault(ctx, st, c)
	if err != nil {
		return err
	}
	if !v.Pending.IsZero() {
		return fmt.Errorf("candidate %x vault has %s shares in open withdrawal tickets", c[:8], v.Pending)
	}
	if !v.Total.IsZero() || !v.Balance.IsZero() {
		return fmt.Errorf("candidate %x vault keeps %s active shares and balance %s", c[:8], v.Total, v.Balance)
	}
	return nil
}

// inRoster reports whether m signs in the current or the locked next set.
func inRoster(g shardcap.Governed, m valcap.Member) bool {
	for _, set := range [][]valcap.Member{g.Members, g.Pending} {
		for _, x := range set {
			if holds(x, m) {
				return true
			}
		}
	}
	return false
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
		// depositInto writes nothing when it fails.
		minted, err = depositInto(ctx, st, p.To, p.From, p.Amount)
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
	data, err := json.Marshal(r)
	if err != nil {
		return assetcap.Amount{}, nil, err
	}
	return p.Amount, data, nil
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
	res, ok, err := execution.ReadMessageResult(ctx, s, id)
	v := res.Output
	ok = ok && res.Status == "success" && len(v) > 0
	if err != nil || !ok {
		return StakeResult{}, false, err
	}
	var r StakeResult
	if err := json.Unmarshal(v, &r); err != nil {
		return StakeResult{}, false, fmt.Errorf("corrupt stake result: %w", err)
	}
	return r, r.Status == StakeMinted || r.Status == StakeCredited, nil
}

// ReadVaultTotal returns Σ B over the shard's vaults.
func ReadVaultTotal(ctx context.Context, s core.StateReader) (assetcap.Amount, error) {
	return readAmount(ctx, view.New(s), vaultTotalKey)
}

// slashVault takes floor(B·r) from c's vault, computed on the whole balance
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
	if err := addVaultTotal(ctx, st, assetcap.Amount{}, cut); err != nil {
		return assetcap.Amount{}, err
	}
	if err := addFlow(ctx, st, assetcap.Amount{}, cut); err != nil {
		return assetcap.Amount{}, err
	}
	if err := st.Set(ctx, vaultKey(c), v.encode()); err != nil {
		return assetcap.Amount{}, err
	}
	return cut, e.updateRanking(ctx, st, c)
}
