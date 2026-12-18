package account

import (
	"bytes"
	"context"

	"encoding/json"
	"fmt"
	"slices"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// On the local midpoint block the voting contract ranks the previous
// state by active stake. Every block, including an empty one, executes
// this step. The selected roster takes effect at the next term height.
// Neither certificates nor the parent's votes can change that schedule.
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

func termKey(n uint64) string { return seqKey("shard/elect/term/", n) }

// candidateOf maps a member ID to its registered candidate.
func candidateOf(ctx context.Context, st getter, id []byte) (assetcap.Address, bool, error) {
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
	if h >= term*cfg.TermSlots+cfg.TermSlots/2 {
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
	ranked, err := e.rank(ctx, st)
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
		// Only this contract writes the next roster, even on empty blocks.
		if g.Pending != nil {
			return fmt.Errorf("unexpected unactivated term at height %d", h)
		}
		s.Epoch = g.LastEpoch() + 1
		ms := make([]valcap.Member, len(s.Members))
		for i, r := range s.Members {
			ms[i] = r.Member
		}
		if err := shardcap.CheckMembers(ms); err != nil {
			return err // registration keeps IDs and keys unique
		}
		if err := st.Set(ctx, shardcap.PendingKey, shardcap.EncodePending(s.Epoch, start, ms)); err != nil {
			return err
		}
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return st.Set(ctx, termKey(n), data)
}

// rank orders the eligible candidates by effective stake.
func (e *Engine) rank(ctx context.Context, st store) ([]Ranked, error) {
	cands, err := readCandidates(ctx, st)
	if err != nil {
		return nil, err
	}
	var out []Ranked
	for _, c := range cands {
		cs, _, err := readCandidate(ctx, st, c)
		if err != nil {
			return nil, err
		}
		if cs.Resigned != 0 {
			continue
		}
		v, err := readVault(ctx, st, c)
		if err != nil {
			return nil, err
		}
		// Registration shares cannot leave a standing vault. A loss
		// reduces its value directly, without a second ranking penalty.
		stake, err := v.Effective()
		if err != nil {
			return nil, err
		}
		if !stake.IsZero() {
			out = append(out, Ranked{Candidate: c, Member: cs.Member, Stake: stake})
		}
	}
	slices.SortFunc(out, func(a, b Ranked) int {
		if c := b.Stake.Cmp(a.Stake); c != 0 {
			return c
		}
		return bytes.Compare(a.Candidate[:], b.Candidate[:])
	})
	return out, nil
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
	if b.Empty {
		member = []byte(ms[proposerIndex(h, b.View, len(ms))].ID)
	}
	if len(member) == 0 {
		return nil // a draft without producer
	}
	c, ok, err := candidateOf(ctx, st, member)
	if err != nil || !ok {
		return err // members that are not candidates have no vault
	}
	if b.Empty {
		_, err = slashVault(ctx, st, c, assetcap.Ratio{Num: cfg.AbsencePPM, Den: 1_000_000})
		return err
	}
	if cfg.Reward.IsZero() {
		return nil
	}
	return rewardVault(ctx, st, c, cfg.Reward)
}

// ReadTerm returns the locked snapshot of term n.
func ReadTerm(ctx context.Context, s core.StateReader, n uint64) (TermSnapshot, bool, error) {
	v, ok, err := view.New(s).Get(ctx, termKey(n))
	if err != nil || !ok {
		return TermSnapshot{}, false, err
	}
	var t TermSnapshot
	if err := json.Unmarshal(v, &t); err != nil {
		return TermSnapshot{}, false, fmt.Errorf("corrupt term snapshot: %w", err)
	}
	return t, true, nil
}
