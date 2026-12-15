// The PoA choice adds vote-based finality (Casper-FFG style) to rotating
// authority production. Blocks are still produced by one scheduled member;
// members vote Source→Target links after importing a head, a quorum of
// identical votes forms a Certificate, and the next proposer embeds the
// certificate for its parent in Header.Finality. Justification and finality
// are therefore pure functions of headers:
//
//   - genesis is justified and finalized;
//   - a header without certificate inherits its parent's state;
//   - a certificate must target the parent and use the parent's justified
//     checkpoint as source; it justifies the parent, and finalizes the source
//     when the parent is the source's direct child.
//
// Fork choice prefers the highest justified checkpoint, then the view, then
// height, then the smaller ID. Storage refuses to reorganize below a finalized block. Without
// voters the choice degrades to height-first selection and never finalizes
// beyond genesis.
package poa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/jsoncodec"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"sync"
)

// VotePurpose and VoteVersion form the vote signing domain together with the
// chain binding (the shard chain ID), so votes never verify on another chain.
const (
	VotePurpose = "shard/vote"
	VoteVersion = "1"
)

// Checkpoint names a block by height and ID.
type Checkpoint struct {
	Height uint64
	ID     []byte
}

func (c Checkpoint) equal(o Checkpoint) bool {
	return c.Height == o.Height && bytes.Equal(c.ID, o.ID)
}
func checkpointOf(e composed.Envelope) Checkpoint {
	return Checkpoint{Height: e.Header.Height, ID: []byte(e.ID())}
}

// Vote links a justified Source to a Target descending from it.
type Vote struct {
	Source, Target Checkpoint
}

// VoteSigning returns the exact domain and payload a member signs for v on the
// chain identified by binding.
func VoteSigning(binding []byte, v Vote) (signer.Domain, []byte, error) {
	if len(binding) != 32 || len(v.Source.ID) != 32 || len(v.Target.ID) != 32 || v.Target.Height <= v.Source.Height {
		return signer.Domain{}, nil, fmt.Errorf("invalid vote")
	}
	payload, e := json.Marshal(v)
	return signer.Domain{Chain: core.ID(string(binding)), Purpose: VotePurpose, Version: VoteVersion}, payload, e
}

// Certificate aggregates at least Quorum(n) signatures over the same Vote.
// Signers is a bitmap over the ordered member set (bit i = member i, most
// significant bit first); Signatures follow set bits in member order.
type Certificate struct {
	Vote
	Signers    []byte
	Signatures [][]byte
}

// Finalizes reports the checkpoint a certificate finalizes: its source when the
// target is the source's direct child.
func (c Certificate) Finalizes() (Checkpoint, bool) {
	return c.Source, c.Target.Height == c.Source.Height+1
}

// Quorum is the number of votes needed among n members: ⌊2n/3⌋+1.
func Quorum(n int) int { return 2*n/3 + 1 }

// VerifyCertificate checks a certificate on the chain identified by binding
// against the ordered member set. It is self-contained so other shards can
// verify finality of a header from the platform manifest alone.
func VerifyCertificate(ctx context.Context, verifier signer.Verifier, binding []byte, members []valcap.Member, c Certificate) error {
	n := len(members)
	if n == 0 || len(c.Signers) != (n+7)/8 {
		return fmt.Errorf("finality certificate: invalid signer bitmap")
	}
	domain, payload, e := VoteSigning(binding, c.Vote)
	if e != nil {
		return fmt.Errorf("finality certificate: %w", e)
	}
	var signers []int
	for i := range len(c.Signers) * 8 {
		if c.Signers[i/8]&(0x80>>(i%8)) == 0 {
			continue
		}
		if i >= n {
			return fmt.Errorf("finality certificate: signer outside member set")
		}
		signers = append(signers, i)
	}
	if len(signers) < Quorum(n) || len(signers) != len(c.Signatures) {
		return fmt.Errorf("finality certificate: %d signatures, quorum %d", len(c.Signatures), Quorum(n))
	}
	for k, i := range signers {
		if e := ctx.Err(); e != nil {
			return e
		}
		if e := verifier.Verify(ctx, members[i].Key, domain, payload, c.Signatures[k]); e != nil {
			return fmt.Errorf("finality certificate: member %d: %w", i, e)
		}
	}
	return nil
}

