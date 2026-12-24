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
// more signed blocks, then height, then the smaller ID: a normal
// block beats the placeholder blocks of its branch's competitor. Storage refuses to reorganize below a finalized block. Without
// voters the choice degrades to height-first selection and never finalizes
// beyond genesis.
package poa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sync"

	"github.com/lengzhao/GoChainKit/common/wirecodec"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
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
	payload, e := wirecodec.Marshal(v)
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

// Finality is the content of Header.Finality.
type Finality struct {
	Justified, Finalized Checkpoint
	Certificate          *Certificate `json:",omitempty"`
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
	if e := wirecodec.Unmarshal(e.Header.Finality, &f); e != nil {
		return Finality{}, fmt.Errorf("finality field: %w", e)
	}
	return f, nil
}

// next derives a child's finality state from its parent and an optional
// certificate; it checks only the structural link, not signatures.
func next(parent composed.Envelope, c *Certificate) (Finality, error) {
	pf, e := HeaderFinality(parent)
	if e != nil {
		return Finality{}, e
	}
	out := Finality{Justified: pf.Justified, Finalized: pf.Finalized}
	if c == nil {
		return out, nil
	}
	if !c.Target.equal(checkpointOf(parent)) || !c.Source.equal(pf.Justified) {
		return Finality{}, fmt.Errorf("certificate does not link parent justification to parent")
	}
	out.Justified = c.Target
	if f, ok := c.Finalizes(); ok {
		out.Finalized = f
	}
	out.Certificate = c
	return out, nil
}

type ChoiceDeps struct {
	Members  valcap.Provider `json:"members"`
	Verifier signer.Verifier `json:"verifier"`
}

// Choice is the finality-aware PoA branch policy. It also holds the local
// pool of certificates formed by a Voter, offered to the next proposer.
type Choice struct {
	confirmations Confirmations
	deps          ChoiceDeps
	id            string
	mu            sync.Mutex
	// certs maps a target block ID to a certificate for it, keyed further by
	// source so a proposer can pick the one matching the target's header.
	certs map[string]map[string]Certificate
}

type ChoiceConfig struct{}

func NewChoice(_ ChoiceConfig, d ChoiceDeps) (*Choice, error) {
	if capability.IsNil(d.Members) || capability.IsNil(d.Verifier) || d.Members.Identity() == "" {
		return nil, fmt.Errorf("PoA choice: members and verifier required")
	}
	h := sha256.Sum256(append([]byte("gochainkit/poa/finality-choice/v1\x00"), []byte(d.Members.Identity())...))
	return &Choice{deps: d, id: "justified-view-height-signed-id/authority-finality/v1/" + hex.EncodeToString(h[:]), certs: map[string]map[string]Certificate{}}, nil
}

func (c *Choice) ID() string { return c.id }

func (c *Choice) VerifyVote(ctx context.Context, key signer.PublicKey, domain signer.Domain, payload, signature []byte) error {
	return c.deps.Verifier.Verify(ctx, key, domain, payload, signature)
}

// VoteMembers resolves the ordered set anchored at the given block.
func (c *Choice) VoteMembers(ctx context.Context, anchor core.ID) ([]valcap.Member, error) {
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

// The score is (justified height, view, signed, height) (consensus.md §4):
// a fill block's higher view beats a late normal block unless the latter's
// branch is justified higher, and a rebuilt branch wins even when shorter.
// Signed counts the non-placeholder blocks since genesis: the branch with more
// producer signatures wins, so a late normal block replaces the unfinalized
// placeholder block of its slot even after placeholder blocks were stacked on it
// (2026-12-16-architecture.md §2). Placeholder blocks only lengthen a branch,
// which decides between equally signed ones.
type score struct{ justified, view, height, signed uint64 }

func encodeScore(justified, view, height, signed uint64) []byte {
	out := binary.BigEndian.AppendUint64(nil, justified)
	out = binary.BigEndian.AppendUint64(out, view)
	out = binary.BigEndian.AppendUint64(out, height)
	return binary.BigEndian.AppendUint64(out, signed)
}
func decodeScore(s []byte) (score, error) {
	if len(s) != 32 {
		return score{}, fmt.Errorf("invalid finality score")
	}
	return score{binary.BigEndian.Uint64(s), binary.BigEndian.Uint64(s[8:]), binary.BigEndian.Uint64(s[16:]), binary.BigEndian.Uint64(s[24:])}, nil
}

func (c *Choice) Score(ctx context.Context, _ core.ChainStore, b composed.Envelope, parent []byte) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	var f Finality
	var e error
	if b.Header.Type != composed.ShardBlockType {
		f, e = HeaderFinality(b)
		if e != nil {
			return nil, e
		}
	}
	var signed uint64
	if b.Header.Height > 0 {
		p, e := decodeScore(parent)
		if e != nil || p.height != b.Header.Height-1 || p.view > b.Header.View || p.signed > p.height {
			return nil, fmt.Errorf("invalid parent score")
		}
		signed = p.signed
		if !composed.IsPlaceholder(b) {
			signed++
		}
	}
	if b.Header.Type == composed.ShardBlockType {
		c.confirmations.observe(b)
	}
	return encodeScore(f.Justified.Height, b.Header.View, b.Header.Height, signed), nil
}

