package poa

// S5.5 experiment (not the default protocol): re-verifiable finality of a
// non-voting shard for its children.
//
// Under S5x a non-root shard X does not vote. Its block b is final when b and
// its descendants carry Majority distinct signers and the parent's finalized
// chain references b at slot(b)+K (SupportFinality). X's headers carry no
// finality, so X's own children cannot see it. A FinalityProof carries it
// down without any new trust: one segment of raw headers per level, from the
// claimed block up to the root, each verified with the same neighbor header
// verifier (member keys and genesis from the platform manifest):
//
//   - a non-root segment shows the subject block with Majority distinct
//     verified signers on it and its descendants, and fixes the next
//     subject: the parent's block at slot+K, which must reference it;
//   - the root segment shows the subject on a chain whose block-signature
//     votes (BlockVotes) reach a commit quorum for a target T at or above
//     the subject, the tally recounted from a verified round start.
//
// Headers[0] of a segment is only hash-bound (its successor names it as
// parent); every later header is verified against its predecessor. Missing
// headers, a splice of two forks (parent or reference mismatch), forged
// signatures or tallies, and too few signers or commits are all rejected.

import (
	"context"
	"errors"
	"fmt"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// ProofSegment is a run of consecutive raw neighbor headers of one shard.
type ProofSegment struct {
	Shard   uint32
	Headers [][]byte
}

// FinalityProof proves a block final: Segments[0] holds it, each next
// segment is the previous shard's parent, the last one is the root.
type FinalityProof struct {
	Segments []ProofSegment
}

// Size returns the number of headers and raw bytes (cost reporting).
func (p FinalityProof) Size() (headers, bytes int) {
	for _, s := range p.Segments {
		headers += len(s.Headers)
		for _, h := range s.Headers {
			bytes += len(h)
		}
	}
	return
}

// HeaderVerifier is the neighbor header verifier of one shard.
type HeaderVerifier interface {
	Genesis(shard uint32) (shardcap.NeighborHeader, error)
	Verify(ctx context.Context, shard uint32, raw []byte, parent shardcap.NeighborHeader) (shardcap.NeighborHeader, error)
}

type ProofVerifierConfig struct {
	// Majority is the distinct-signer support a non-root block needs.
	Majority int
	// Root is the voting root shard and RootMembers its member count.
	Root        uint32
	RootMembers int
	// Parents maps each non-root shard on the path onto its parent.
	Parents map[uint32]uint32
	// Layout is any shard's layout: activation slots and the delay K.
	Layout *shardcap.Layout
}

// ProofVerifier checks FinalityProofs against per-shard header verifiers.
type ProofVerifier struct {
	c ProofVerifierConfig
	v map[uint32]HeaderVerifier
}

func NewProofVerifier(c ProofVerifierConfig, v map[uint32]HeaderVerifier) (*ProofVerifier, error) {
	if c.Majority <= 0 || c.RootMembers <= 0 || c.Layout == nil {
		return nil, fmt.Errorf("finality proof: majority, root members and layout required")
	}
	for s := range c.Parents {
		if v[s] == nil {
			return nil, fmt.Errorf("finality proof: no header verifier for shard %d", s)
		}
	}
	if v[c.Root] == nil {
		return nil, fmt.Errorf("finality proof: no header verifier for the root %d", c.Root)
	}
	return &ProofVerifier{c: c, v: v}, nil
}

// ErrProof marks a proof that does not prove what it claims.
var ErrProof = errors.New("invalid finality proof")

func proofErr(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrProof, fmt.Sprintf(format, a...))
}

// segment verifies a run: Headers[0] hash-bound, the rest verified.
func (p *ProofVerifier) segment(ctx context.Context, s ProofSegment) ([]shardcap.NeighborHeader, error) {
	v := p.v[s.Shard]
	if v == nil {
		return nil, proofErr("no verifier for shard %d", s.Shard)
	}
	if len(s.Headers) < 2 {
		return nil, proofErr("shard %d segment too short", s.Shard)
	}
	env, e := composed.DecodeNeighbor(s.Headers[0])
	if e != nil {
		return nil, proofErr("shard %d base: %v", s.Shard, e)
	}
	base := shardcap.NeighborHeader{Shard: s.Shard, ID: env.ID(), Parent: core.ID(string(env.Header.Parent)), Height: env.Header.Height, Raw: s.Headers[0]}
	if base.Height == 0 {
		g, e := v.Genesis(s.Shard)
		if e != nil || g.ID != base.ID {
			return nil, proofErr("shard %d base at height 0 is not the genesis", s.Shard)
		}
		base = g
	} else if base, e = headerOf(s.Shard, env, s.Headers[0]); e != nil {
		return nil, proofErr("shard %d base: %v", s.Shard, e)
	}
	out := []shardcap.NeighborHeader{base}
	for i, raw := range s.Headers[1:] {
		h, e := v.Verify(ctx, s.Shard, raw, out[i])
		if e != nil {
			return nil, proofErr("shard %d header %d: %v", s.Shard, i+1, e)
		}
		out = append(out, h)
	}
	return out, nil
}