// MaxChain bounds the certificates one header embeds
// (finality-liveness.md V2).
const MaxChain = 64

// Finality is the content of Header.Finality. Certificates are applied in
// order from the parent's justified checkpoint: each source is the parent's
// Justified or an earlier target in the list, targets strictly increase and
// lie on this chain at or below the parent (finality-liveness.md V2).
type Finality struct {
	Justified, Finalized Checkpoint
	Certificates         []Certificate `json:",omitempty"`
}

// HeaderFinality decodes the finality state committed by a header. Genesis
// (empty field at height 0) is its own justified and finalized checkpoint.
func HeaderFinality(e composed.Envelope) (Finality, error) {
	if len(e.Header.Finality) == 0 {
		if e.Header.Height != 0 {
			return Finality{}, fmt.Errorf("missing finality field")
		}
		g := checkpointOf(e)
		return Finality{Justified: g, Finalized: g}, nil
	}
	var f Finality
	if e := jsoncodec.Canonical(e.Header.Finality, &f); e != nil {
		return Finality{}, fmt.Errorf("finality field: %w", e)
	}
	return f, nil
}

// Ancestry reports whether checkpoint c lies on the chain ending at the
// parent of the block being checked (c may be the parent itself).
type Ancestry func(c Checkpoint) (bool, error)

// next derives a child's finality state from its parent and a certificate
// chain; it checks the structural links and, with on set, that every target
// lies on the parent's chain, but no signatures. A nil on accepts only
// targets at the parent itself; callers with a header tree check the rest.
func next(parent composed.Envelope, certs []Certificate, on Ancestry) (Finality, error) {
	pf, e := HeaderFinality(parent)
	if e != nil {
		return Finality{}, e
	}
	out := Finality{Justified: pf.Justified, Finalized: pf.Finalized}
	if len(certs) > MaxChain {
		return Finality{}, fmt.Errorf("%d certificates exceed %d", len(certs), MaxChain)
	}
	self := checkpointOf(parent)
	justified := []Checkpoint{pf.Justified}
	for i, c := range certs {
		known := false
		for _, j := range justified {
			known = known || c.Source.equal(j)
		}
		if !known || c.Target.Height <= out.Justified.Height || c.Target.Height > self.Height {
			return Finality{}, fmt.Errorf("certificate %d does not extend a justified checkpoint", i)
		}
		switch {
		case c.Target.Height == self.Height:
			if !c.Target.equal(self) {
				return Finality{}, fmt.Errorf("certificate %d targets another block at the parent's height", i)
			}
		case on == nil:
			return Finality{}, fmt.Errorf("certificate %d targets an ancestor without chain history", i)
		default:
			ok, e := on(c.Target)
			if e != nil {
				return Finality{}, e
			}
			if !ok {
				return Finality{}, fmt.Errorf("certificate %d targets a block outside this chain", i)
			}
		}
		out.Justified = c.Target
		justified = append(justified, c.Target)
		if f, ok := c.Finalizes(); ok && f.Height > out.Finalized.Height {
			out.Finalized = f
		}
	}
	out.Certificates = certs
	return out, nil
}

type ChoiceDeps struct {
	Members  valcap.Provider `json:"members"`
	Verifier signer.Verifier `json:"verifier"`
}

// Choice is the finality-aware PoA branch policy. It also holds the local
// pool of certificates formed by a Voter, offered to the next proposer.
type Choice struct {
	deps ChoiceDeps
	id   string
	mu   sync.Mutex
	// certs maps a target block ID to a certificate for it, keyed further by
	// source so a proposer can pick the one matching the target's header.
	certs map[string]map[string]Certificate
	// ancestry maps a head to its ancestors confirmed by the local voter.
	ancestry map[string]map[uint64]string
}

type ChoiceConfig struct{}

func NewChoice(_ ChoiceConfig, d ChoiceDeps) (*Choice, error) {
	if d.Members == nil || d.Verifier == nil || d.Members.Identity() == "" {
		return nil, fmt.Errorf("PoA choice: members and verifier required")
	}
	h := sha256.Sum256(append([]byte("gochainkit/poa/finality-choice/v2\x00"), []byte(d.Members.Identity())...))
	return &Choice{deps: d, id: "justified-view-height-id/authority-finality/v2/" + hex.EncodeToString(h[:]), certs: map[string]map[string]Certificate{}, ancestry: map[string]map[uint64]string{}}, nil
}