func (c *Choice) Prefer(ctx context.Context, _ core.ChainStore, a, b composed.Envelope, x, y []byte) (bool, error) {
	if e := ctx.Err(); e != nil {
		return false, e
	}
	sa, e := decodeScore(x)
	if e != nil {
		return false, e
	}
	sb, e := decodeScore(y)
	if e != nil {
		return false, e
	}
	if sa.height != a.Header.Height || sb.height != b.Header.Height || sa.view != a.Header.View || sb.view != b.Header.View {
		return false, fmt.Errorf("invalid height score")
	}
	switch {
	case sa.justified != sb.justified:
		return sb.justified > sa.justified, nil
	case sa.view != sb.view:
		return sb.view > sa.view, nil
	case sa.signed != sb.signed:
		return sb.signed > sa.signed, nil
	case sa.height != sb.height:
		return sb.height > sa.height, nil
	}
	return bytes.Compare([]byte(b.ID()), []byte(a.ID())) < 0, nil
}

// Finalized returns the finalized ancestor committed by b's header; genesis
// reports none (it is implicitly final).
func (c *Choice) Finalized(ctx context.Context, _ core.ChainStore, b composed.Envelope) (core.ID, error) {
	if e := ctx.Err(); e != nil {
		return "", e
	}
	if b.Header.Height == 0 || b.Header.Type == composed.ShardBlockType {
		return "", nil
	}
	f, e := HeaderFinality(b)
	if e != nil {
		return "", e
	}
	return core.ID(string(f.Finalized.ID)), nil
}

// ValidateFinality recomputes b's finality state from its parent header and
// the embedded certificate, and verifies the certificate signatures.
func (c *Choice) ValidateFinality(ctx context.Context, parent, b composed.Envelope) error {
	f, e := HeaderFinality(b)
	if e != nil {
		return e
	}
	if f.Certificate != nil && composed.IsPlaceholder(b) {
		return fmt.Errorf("placeholder block carries a finality certificate")
	}
	want, e := next(parent, f.Certificate)
	if e != nil {
		return e
	}
	if f.Certificate != nil {
		ms, e := c.VoteMembers(ctx, parent.ID())
		if e != nil {
			return e
		}
		if e = VerifyCertificate(ctx, c.deps.Verifier, b.Header.Binding, ms, *f.Certificate); e != nil {
			return e
		}
	}
	raw, e := wirecodec.Marshal(want)
	if e != nil {
		return e
	}
	if !bytes.Equal(raw, b.Header.Finality) {
		return fmt.Errorf("finality field mismatch")
	}
	return nil
}

// Certificate returns the next header's finality field, embedding a pooled
// certificate for parent when one links the parent's justified checkpoint.
func (c *Choice) Certificate(ctx context.Context, parent composed.Envelope) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	pf, e := HeaderFinality(parent)
	if e != nil {
		return nil, e
	}
	var cert *Certificate
	c.mu.Lock()
	if v, ok := c.certs[string(parent.ID())][string(pf.Justified.ID)]; ok && v.Source.equal(pf.Justified) {
		cert = &v
	}
	c.mu.Unlock()
	f, e := next(parent, cert)
	if e != nil {
		return nil, e
	}
	return wirecodec.Marshal(f)
}

// PlaceholderFinality is a placeholder block's field: the parent's state carried
// over, without certificate (composed.PlaceholderChoice).
func (c *Choice) PlaceholderFinality(ctx context.Context, parent composed.Envelope) ([]byte, error) {
	if e := ctx.Err(); e != nil {
		return nil, e
	}
	f, e := next(parent, nil)
	if e != nil {
		return nil, e
	}
	return wirecodec.Marshal(f)
}

var _ composed.PlaceholderChoice = (*Choice)(nil)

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
