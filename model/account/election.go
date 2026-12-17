package account

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"slices"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/internal/view"
)

// Term elections (docs/sharding/validator-election.md §2, §5).
//
// Local height h is local slot h. Term n covers heights [n·L, (n+1)·L) for
// L = TermSlots; term 0 is the genesis set. The first block at or after the
// midpoint n·L + L/2 locks term n+1 before its own credits and transactions,
// from the state after the previous slot: standing candidates whose own
// active shares are worth at least MinSelfStake rank by W = floor(V·F/D),
// ties by address bytes. The first Seats become the set taking over at
// height (n+1)·L through the governed member state (shardcap.PendingKey);
// the rest are reserves in order. Unbonding after the lock never rewrites
// the locked set.
//
// Duty applies while a governed set is active (never under the genesis set):
// on a normal block the producing candidate's factor F recovers by
// DutyRecover up to D and its vault receives Reward (no shares minted). An
// empty block counts one absence for the member the schedule assigned to its
// slot: F becomes floor(F·DutyDecay) and, when the consecutive absences reach
// a penalty tier, the vault loses that share of its whole balance once per
// run of absences. All of it is execution state, so a replayed or reorganized
// branch reproduces exactly its own rewards and penalties.

// DutyBase is D, the fixed-point base of the duty factor.
const DutyBase = 10_000

// Penalty takes Ratio of a vault when an absence run reaches Streak.
type Penalty struct {
	Streak uint64         `json:"streak"`
	Ratio  assetcap.Ratio `json:"ratio"`
}

// ElectionRewards are the reward and duty parameters; zero values disable
// each rule. They are not final (validator-election.md §7).
type ElectionRewards struct {
	// Reward is credited to the producer's vault for every normal block of
	// an elected term; the currency is newly issued (ElectionFlow.Rewarded).
	Reward assetcap.Amount `json:"reward,omitempty"`
	// DutyDecay multiplies F on every absence (e.g. 95/100).
	DutyDecay assetcap.Ratio `json:"dutyDecay,omitempty"`
	// DutyRecover is added to F on every normal block (e.g. 100 = 1%).
	DutyRecover uint64 `json:"dutyRecover,omitempty"`
	// Penalties in increasing Streak order; taken currency is removed from
	// supply (ElectionFlow.Slashed).
	Penalties []Penalty `json:"penalties,omitempty"`
}

func (r ElectionRewards) validate() error {
	if r.DutyDecay != (assetcap.Ratio{}) && (r.DutyDecay.Den == 0 || r.DutyDecay.Num > r.DutyDecay.Den) {
		return fmt.Errorf("duty decay must be a ratio in [0, 1]")
	}
	if r.DutyRecover > DutyBase {
		return fmt.Errorf("duty recovery above %d", DutyBase)
	}
	if len(r.Penalties) > 8 {
		return fmt.Errorf("at most 8 penalty tiers")
	}
	for i, p := range r.Penalties {
		if p.Streak == 0 || i > 0 && p.Streak <= r.Penalties[i-1].Streak || p.Ratio.Den == 0 || p.Ratio.Num > p.Ratio.Den {
			return fmt.Errorf("penalty tiers need increasing positive streaks and ratios in [0, 1]")
		}
	}
	return nil
}

// Term snapshot outcomes.
const (
	TermElected      = "elected"      // Members take over at Start
	TermInsufficient = "insufficient" // fewer eligible candidates than seats: the current set continues
	TermDeferred     = "deferred"     // a parent's emergency change is pending: the current set continues
)

// Ranked is one eligible candidate with its election basis.
type Ranked struct {
	Candidate assetcap.Address `json:"candidate"`
	Member    valcap.Member    `json:"member"`
	Stake     assetcap.Amount  `json:"stake"`  // V
	Duty      uint64           `json:"duty"`   // F
	Weight    assetcap.Amount  `json:"weight"` // W
}

// TermSnapshot is the locked result for one term.
type TermSnapshot struct {
	Term     uint64   `json:"term"`
	LockedAt uint64   `json:"lockedAt"` // local height of the locking block
	Start    uint64   `json:"start"`    // local height the term begins
	Status   string   `json:"status"`
	Epoch    uint64   `json:"epoch,omitempty"` // governed epoch of an elected set
	Members  []Ranked `json:"members,omitempty"`
	Reserves []Ranked `json:"reserves,omitempty"`
}

// Duty is a candidate's duty record.
type Duty struct {
	Factor uint64 `json:"factor"` // F, 0..DutyBase
	Streak uint64 `json:"streak"` // consecutive absences
	// RunStart is the local height of the run's first absence; Tiers marks
	// the penalty tiers the run already triggered.
	RunStart uint64 `json:"runStart,omitempty"`
	Tiers    uint8  `json:"tiers,omitempty"`
}

// PenaltyEvent records one penalty, keyed by candidate, run and tier.
type PenaltyEvent struct {
	Term   uint64          `json:"term"`
	Height uint64          `json:"height"`
	Streak uint64          `json:"streak"`
	Amount assetcap.Amount `json:"amount"`
}

func termKey(n uint64) string           { return seqKey("shard/elect/term/", n) }
func dutyKey(c assetcap.Address) string { return "shard/elect/duty/" + string(c[:]) }
func penaltyKey(c assetcap.Address, run uint64, tier int) string {
	return "shard/elect/penalty/" + string(c[:]) + string(binary.BigEndian.AppendUint64(nil, run)) + string([]byte{byte(tier)})
}