func (c *Choice) ID() string { return c.id }

// members resolves the ordered set anchored at the given block.
func (c *Choice) members(ctx context.Context, anchor core.ID) ([]valcap.Member, error) {
	s, e := c.deps.Members.Members(ctx, anchorBlock(anchor))
	if e != nil {
		return nil, e
	}
	if s.Anchor != anchor || len(s.Members) == 0 {
		return nil, fmt.Errorf("invalid membership anchor/set")
	}
	return s.Members, nil
}

type anchorBlock core.ID

func (a anchorBlock) ID() core.ID { return core.ID(a) }

// The score is (justified height, view, height) (consensus.md §4): a fill
// block's higher view beats a late normal block unless the latter's branch
// is justified higher, and a rebuilt branch wins even when shorter.
func encodeScore(justified, view, height uint64) []byte {
	out := binary.BigEndian.AppendUint64(nil, justified)
	out = binary.BigEndian.AppendUint64(out, view)
	return binary.BigEndian.AppendUint64(out, height)
}
func decodeScore(s []byte) (justified, view, height uint64, e error) {
	if len(s) != 24 {
		return 0, 0, 0, fmt.Errorf("invalid finality score")
	}
	return binary.BigEndian.Uint64(s), binary.BigEndian.Uint64(s[8:]), binary.BigEndian.Uint64(s[16:]), nil
}

func (c *Choice) Score(ctx context.Context, _ core.ChainStore, b composed.Envelope, parent []byte) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	f, e := HeaderFinality(b)
	if e != nil {
		return nil, e
	}
	if b.Header.Height > 0 {
		if _, v, h, e := decodeScore(parent); e != nil || h != b.Header.Height-1 || v > b.Header.View {
			return nil, fmt.Errorf("invalid parent score")
		}
	}
	return encodeScore(f.Justified.Height, b.Header.View, b.Header.Height), nil
}

func (c *Choice) Prefer(ctx context.Context, _ core.ChainStore, a, b composed.Envelope, x, y []byte) (bool, error) {
	if e := ctx.Err(); e != nil {
		return false, e
	}
	aj, av, ah, e := decodeScore(x)
	if e != nil {
		return false, e
	}
	bj, bv, bh, e := decodeScore(y)
	if e != nil {
		return false, e
	}
	if ah != a.Header.Height || bh != b.Header.Height || av != a.Header.View || bv != b.Header.View {
		return false, fmt.Errorf("invalid height score")
	}
	switch {
	case aj != bj:
		return bj > aj, nil
	case av != bv:
		return bv > av, nil
	case bh != ah:
		return bh > ah, nil
	}
	return bytes.Compare([]byte(b.ID()), []byte(a.ID())) < 0, nil
}

// Finalized returns the finalized ancestor committed by b's header; genesis
// reports none (it is implicitly final).
func (c *Choice) Finalized(ctx context.Context, _ core.ChainStore, b composed.Envelope) (core.ID, error) {
	if e := ctx.Err(); e != nil {
		return "", e
	}
	if b.Header.Height == 0 {
		return "", nil
	}
	f, e := HeaderFinality(b)
	if e != nil {
		return "", e
	}
	return core.ID(string(f.Finalized.ID)), nil
}

// CheckFinality recomputes b's finality state from its parent header and
// the embedded certificate chain, and verifies every certificate's
// signatures. on checks ancestry (nil: only the parent may be a target).
func (c *Choice) CheckFinality(ctx context.Context, parent, b composed.Envelope, on Ancestry) error {
	f, e := HeaderFinality(b)
	if e != nil {
		return e
	}
	want, e := next(parent, f.Certificates, on)
	if e != nil {
		return e
	}
	if len(f.Certificates) != 0 {
		ms, e := c.members(ctx, parent.ID())
		if e != nil {
			return e
		}
		for _, cert := range f.Certificates {
			if e = VerifyCertificate(ctx, c.deps.Verifier, b.Header.Binding, ms, cert); e != nil {
				return e
			}
		}
	}
	raw, e := json.Marshal(want)
	if e != nil {
		return e
	}
	if !bytes.Equal(raw, b.Header.Finality) {
		return fmt.Errorf("finality field mismatch")
	}
	return nil
}