// headerOf reads the links of an unverified base header (hash-bound by its
// verified successor) so its references can be matched.
func headerOf(shard uint32, env composed.Envelope, raw []byte) (shardcap.NeighborHeader, error) {
	h := shardcap.NeighborHeader{Shard: shard, ID: env.ID(), Parent: core.ID(string(env.Header.Parent)), Height: env.Header.Height,
		Refs: map[uint32]core.ID{}, Raw: raw, Signer: core.ID(string(env.Header.Producer))}
	return h, nil
}

// Verify checks that proof shows shard's block at local height final and
// returns that block's verified header.
func (p *ProofVerifier) Verify(ctx context.Context, shard uint32, height uint64, proof FinalityProof) (shardcap.NeighborHeader, error) {
	l := p.c.Layout
	want, wantH := shard, height
	var subject shardcap.NeighborHeader
	var child uint32
	var childID core.ID
	for i, seg := range proof.Segments {
		if seg.Shard != want {
			return subject, proofErr("segment %d is shard %d, want %d", i, seg.Shard, want)
		}
		hs, e := p.segment(ctx, seg)
		if e != nil {
			return subject, e
		}
		j := -1
		for k, h := range hs {
			if h.Height == wantH {
				j = k
				break
			}
		}
		if j < 0 {
			return subject, proofErr("shard %d segment lacks height %d", want, wantH)
		}
		if j == 0 && i == 0 {
			return subject, proofErr("claimed block must be a verified header")
		}
		if i == 0 {
			subject = hs[j]
		} else if j > 0 && hs[j].Refs[child] != childID || j == 0 && !p.baseRefers(seg, child, childID) {
			return subject, proofErr("shard %d block at %d does not reference shard %d block %x", want, wantH, child, []byte(childID))
		}
		if want == p.c.Root {
			if e := p.rootFinal(hs, j); e != nil {
				return subject, e
			}
			return subject, nil
		}
		seen := map[core.ID]bool{}
		for _, h := range hs[max(j, 1):] {
			if h.Signer != "" {
				seen[h.Signer] = true
			}
		}
		if len(seen) < p.c.Majority {
			return subject, proofErr("shard %d block at %d has %d signers, need %d", want, wantH, len(seen), p.c.Majority)
		}
		parent, ok := p.c.Parents[want]
		if !ok {
			return subject, proofErr("shard %d has no parent", want)
		}
		at := l.Activation[want] + hs[j].Height + l.Delay
		if at < l.Activation[parent] {
			return subject, proofErr("shard %d at %d precedes its parent", want, wantH)
		}
		child, childID = want, hs[j].ID
		want, wantH = parent, at-l.Activation[parent]
	}
	return subject, proofErr("proof ends at shard %d below the root", want)
}

// baseRefers reads a reference of a segment's hash-bound base header.
func (p *ProofVerifier) baseRefers(seg ProofSegment, to uint32, id core.ID) bool {
	env, e := composed.DecodeNeighbor(seg.Headers[0])
	if e != nil {
		return false
	}
	l := *p.c.Layout
	l.Shard = seg.Shard
	slot, e := l.Slot(env.Header.Height)
	if e != nil {
		return false
	}
	for d, link := range env.Header.Links {
		if link != nil && l.Edge(slot, d).Neighbor == to && core.ID(string(link.Ref)) == id {
			return true
		}
	}
	return false
}

// rootFinal finds a target T at index >= max(j,1) (a verified header whose
// successor starts a round) and, within that round, a verified header whose
// tally — recounted from the round start, where the bitmaps reset — has a
// commit quorum for T.
func (p *ProofVerifier) rootFinal(hs []shardcap.NeighborHeader, j int) error {
	n := p.c.RootMembers
	r, q := uint64(2*n), Quorum(n)
	for t := max(j, 1); t < len(hs)-1; t++ {
		if (hs[t].Height+1)%r != 0 {
			continue
		}
		round := (hs[t].Height + 1) / r
		for k := t + 1; k < len(hs); k++ {
			env, e := composed.DecodeNeighbor(hs[k].Raw)
			if e != nil {
				return proofErr("root header: %v", e)
			}
			f, e := BlockVotesState(env)
			if e != nil {
				return proofErr("root header: %v", e)
			}
			if f.Round != round {
				break
			}
			if core.ID(string(f.Target.ID)) == hs[t].ID && popcount(f.Commits) >= q {
				return nil
			}
		}
	}
	return proofErr("root segment from height %d shows no commit quorum at or above it", hs[j].Height)
}

