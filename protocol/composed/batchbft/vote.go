// Package batchbft protects the votes of one fixed-committee checkpoint.
// Batch connects a journal to a validated PoA ledger. The host runs timers.
package batchbft

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"

	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
)

const (
	Members = 21
	Quorum  = 15
)

type Checkpoint struct {
	Version  string
	Platform [32]byte
	Shard    uint64
	Chain    core.ID
	Term     uint64
	F        uint64
	Anchor   core.ID
	H        uint64
}

type Phase uint8

const (
	Proposal Phase = iota + 1
	Prevote
	Precommit
	Closed // no further signatures in this round
)

type Position struct {
	Round uint64
	Phase Phase
}

type Ballot struct {
	Position
	Member uint8   // index in the authorized ordered set
	Value  core.ID // empty means nil
}

type Vote struct {
	Ballot
	Signature string // opaque bytes
}

type Verifier interface {
	signer.Verifier
	signer.KeyValidator
}

type Committee struct {
	schedule schedule
	point    Checkpoint
	id       [32]byte
	keys     [Members]signer.PublicKey
	verify   Verifier
}

// NewCommittee retains the original standalone 24/240 schedule. Configured
// chains use the schedule bound to their choice and layout.
func NewCommittee(p Checkpoint, set validator.Set, v Verifier) (*Committee, error) {
	s := schedule{ChoiceConfig: ChoiceConfig{CheckpointSlots: 24, TermSlots: 240}}
	if strings.HasPrefix(p.Version, "batchbft/") {
		if p.Version != s.version(0) {
			s.handoff = 120
		}
		if p.Version != s.version(p.F) {
			return nil, errors.New("BatchBFT checkpoint requires matching timing")
		}
	}
	return s.newCommittee(p, set, v)
}

// NewCommitteeWithTiming uses the trusted platform timing, layout delay and
// shard activation mode. The set must come from the executed F state.
func NewCommitteeWithTiming(p Checkpoint, set validator.Set, v Verifier, cfg ChoiceConfig, delay uint64, dynamic bool) (*Committee, error) {
	if err := cfg.Validate(delay); err != nil {
		return nil, err
	}
	s := schedule{ChoiceConfig: cfg}
	if dynamic {
		s.handoff = 2 * delay
	}
	if p.Version != s.version(p.F) || p.Term != (p.F+1)/cfg.TermSlots {
		return nil, errors.New("BatchBFT checkpoint schedule mismatch")
	}
	return s.newCommittee(p, set, v)
}

func (s schedule) newCommittee(p Checkpoint, set validator.Set, v Verifier) (*Committee, error) {
	h, valid := s.next(p.F)
	if p.Version == "" || p.Platform == [32]byte{} || p.Shard == 0 || p.Chain == "" || p.Anchor == "" ||
		!valid || h != p.H || (s.handoff != 0 && p.Version != s.version(p.F)) {
		return nil, errors.New("invalid BatchBFT checkpoint")
	}
	if v == nil || set.Anchor != p.Anchor || set.ID == "" || len(set.Members) != Members {
		return nil, errors.New("invalid BatchBFT authority")
	}
	c := &Committee{schedule: s, point: p, verify: v}
	ids := map[core.ID]bool{}
	keys := map[string]bool{}
	for i, m := range set.Members {
		if m.ID == "" || ids[m.ID] || len(m.Key.Bytes) == 0 || m.Key.Algorithm == "" || keys[string(m.Key.Bytes)] {
			return nil, errors.New("empty or duplicate BatchBFT member or key")
		}
		if err := v.ValidatePublicKey(m.Key); err != nil {
			return nil, err
		}
		ids[m.ID], keys[string(m.Key.Bytes)] = true, true
		c.keys[i] = signer.PublicKey{Algorithm: m.Key.Algorithm, Bytes: bytes.Clone(m.Key.Bytes)}
	}
	raw, err := wirecodec.Marshal(struct {
		Point Checkpoint
		Set   validator.Set
	}{p, set})
	if err != nil {
		return nil, err
	}
	c.id = sha256.Sum256(raw)
	return c, nil
}

func (c *Committee) Proposer(round uint64) uint8 {
	return uint8((c.point.H/c.schedule.CheckpointSlots%Members + round%Members) % Members)
}

func (c *Committee) message(b Ballot) (signer.Domain, []byte, error) {
	var d signer.Domain
	if b.Member >= Members || b.Phase < Proposal || b.Phase > Precommit ||
		(b.Phase == Proposal && (b.Member != c.Proposer(b.Round) || b.Value == "")) {
		return d, nil, errors.New("invalid BatchBFT ballot")
	}
	d = signer.Domain{Chain: c.point.Chain, Purpose: [...]string{"", "batchbft/proposal", "batchbft/prevote", "batchbft/precommit"}[b.Phase], Version: "1"}
	raw, err := wirecodec.Marshal(struct {
		Instance [32]byte
		Ballot   Ballot
	}{c.id, b})
	return d, raw, err
}

func (c *Committee) Verify(ctx context.Context, v Vote) error {
	d, raw, err := c.message(v.Ballot)
	if err != nil {
		return err
	}
	return c.verify.Verify(ctx, c.keys[v.Member], d, raw, []byte(v.Signature))
}

// Proof has no separately trusted round, value or membership metadata.
// VerifyProof checks every signature, including any beyond the threshold.
type Proof []Vote

func (c *Committee) VerifyProof(ctx context.Context, p Proof) error {
	if len(p) < Quorum || len(p) > Members {
		return errors.New("invalid BatchBFT proof size")
	}
	first := p[0]
	if first.Phase != Prevote && (first.Phase != Precommit || first.Value == "") {
		return errors.New("expected POL or concrete decision")
	}
	var seen [Members]bool
	for i, v := range p {
		if v.Position != first.Position || v.Value != first.Value || v.Member >= Members || seen[v.Member] {
			return fmt.Errorf("mixed or duplicate BatchBFT vote at %d", i)
		}
		if err := c.Verify(ctx, v); err != nil {
			return err
		}
		seen[v.Member] = true
	}
	return nil
}