func readDuty(ctx context.Context, st getter, c assetcap.Address) (Duty, error) {
	v, ok, err := st.Get(ctx, dutyKey(c))
	if err != nil {
		return Duty{}, err
	}
	if !ok {
		return Duty{Factor: DutyBase}, nil
	}
	if len(v) != 25 {
		return Duty{}, fmt.Errorf("corrupt duty record")
	}
	return Duty{Factor: binary.BigEndian.Uint64(v), Streak: binary.BigEndian.Uint64(v[8:]), RunStart: binary.BigEndian.Uint64(v[16:]), Tiers: v[24]}, nil
}
func setDuty(ctx context.Context, st store, c assetcap.Address, d Duty) error {
	v := binary.BigEndian.AppendUint64(nil, d.Factor)
	v = binary.BigEndian.AppendUint64(v, d.Streak)
	v = binary.BigEndian.AppendUint64(v, d.RunStart)
	return st.Set(ctx, dutyKey(c), append(v, d.Tiers))
}

// candidateOf maps a member ID to its registered candidate.
func candidateOf(ctx context.Context, st getter, id []byte) (assetcap.Address, bool, error) {
	v, ok, err := st.Get(ctx, memberIDKey(core.ID(id)))
	if err != nil || !ok {
		return assetcap.Address{}, false, err
	}
	if len(v) != 32 {
		return assetcap.Address{}, false, fmt.Errorf("corrupt member index")
	}
	return assetcap.Address(v), true, nil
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
	return e.duty(ctx, st, b, h, term)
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
		s.Status, s.Reserves = TermInsufficient, ranked
	} else {
		s.Members, s.Reserves = ranked[:seats], ranked[seats:]
		g, err := shardcap.ReadGoverned(ctx, st.Get)
		if err != nil {
			return err
		}
		if g.Pending != nil {
			s.Status = TermDeferred
		} else {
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
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return st.Set(ctx, termKey(n), data)
}

// rank orders the eligible candidates by weight.
func (e *Engine) rank(ctx context.Context, st store) ([]Ranked, error) {
	cfg := e.election()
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
		own, err := readShares(ctx, st, holdingKey(c, c))
		if err != nil {
			return nil, err
		}
		self, err := v.Value(own)
		if err != nil {
			return nil, err
		}
		if self.Less(cfg.MinSelfStake) {
			continue
		}
		stake, err := v.Effective()
		if err != nil {
			return nil, err
		}
		d, err := readDuty(ctx, st, c)
		if err != nil {
			return nil, err
		}
		w, err := assetcap.MulDiv(stake, assetcap.Units(d.Factor), assetcap.Units(DutyBase))
		if err != nil {
			return nil, err
		}
		if w.IsZero() {
			continue
		}
		out = append(out, Ranked{Candidate: c, Member: cs.Member, Stake: stake, Duty: d.Factor, Weight: w})
	}
	slices.SortFunc(out, func(a, b Ranked) int {
		if c := b.Weight.Cmp(a.Weight); c != 0 {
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
func (e *Engine) duty(ctx context.Context, st store, b *shardcap.Block, h, term uint64) error {
	r := e.election().Rewards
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
	d, err := readDuty(ctx, st, c)
	if err != nil {
		return err
	}
	if !b.Empty {
		d.Factor = min(DutyBase, d.Factor+r.DutyRecover)
		d.Streak, d.RunStart, d.Tiers = 0, 0, 0
		if !r.Reward.IsZero() {
			if v, err := readVault(ctx, st, c); err != nil {
				return err
			} else if !v.Total.IsZero() {
				if err := rewardVault(ctx, st, c, r.Reward); err != nil {
					return err
				}
			}
		}
		return setDuty(ctx, st, c, d)
	}
	if r.DutyDecay != (assetcap.Ratio{}) {
		f, err := r.DutyDecay.Apply(assetcap.Units(d.Factor))
		if err != nil {
			return err
		}
		d.Factor, _ = f.Uint64()
	}
	if d.Streak == 0 {
		d.RunStart = h
	}
	d.Streak++
	for i, p := range r.Penalties {
		if d.Streak < p.Streak || d.Tiers&(1<<i) != 0 {
			continue
		}
		d.Tiers |= 1 << i
		k := penaltyKey(c, d.RunStart, i)
		if _, done, err := st.Get(ctx, k); err != nil {
			return err
		} else if done {
			continue
		}
		cut, err := slashVault(ctx, st, c, p.Ratio)
		if err != nil {
			return err
		}
		ev, err := json.Marshal(PenaltyEvent{Term: term, Height: h, Streak: d.Streak, Amount: cut})
		if err != nil {
			return err
		}
		if err := st.Set(ctx, k, ev); err != nil {
			return err
		}
	}
	return setDuty(ctx, st, c, d)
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

// ReadDuty returns candidate c's duty record.
func ReadDuty(ctx context.Context, s core.StateReader, c assetcap.Address) (Duty, error) {
	return readDuty(ctx, view.New(s), c)
}

// ReadPenalty returns the penalty of candidate c's absence run starting at
// height run for tier.
func ReadPenalty(ctx context.Context, s core.StateReader, c assetcap.Address, run uint64, tier int) (PenaltyEvent, bool, error) {
	v, ok, err := view.New(s).Get(ctx, penaltyKey(c, run, tier))
	if err != nil || !ok {
		return PenaltyEvent{}, false, err
	}
	var p PenaltyEvent
	return p, true, json.Unmarshal(v, &p)
}