// ValidateFinality implements composed.FinalityChoice: CheckFinality with
// ancestry read from history (height index or parent links).
func (c *Choice) ValidateFinality(ctx context.Context, history core.ChainStore, parent, b composed.Envelope) error {
	var on Ancestry
	if history != nil {
		on = func(cp Checkpoint) (bool, error) {
			id, e := composed.AncestorAt(ctx, history, parent.ID(), parent.Header.Height, cp.Height)
			if e != nil {
				return false, e
			}
			return id == core.ID(string(cp.ID)), nil
		}
	}
	return c.CheckFinality(ctx, parent, b, on)
}

// Certificate returns the next header's finality field. From the parent's
// justified checkpoint it repeatedly embeds a pooled certificate whose
// source is already justified and whose target the local voter confirmed on
// the parent's chain (Offer): a finalizing one (target = highest justified
// + 1) when it exists, otherwise the one with the highest target.
func (c *Choice) Certificate(ctx context.Context, parent composed.Envelope) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	pf, e := HeaderFinality(parent)
	if e != nil {
		return nil, e
	}
	self := checkpointOf(parent)
	c.mu.Lock()
	known := c.ancestry[string(parent.ID())]
	on := func(cp Checkpoint) bool {
		if cp.equal(self) {
			return true
		}
		id, ok := known[cp.Height]
		return ok && id == string(cp.ID)
	}
	justified := []Checkpoint{pf.Justified}
	var chain []Certificate
	for len(chain) < MaxChain {
		top := justified[len(justified)-1]
		var best *Certificate
		for _, bySource := range c.certs {
			for _, j := range justified {
				v, ok := bySource[string(j.ID)]
				if !ok || !v.Source.equal(j) || v.Target.Height <= top.Height || v.Target.Height > self.Height || !on(v.Target) {
					continue
				}
				finalizing := func(x *Certificate) bool { return x.Source.equal(top) && x.Target.Height == top.Height+1 }
				if best == nil || !finalizing(best) && (finalizing(&v) || v.Target.Height > best.Target.Height) {
					cp := v
					best = &cp
				}
			}
		}
		if best == nil {
			break
		}
		chain = append(chain, *best)
		justified = append(justified, best.Target)
	}
	c.mu.Unlock()
	f, e := next(parent, chain, func(cp Checkpoint) (bool, error) { return on(cp), nil })
	if e != nil {
		return nil, e
	}
	return json.Marshal(f)
}

// Offer records the ancestors of head above its justified checkpoint
// (height → ID) that the local voter read from the ledger, so a proposer
// building on head may embed certificates targeting them. Only the latest
// heads are kept.
func (c *Choice) Offer(head core.ID, ancestors map[uint64]string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.ancestry) >= 8 {
		c.ancestry = map[string]map[uint64]string{}
	}
	c.ancestry[string(head)] = ancestors
}

// AddCertificate offers a verified certificate to future proposals. Entries
// at or below keepAbove are dropped to bound the pool.
func (c *Choice) AddCertificate(cert Certificate, keepAbove uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := string(cert.Target.ID)
	if c.certs[t] == nil {
		c.certs[t] = map[string]Certificate{}
	}
	if _, ok := c.certs[t][string(cert.Source.ID)]; !ok {
		c.certs[t][string(cert.Source.ID)] = cert
	}
	for id, m := range c.certs {
		for _, v := range m {
			if v.Target.Height <= keepAbove {
				delete(c.certs, id)
			}
			break
		}
	}
}

// AllowsSideBranchPruning: score and finality read only the header and its
// parent score, never other history (cap/chain.SideBranchPruning).
func (c *Choice) AllowsSideBranchPruning() bool { return true }

var _ composed.FinalityChoice = (*Choice)(nil)

// Certified reports whether the pool holds a certificate targeting block id.
func (c *Choice) Certified(id core.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.certs[string(id)]) > 0
}
