// Package c1 protects the votes of one fixed-committee checkpoint.
// Batch connects a journal to a validated PoA ledger. The host runs timers.
package c1

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"

	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
)

const (
	Members  = 21
	Quorum   = 15
	interval = 24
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
	point  Checkpoint
	id     [32]byte
	keys   [Members]signer.PublicKey
	verify Verifier
}

// NewCommittee takes the trusted At(F+1) set from the executed F state.
// Neither the peer nor a certificate supplies the authorization snapshot.
func NewCommittee(p Checkpoint, set validator.Set, v Verifier) (*Committee, error) {
	dynamic := p.dynamic()
	h, valid := nextCheckpoint(p.F, dynamic)
	if p.Version == "" || p.Platform == [32]byte{} || p.Shard == 0 || p.Chain == "" || p.Anchor == "" ||
		!valid || h != p.H || (dynamic && p.Version != checkpointVersion(p.F, true)) {
		return nil, errors.New("invalid C1 checkpoint")
	}
	if v == nil || set.Anchor != p.Anchor || set.ID == "" || len(set.Members) != Members {
		return nil, errors.New("invalid C1 authority")
	}
	c := &Committee{point: p, verify: v}
	ids := map[core.ID]bool{}
	keys := map[string]bool{}
	for i, m := range set.Members {
		if m.ID == "" || ids[m.ID] || len(m.Key.Bytes) == 0 || m.Key.Algorithm == "" || keys[string(m.Key.Bytes)] {
			return nil, errors.New("empty or duplicate C1 member or key")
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
	return uint8((c.point.H/interval%Members + round%Members) % Members)
}

func (c *Committee) message(b Ballot) (signer.Domain, []byte, error) {
	var d signer.Domain
	if b.Member >= Members || b.Phase < Proposal || b.Phase > Precommit ||
		(b.Phase == Proposal && (b.Member != c.Proposer(b.Round) || b.Value == "")) {
		return d, nil, errors.New("invalid C1 ballot")
	}
	d = signer.Domain{Chain: c.point.Chain, Purpose: [...]string{"", "c1/proposal", "c1/prevote", "c1/precommit"}[b.Phase], Version: "1"}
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
		return errors.New("invalid C1 proof size")
	}
	first := p[0]
	if first.Phase != Prevote && (first.Phase != Precommit || first.Value == "") {
		return errors.New("expected POL or concrete decision")
	}
	var seen [Members]bool
	for i, v := range p {
		if v.Position != first.Position || v.Value != first.Value || v.Member >= Members || seen[v.Member] {
			return fmt.Errorf("mixed or duplicate C1 vote at %d", i)
		}
		if err := c.Verify(ctx, v); err != nil {
			return err
		}
		seen[v.Member] = true
	}
	return nil
}
