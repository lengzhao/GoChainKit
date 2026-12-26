package batchbft

import (
	"context"
	"errors"
	"math"

	"github.com/lengzhao/GoChainKit/core"
)

// HistoryVerifier must execute the complete F+1..H history against the trusted
// anchor, including neighbor and producer checks. Return the actual H ID and
// normal block count. It must also work during local replay without networking.
type HistoryVerifier interface {
	VerifyHistory(context.Context, Checkpoint, []byte) (core.ID, uint64, error)
}

type history struct {
	body  string
	score uint64
}

type Evidence struct {
	Round uint64
	Value core.ID // empty for absent lock, valid value or decision
}

type Status struct {
	Floor                           Position // earliest signable position, including skipped steps
	Pending                         Ballot   // Phase == 0 if no unfinished signing intent
	Proposal, Best                  core.ID
	Lock, Valid, Decision, Conflict Evidence
	Installed                       bool // local verified history and certificate only
}

type row struct {
	byMember     [Members]map[core.ID]Vote
	participants int
	proposal     core.ID // first valid proposal, possibly received before entering this round
}

func (r *row) proof(id core.ID) Proof {
	var p Proof
	if r != nil {
		for _, values := range r.byMember {
			if v, ok := values[id]; ok {
				p = append(p, v)
			}
		}
	}
	if len(p) < Quorum {
		return nil
	}
	return p
}

type state struct {
	Status
	rows                    map[Position]*row
	histories               map[core.ID]history
	trialData               map[core.ID][]byte
	trialBlocks, trialBytes int
	signed                  []Vote
	relay                   []Vote // stable paging order, rebuilt by journal replay
}

func (s *state) advance(p Position) {
	if p.Round < s.Floor.Round || p.Round == s.Floor.Round && p.Phase <= s.Floor.Phase {
		return
	}
	if p.Round > s.Floor.Round {
		s.Proposal = ""
		if r := s.rows[Position{p.Round, Proposal}]; r != nil {
			s.Proposal = r.proposal
		}
	}
	s.Floor = p
	s.Pending = Ballot{}
}

func (s *state) known(v Vote) bool {
	r := s.rows[v.Position]
	if r == nil {
		return false
	}
	_, ok := r.byMember[v.Member][v.Value]
	return ok
}

// Retain equivocations by value. One identity contributes at most once
// to participation and at most once to any particular proof.
func (s *state) receive(v Vote) {
	if s.known(v) {
		return
	}
	r := s.rows[v.Position]
	if r == nil {
		r = &row{}
		s.rows[v.Position] = r
	}
	if r.byMember[v.Member] == nil {
		r.byMember[v.Member] = map[core.ID]Vote{}
		r.participants++
	}
	r.byMember[v.Member][v.Value] = v
	s.relay = append(s.relay, v)
	if v.Phase == Proposal {
		if r.proposal == "" {
			r.proposal = v.Value
		}
		if v.Round == s.Floor.Round {
			s.Proposal = r.proposal
		}
		return
	}
	if r.participants < Quorum {
		return
	}
	if s.Decision.Value == "" {
		if v.Round > s.Floor.Round {
			s.advance(Position{v.Round, Proposal})
		}
		if v.Phase == Precommit {
			s.advance(Position{v.Round, Closed})
		}
	}
	if len(r.proof(v.Value)) != Quorum {
		return
	}
	e := Evidence{v.Round, v.Value}
	if v.Phase == Precommit {
		if v.Value == "" {
			return
		}
		if s.Decision.Value == "" {
			s.Decision = e
			s.Pending = Ballot{}
		} else if s.Decision.Value != v.Value {
			s.Conflict = e
		}
		return
	}
	if s.Decision.Value != "" {
		return
	}
	if v.Value != "" && (s.Valid.Value == "" || v.Round > s.Valid.Round) {
		s.Valid = e
	}
	if s.Lock.Value != "" && v.Round > s.Lock.Round && v.Value != s.Lock.Value {
		s.Lock = Evidence{}
	}
}

// Once this round's precommit is fixed, any of the proposal, verified
// history or POL can arrive last. Use the same match as a fresh precommit,
// but never change the original vote, intent or signing floor.
func (s *state) reconcileLock() {
	if s.Decision.Value != "" || (s.Floor.Phase != Closed && s.Pending.Phase != Precommit) {
		return
	}
	if id := s.precommit(s.Floor.Round); id != "" {
		s.Lock = Evidence{s.Floor.Round, id}
	}
}

func (s *state) matches(id core.ID) bool {
	_, ok := s.histories[id]
	return ok && (id == s.Proposal || id == s.Lock.Value)
}

func (s *state) prior(id core.ID) bool {
	for pos, r := range s.rows {
		if pos.Phase == Prevote && pos.Round < s.Floor.Round && r.proof(id) != nil {
			return true
		}
	}
	return false
}

func (s *state) prevote() core.ID {
	if s.Lock.Value != "" {
		return s.Lock.Value
	}
	h, ok := s.histories[s.Proposal]
	if !ok || h.score < s.histories[s.Best].score && !s.prior(s.Proposal) {
		return ""
	}
	return s.Proposal
}

// reserve runs before touching the signing key. Even an uncompleted intent
// fixes the value at its position and persists any new lock.
func (s *state) reserve(b Ballot) error {
	if s.Decision.Value != "" || b.Round != s.Floor.Round || b.Phase < s.Floor.Phase ||
		s.Pending.Phase != 0 && b.Position == s.Pending.Position {
		return errors.New("BatchBFT signing position unavailable")
	}
	switch b.Phase {
	case Proposal:
		if s.Proposal != "" && b.Value != s.Proposal {
			return errors.New("conflicting proposal")
		}
	case Prevote:
		if b.Value != s.prevote() {
			return errors.New("prevote violates lock or validated proposal")
		}
	case Precommit:
		r := s.rows[Position{b.Round, Prevote}]
		if r == nil || r.participants < Quorum {
			return errors.New("insufficient prevote participation")
		}
		expected := s.precommit(b.Round)
		if b.Value != expected {
			return errors.New("precommit violates POL or history")
		}
		if expected != "" {
			s.Lock = Evidence{b.Round, expected}
		}
	default:
		return errors.New("invalid signing phase")
	}
	s.advance(b.Position)
	s.Pending = b
	return nil
}

func (s *state) expire(round uint64) error {
	r := s.rows[Position{round, Precommit}]
	if s.Decision.Value != "" || round != s.Floor.Round || round == math.MaxUint64 || r == nil || r.participants < Quorum {
		return errors.New("cannot expire BatchBFT round")
	}
	s.advance(Position{round + 1, Proposal})
	return nil
}

func (s *state) precommit(round uint64) core.ID {
	r := s.rows[Position{round, Prevote}]
	for _, id := range []core.ID{s.Lock.Value, s.Proposal} {
		if s.matches(id) && r.proof(id) != nil {
			return id
		}
	}
	return ""
}
