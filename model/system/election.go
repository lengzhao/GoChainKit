package system

import (
	"context"
	"crypto/sha256"
	"fmt"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// On the local midpoint block the voting contract copies the live
// ranking from the parent state. Every block, including a placeholder, executes
// this step. The selected roster takes effect at the next term height.
// The term schedule is independent of finality certificates.
// Term snapshot outcomes.
const (
	TermElected      = "elected"      // Members take over at Start
	TermInsufficient = "insufficient" // fewer eligible candidates than seats: the current set continues
)

// Ranked is one eligible candidate with its election basis.
type Ranked struct {
	Candidate assetcap.Address `json:"candidate"`
	Member    valcap.Member    `json:"member"`
	Stake     assetcap.Amount  `json:"stake"` // V
}

// TermSnapshot is the locked result for one term.
type TermSnapshot struct {
	Term     uint64   `json:"term"`
	LockedAt uint64   `json:"lockedAt"` // local height of the locking block
	Start    uint64   `json:"start"`    // local height the term begins
	Status   string   `json:"status"`
	Epoch    uint64   `json:"epoch,omitempty"` // governed epoch of an elected set
	Members  []Ranked `json:"members,omitempty"`
}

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
	if c.TermSlots < 2 || c.Seats == 0 || c.Seats > shardcap.MaxCommitteeMembers || c.MinSelfStake.IsZero() {
		return fmt.Errorf("election needs termSlots >= 2, 1..%d seats and a positive minSelfStake", shardcap.MaxCommitteeMembers)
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
	data, _ := wirecodec.Marshal(c)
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

func termKey(n uint64) string { return seqKey("shard/elect/term/", n) }

// candidateOf maps a member ID to its registered candidate.
func CandidateOf(ctx context.Context, st getter, id []byte) (assetcap.Address, bool, error) {
	v, ok, err := st.Get(ctx, memberIDKey(core.ID(id)))
	if err != nil || !ok {
		return assetcap.Address{}, false, err
	}
	if len(v) != 32 {
		return assetcap.Address{}, false, fmt.Errorf("corrupt member index")
	}
	c := assetcap.Address(v)
	// A candidate that re-registered with another identity leaves a stale
	// entry behind (register); it no longer answers for this member.
	cs, ok, err := readCandidate(ctx, st, c)
	if err != nil || !ok || cs.Member.ID != core.ID(id) {
		return assetcap.Address{}, false, err
	}
	return c, true, nil
}

// termStep runs the election and duty rules of block b at local height h,
// before the block's credits and transactions.
func (e *Engine) termStep(ctx context.Context, st store, b *shardcap.Block) error {
	cfg := e.election()
	if cfg == nil || b == nil {
		return nil
	}
	h := b.Slot - activation(b)
	if h == 0 {
		return nil
	}
	term := h / cfg.TermSlots
	if h%cfg.TermSlots >= cfg.TermSlots/2 {
		if _, done, err := st.Get(ctx, termKey(term+1)); err != nil {
			return err
		} else if !done {
			if err := e.lock(ctx, st, term+1, h); err != nil {
				return err
			}
		}
	}
	return e.duty(ctx, st, b, h)
}

// lock elects term n at local height h.
func (e *Engine) lock(ctx context.Context, st store, n, h uint64) error {
	cfg := e.election()
	start := n * cfg.TermSlots
	if start/cfg.TermSlots != n {
		return fmt.Errorf("term %d start overflows", n)
	}
	ranked, err := readRanking(ctx, st)
	if err != nil {
		return err
	}
	s := TermSnapshot{Term: n, LockedAt: h, Start: start, Status: TermElected}
	seats := int(cfg.Seats)
	if len(ranked) < seats {
		s.Status = TermInsufficient
	} else {
		s.Members = ranked[:seats]
		g, err := shardcap.ReadGoverned(ctx, st.Get)
		if err != nil {
			return err
		}
		// The previous term's pending set was promoted at its first height.
		// Only this contract writes the next roster, even on placeholder blocks.
		if g.Pending != nil {
			return fmt.Errorf("unexpected unactivated term at height %d", h)
		}
		s.Epoch = g.LastEpoch() + 1
		ms := make([]valcap.Member, len(s.Members))
		for i, r := range s.Members {
			ms[i] = r.Member
		}
		if err := shardcap.CheckCommittee(ms); err != nil {
			return err // registration keeps IDs and keys unique
		}
		if err := st.Set(ctx, shardcap.PendingKey, shardcap.EncodePending(s.Epoch, start, ms)); err != nil {
			return err
		}
	}
	data, err := wirecodec.Marshal(s)
	if err != nil {
		return err
	}
	return st.Set(ctx, termKey(n), data)
}

// proposerIndex is the PoA schedule (protocol/composed/poa.Proposer).
func proposerIndex(height, view uint64, n int) int {
	return int(((height-1)%uint64(n) + view%uint64(n)) % uint64(n))
}

// duty applies the reward or absence of block b at local height h.
func (e *Engine) duty(ctx context.Context, st store, b *shardcap.Block, h uint64) error {
	cfg := e.election()
	g, err := shardcap.ReadGoverned(ctx, st.Get)
	if err != nil {
		return err
	}
	_, ms := g.At(h)
	if len(ms) == 0 {
		return nil // genesis set: neither rewards nor duty before the first governed term
	}
	member := b.Producer
	if b.Placeholder || b.Layout != nil {
		member = []byte(ms[proposerIndex(h, b.View, len(ms))].ID)
	}
	if len(member) == 0 {
		return nil // a draft without producer
	}
	c, ok, err := CandidateOf(ctx, st, member)
	if err != nil || !ok {
		return err // members that are not candidates have no vault
	}
	if b.Placeholder {
		_, err = e.SlashVault(ctx, st, c, assetcap.Ratio{Num: cfg.AbsencePPM, Den: 1_000_000})
		return err
	}
	if cfg.Reward.IsZero() {
		return nil
	}
	return e.RewardVault(ctx, st, c, cfg.Reward)
}

// ReadTerm returns the locked snapshot of term n.
func ReadTerm(ctx context.Context, s core.StateReader, n uint64) (TermSnapshot, bool, error) {
	v, ok, err := view.New(s).Get(ctx, termKey(n))
	if err != nil || !ok {
		return TermSnapshot{}, false, err
	}
	var t TermSnapshot
	if err := wirecodec.Unmarshal(v, &t); err != nil {
		return TermSnapshot{}, false, fmt.Errorf("corrupt term snapshot: %w", err)
	}
	return t, true, nil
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

// ReadGoverned returns the shard's governed member state.
func ReadGoverned(ctx context.Context, s core.StateReader) (shardcap.Governed, error) {
	return shardcap.ReadGoverned(ctx, view.New(s).Get)
}

// activation is the global slot at which the executing shard started: the
// boundary between global slots and local heights of member changes.
func activation(b *shardcap.Block) uint64 { return b.Layout.Start(b.Layout.Shard) }