// ProofSource builds FinalityProofs for this (non-root) shard's blocks from
// its ledger, its own SupportFinality and the neighbor view of its parent.
type ProofSource struct {
	Protocol *composed.Protocol
	Ledger   FloorLedger
	Tracker  *SupportFinality
	Majority int
	Parent   uint32
	// Paths reads the root parent's finality path (neighbor.Sync).
	Paths interface {
		FinalityPath(shard uint32, from uint64) ([][]byte, bool, error)
	}
	// Upper, when the parent is not the root, returns the parent's proof
	// for its block at a height (served by the parent's own ProofSource).
	Upper func(ctx context.Context, height uint64) (FinalityProof, error)
}

// Proof proves this shard's canonical block at local height final.
func (s *ProofSource) Proof(ctx context.Context, height uint64) (FinalityProof, error) {
	if height == 0 {
		return FinalityProof{}, fmt.Errorf("finality proof: genesis needs none")
	}
	fh, fid := s.Tracker.Final()
	if height > fh {
		return FinalityProof{}, fmt.Errorf("%w: height %d above the final %d", shardcap.ErrUnavailable, height, fh)
	}
	index, ok := s.Ledger.(chaincap.AncestorIndex)
	if !ok {
		return FinalityProof{}, fmt.Errorf("finality proof: ledger has no height index")
	}
	head, e := s.Ledger.Head(ctx)
	if e != nil {
		return FinalityProof{}, e
	}
	if at, e := index.AncestorAt(ctx, head, fh); e != nil || at != fid {
		return FinalityProof{}, fmt.Errorf("%w: final block left the head chain", shardcap.ErrUnavailable)
	}
	hb, e := s.Ledger.Block(ctx, head)
	if e != nil {
		return FinalityProof{}, e
	}
	hv, e := composed.Unwrap(hb)
	if e != nil {
		return FinalityProof{}, e
	}
	seg := ProofSegment{Shard: s.Protocol.Layout().Shard}
	seen := map[string]bool{}
	for h := height - 1; h <= hv.Header.Height; h++ {
		id, e := index.AncestorAt(ctx, head, h)
		if e != nil {
			return FinalityProof{}, e
		}
		b, e := s.Ledger.Block(ctx, id)
		if e != nil {
			return FinalityProof{}, e
		}
		env, e := composed.Unwrap(b)
		if e != nil {
			return FinalityProof{}, e
		}
		raw, e := composed.EncodeNeighbor(env)
		if e != nil {
			return FinalityProof{}, e
		}
		seg.Headers = append(seg.Headers, raw)
		if h >= height && len(env.Header.Producer) != 0 {
			seen[string(env.Header.Producer)] = true
		}
		if len(seen) >= s.Majority {
			break
		}
	}
	if len(seen) < s.Majority {
		return FinalityProof{}, fmt.Errorf("%w: support below %d", shardcap.ErrUnavailable, s.Majority)
	}
	l := s.Protocol.Layout()
	at := l.Activation[l.Shard] + height + l.Delay - l.Activation[s.Parent]
	if s.Upper != nil {
		up, e := s.Upper(ctx, at)
		if e != nil {
			return FinalityProof{}, e
		}
		return FinalityProof{Segments: append([]ProofSegment{seg}, up.Segments...)}, nil
	}
	path, ok, e := s.Paths.FinalityPath(s.Parent, at-1)
	if e != nil {
		return FinalityProof{}, e
	}
	if !ok {
		return FinalityProof{}, fmt.Errorf("%w: parent finality below %d", shardcap.ErrUnavailable, at)
	}
	// Keep the minimal path: up to the first header whose finality covers
	// the anchor (the commit quorum of that round lies before it).
	for i, raw := range path {
		env, e := composed.DecodeNeighbor(raw)
		if e != nil {
			return FinalityProof{}, e
		}
		if f, e := BlockVotesState(env); e == nil && f.Finalized.Height >= at {
			path = path[:i+1]
			break
		}
	}
	return FinalityProof{Segments: []ProofSegment{seg, {Shard: s.Parent, Headers: path}}}, nil
}

// ProofParent is a ParentView for SupportFinality over a non-voting parent:
// the parent's anchor block counts only with a verified FinalityProof.
type ProofParent struct {
	Fetch    func(ctx context.Context, shard uint32, height uint64) (FinalityProof, error)
	Verifier *ProofVerifier
	// Rejected counts proofs that failed verification.
	Rejected int
	LastErr  error
}

func (p *ProofParent) Anchor(shard uint32, height uint64) (shardcap.NeighborHeader, bool, error) {
	ctx := context.Background()
	pr, e := p.Fetch(ctx, shard, height)
	if e != nil {
		return shardcap.NeighborHeader{}, false, nil // not available yet
	}
	h, e := p.Verifier.Verify(ctx, shard, height, pr)
	if e != nil {
		p.Rejected++
		p.LastErr = e
		return shardcap.NeighborHeader{}, false, e
	}
	return h, true, nil
}

var _ ParentView = (*ProofParent)(nil)
