// Package poa validates deterministic rotating-authority signatures over
// continuous slots (docs/sharding/consensus.md): height h is slot h, its
// timestamp is exactly genesis + h×S, and the scheduled proposer is
// proposer(h, view). A view only advances with a timeout certificate (TC)
// of a quorum of members, which authorizes a transaction-free fill block by
// the next member in rotation. Finality voting lives in Choice and Voter.
package poa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"math/bits"
	"os"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// ScheduleError denotes a deterministic position/member mismatch. Dependency
// faults are never wrapped in this type; local proposal production may retry it.
type ScheduleError struct{ Reason string }

func (e *ScheduleError) Error() string { return "PoA schedule: " + e.Reason }
func localSchedule(e error) error {
	if _, ok := e.(*ScheduleError); ok {
		return fmt.Errorf("%s: %w", e, core.ErrNoProposal)
	}
	return e
}

type Config struct {
	// GenesisTime is the timestamp of this chain's genesis (G + E×S for a
	// chain activated at global slot E); block h is stamped GenesisTime+h×S.
	GenesisTime int64 `json:"genesisTime"`
	SlotSeconds int64 `json:"slotSeconds"`
	// FutureDrift is a local admission bound, in seconds, for sealed blocks whose
	// timestamp is ahead of the local clock. It is not part of the rule identity.
	// Zero selects max(15, 2*SlotSeconds); valid values are 1..86400.
	FutureDrift int64 `json:"futureDrift,omitempty"`
	// EvidenceFile, if set, receives a CBOR sequence of BlockEvidence records.
	EvidenceFile string           `json:"evidenceFile,omitempty"`
	Clock        func() time.Time `json:"-"`
	// PlaceholderBlocks accepts deterministic placeholder blocks (composed.IsPlaceholder) in
	// place of timeout-certificate fill blocks, which it then rejects: a
	// slot without a normal block is filled by any node, unsigned. Part of
	// the rule identity.
	PlaceholderBlocks bool `json:"placeholderBlocks,omitempty"`
	// Startup counts mandatory placeholder blocks following genesis.
	Startup uint64 `json:"startup,omitempty"`
}

// MaxFutureDrift bounds FutureDrift so clock arithmetic cannot overflow.
const MaxFutureDrift = 86400

// identityConfig keeps the rule identity independent of local policy.
type identityConfig struct {
	GenesisTime       int64  `json:"genesisTime"`
	SlotSeconds       int64  `json:"slotSeconds"`
	Startup           uint64 `json:"startup,omitempty"`
	PlaceholderBlocks bool   `json:"placeholderBlocks,omitempty"`
}
type Verifier interface {
	signcap.Verifier
	signcap.KeyValidator
}
type Deps struct {
	Members  valcap.Provider `json:"members"`
	Verifier Verifier        `json:"verifier"`
}

// SignedHeader is a sealed header, enough to verify its producer signature.
type SignedHeader struct {
	Header composed.Header
	Proof  []byte
}

// BlockEvidence proves that Member signed two different blocks at the same
// (Height, View): Kind "double-block" (consensus.md §3.5). Verify each side
// with Signing and the member key.
type BlockEvidence struct {
	Kind         string
	Member       []byte
	Height, View uint64
	A, B         SignedHeader
}

// evidenceWindow bounds the sealed positions retained for double-block
// detection below the highest one seen.
const evidenceWindow = 1024

type position struct{ height, view uint64 }

type Rules struct {
	cfg  Config
	deps Deps
	id   string

	mu sync.Mutex
	// tcs holds the highest-view verified timeout certificate per height,
	// offered to the next proposer by Position.
	tcs      map[uint64]TimeoutCertificate
	sealed   map[position]SignedHeader
	top      uint64
	evidence []BlockEvidence
}

func New(c Config, d Deps) (*Rules, error) {
	if c.GenesisTime <= 0 || c.SlotSeconds <= 0 || capability.IsNil(d.Members) || capability.IsNil(d.Verifier) || d.Members.Identity() == "" {
		return nil, fmt.Errorf("PoA configuration and dependencies required")
	}
	if c.Startup > 0 && !c.PlaceholderBlocks {
		return nil, fmt.Errorf("startup requires placeholder blocks")
	}
	if c.FutureDrift == 0 {
		c.FutureDrift = max(15, 2*min(c.SlotSeconds, MaxFutureDrift))
	}
	if c.FutureDrift < 1 || c.FutureDrift > MaxFutureDrift {
		return nil, fmt.Errorf("PoA futureDrift must be 1..%d seconds", MaxFutureDrift)
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	r := &Rules{cfg: c, deps: d, tcs: map[uint64]TimeoutCertificate{}, sealed: map[position]SignedHeader{}}
	data, _ := wirecodec.Marshal(struct {
		Config  identityConfig
		Members []byte
	}{identityConfig{c.GenesisTime, c.SlotSeconds, c.Startup, c.PlaceholderBlocks}, []byte(d.Members.Identity())})
	r.id = "rotating-poa/v1/" + hex.EncodeToString(composed.DoubleHash(data))
	return r, nil
}
func (r *Rules) StartupPlaceholder(height uint64) bool { return height > 0 && height <= r.cfg.Startup }
func (r *Rules) ID() string                            { return r.id }

// SlotSeconds is the slot length S.
func (r *Rules) SlotSeconds() int64 { return r.cfg.SlotSeconds }

// PlaceholderBlocks reports whether the rule fills missed slots with placeholder blocks
// instead of timeout certificates.
func (r *Rules) PlaceholderBlocks() bool { return r.cfg.PlaceholderBlocks }

// PlaceholderDue is the earliest local time a placeholder block of height may be
// admitted: half a slot after its slot starts. Earlier placeholder blocks could
// only pre-empt slots nobody has missed yet. Local admission, not validity.
func (r *Rules) PlaceholderDue(height uint64) (time.Time, error) {
	ts, e := r.Timestamp(height)
	if e != nil {
		return time.Time{}, e
	}
	return time.Unix(ts, 0).Add(time.Duration(r.cfg.SlotSeconds) * time.Second / 2), nil
}

// Timestamp is the only valid timestamp of height: GenesisTime + height×S.
func (r *Rules) Timestamp(height uint64) (int64, error) {
	hi, lo := bits.Mul64(height, uint64(r.cfg.SlotSeconds))
	if hi != 0 || lo > uint64(math.MaxInt64-r.cfg.GenesisTime) {
		return 0, fmt.Errorf("height %d overflows the slot clock", height)
	}
	return r.cfg.GenesisTime + int64(lo), nil
}

func (r *Rules) members(ctx context.Context, parent core.Block) (valcap.Set, error) {
	s, e := r.deps.Members.Members(ctx, parent)
	if e != nil {
		return s, e
	}
	if s.Anchor != parent.ID() || s.ID == "" || len(s.Members) == 0 || len(s.Members) > MaxCertificateMembers {
		return s, fmt.Errorf("invalid membership anchor/set")
	}
	ids := map[core.ID]bool{}
	keys := map[string]bool{}
	for _, m := range s.Members {
		k := m.Key.Algorithm + "\x00" + string(m.Key.Bytes)
		if m.ID == "" || ids[m.ID] || keys[k] {
			return s, fmt.Errorf("invalid duplicate member")
		}
		if e = r.deps.Verifier.ValidatePublicKey(m.Key); e != nil {
			return s, e
		}
		ids[m.ID] = true
		keys[k] = true
	}
	return s, nil
}

// setID is the 32-byte member set identity committed in ConsensusV1.
func setID(id core.ID) [32]byte {
	if len(id) == 32 {
		return [32]byte([]byte(id))
	}
	return sha256.Sum256([]byte(id))
}

func (r *Rules) Genesis(h composed.Header) ([]byte, error) {
	if h.Timestamp != r.cfg.GenesisTime || h.View != 0 || len(h.Timeout) != 0 {
		return nil, fmt.Errorf("PoA genesis time/view mismatch")
	}
	// Genesis has no validated parent: membership initialization receives the
	// actual provisional genesis envelope, before its consensus commitment.
	genesis, e := composed.Wrap(composed.Envelope{Header: h})
	if e != nil {
		return nil, e
	}
	s, e := r.members(context.Background(), genesis)
	if e != nil {
		return nil, e
	}
	return ConsensusV1{MemberSet: setID(s.ID)}.forHeader(h, len(s.Members)), nil
}

// Position sets the timestamp, view and timeout certificate of the next
// header on parent (composed.ViewRule). With a pooled certificate for the
// height at or above the parent's view, the header becomes a fill block in
// view TC.View+1; otherwise it continues the parent's view.
func (r *Rules) Position(ctx context.Context, parent composed.Envelope, h *composed.Header) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	ts, e := r.Timestamp(h.Height)
	if e != nil {
		return e
	}
	h.Timestamp, h.View, h.Timeout = ts, parent.Header.View, nil
	if h.Type == composed.ShardBlockType && len(h.Producer) > 0 {
		pb, err := composed.Wrap(parent)
		if err != nil {
			return err
		}
		set, err := r.members(ctx, pb)
		if err != nil {
			return err
		}
		idx := Proposer(h.Height, 0, len(set.Members))
		if !bytes.Equal(h.Producer, []byte(set.Members[idx].ID)) {
			return core.ErrNoProposal
		}
		h.Producer = binary.BigEndian.AppendUint16(nil, uint16(idx))
	}
	if r.cfg.PlaceholderBlocks {
		return nil // missed slots are filled by placeholder blocks
	}
	if tc, ok := r.Timeout(h.Height); ok && tc.View >= parent.Header.View && tc.View < math.MaxUint64 {
		raw, e := tc.Encode()
		if e != nil {
			return e
		}
		h.View, h.Timeout = tc.View+1, raw
	}
	return nil
}

// Timeout returns the pooled certificate of height with the highest view.
func (r *Rules) Timeout(height uint64) (TimeoutCertificate, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	tc, ok := r.tcs[height]
	return tc, ok
}

// AddTimeout offers a verified certificate to future proposals; heights at or
// below keepAbove are dropped to bound the pool. It reports whether tc raised
// the pooled view of its height.
func (r *Rules) AddTimeout(tc TimeoutCertificate, keepAbove uint64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for h := range r.tcs {
		if h <= keepAbove {
			delete(r.tcs, h)
		}
	}
	if old, ok := r.tcs[tc.Height]; tc.Height <= keepAbove || ok && old.View >= tc.View {
		return false
	}
	r.tcs[tc.Height] = tc
	return true
}

// Expected checks the header's position and returns its scheduled member
// and consensus field, without reading a clock or verifying the timeout
// certificate's signatures (see verifyTimeout).
func (r *Rules) Expected(ctx context.Context, parent composed.Envelope, h composed.Header) (valcap.Member, []byte, error) {
	if e := ctx.Err(); e != nil {
		return valcap.Member{}, nil, e
	}
	if h.Height == 0 || h.Height != parent.Header.Height+1 {
		return valcap.Member{}, nil, &ScheduleError{Reason: "height must follow the parent"}
	}
	ts, e := r.Timestamp(h.Height)
	if e != nil {
		return valcap.Member{}, nil, e
	}
	if h.Timestamp != ts {
		return valcap.Member{}, nil, &ScheduleError{Reason: fmt.Sprintf("height %d must be stamped %d", h.Height, ts)}
	}
	if len(h.Timeout) == 0 {
		if h.View != parent.Header.View {
			return valcap.Member{}, nil, &ScheduleError{Reason: "view changes only with a timeout certificate"}
		}
	} else if r.cfg.PlaceholderBlocks {
		return valcap.Member{}, nil, &ScheduleError{Reason: "placeholder blocks replace timeout certificates"}
	} else {
		tc, e := DecodeTimeoutCertificate(h.Timeout)
		if e != nil {
			return valcap.Member{}, nil, e
		}
		if tc.Height != h.Height || tc.View < parent.Header.View || tc.View == math.MaxUint64 || h.View != tc.View+1 {
			return valcap.Member{}, nil, &ScheduleError{Reason: "timeout certificate does not authorize this position"}
		}
	}
	pb, e := composed.Wrap(parent)
	if e != nil {
		return valcap.Member{}, nil, e
	}
	s, e := r.members(ctx, pb)
	if e != nil {
		return valcap.Member{}, nil, e
	}
	idx := Proposer(h.Height, h.View, len(s.Members))
	if h.Type == composed.ShardBlockType && len(h.Producer) > 0 && (len(h.Producer) != 2 || int(binary.BigEndian.Uint16(h.Producer)) != idx) {
		return valcap.Member{}, nil, &ScheduleError{Reason: "incorrect producer index"}
	}
	m := s.Members[idx]
	c := ConsensusV1{Height: h.Height, View: h.View, MemberSet: setID(s.ID)}
	// The first block of a new set announces it (governed.go). Validated
	// parents always carry a v1 field; bare fixtures announce nothing.
	if pc, e := HeaderCommittee(parent.Header); e == nil && pc.MemberSet != c.MemberSet {
		c.Announce = s.Members
	}
	return m, c.forHeader(h, len(s.Members)), nil
}

// verifyTimeout checks the signatures of a fill block's certificate: a
// quorum of distinct members of the parent-anchored set signed
// Timeout{h, TC.View} on this chain.
func (r *Rules) verifyTimeout(ctx context.Context, parent composed.Envelope, h composed.Header) error {
	if len(h.Timeout) == 0 {
		return nil
	}
	tc, e := DecodeTimeoutCertificate(h.Timeout)
	if e != nil {
		return e
	}
	pb, e := composed.Wrap(parent)
	if e != nil {
		return e
	}
	s, e := r.members(ctx, pb)
	if e != nil {
		return e
	}
	return VerifyTimeout(ctx, r.deps.Verifier, h.Binding, s.Members, tc)
}

// VerifyTimeout checks tc against the ordered member set of the chain
// identified by binding.
func VerifyTimeout(ctx context.Context, verifier signcap.Verifier, binding []byte, members []valcap.Member, tc TimeoutCertificate) error {
	if len(binding) != 32 {
		return fmt.Errorf("timeout certificate: invalid chain binding")
	}
	if e := tc.check(); e != nil {
		return e
	}
	idx := tc.Indices()
	if len(idx) < Quorum(len(members)) {
		return fmt.Errorf("timeout certificate: %d signatures, quorum %d", len(idx), Quorum(len(members)))
	}
	domain, payload := TimeoutDomain(core.ID(string(binding))), TimeoutPayload(tc.Height, tc.View)
	for k, i := range idx {
		if i >= len(members) {
			return fmt.Errorf("timeout certificate: signer outside member set")
		}
		if e := ctx.Err(); e != nil {
			return e
		}
		if e := verifier.Verify(ctx, members[i].Key, domain, payload, tc.Signatures[k]); e != nil {
			return fmt.Errorf("timeout certificate: member %d: %w", i, e)
		}
	}
	return nil
}

func (r *Rules) Draft(ctx context.Context, parent composed.Envelope, h composed.Header) ([]byte, error) {
	_, b, e := r.Expected(ctx, parent, h)
	return b, localSchedule(e)
}
func (r *Rules) ValidateCandidate(ctx context.Context, _ core.ChainStore, parent, b composed.Envelope) error {
	m, expected, e := r.Expected(ctx, parent, b.Header)
	if e != nil {
		return e
	}
	if composed.IsPlaceholder(b) {
		return r.validatePlaceholder(b, expected)
	}
	if r.StartupPlaceholder(b.Header.Height) {
		return &ScheduleError{Reason: "startup requires a placeholder block"}
	}
	if !bytes.Equal(expected, b.Header.Consensus) || (b.Header.Type != composed.ShardBlockType && !bytes.Equal(b.Header.Producer, []byte(m.ID))) {
		return &ScheduleError{Reason: "invalid member/position/set"}
	}
	if len(b.Header.Timeout) != 0 && (len(b.Transactions) != 0 || len(b.References) != 0) {
		return fmt.Errorf("PoA fill block carries user transactions")
	}
	return r.verifyTimeout(ctx, parent, b.Header)
}

// validatePlaceholder checks a placeholder block: accepted only when the rule opts in,
// at the exact slot position in the parent's view (Expected), without
// transactions. Finality and links are checked by the protocol.
func (r *Rules) validatePlaceholder(b composed.Envelope, expected []byte) error {
	if !r.cfg.PlaceholderBlocks {
		return &ScheduleError{Reason: "placeholder blocks are not enabled"}
	}
	if !bytes.Equal(expected, b.Header.Consensus) {
		return &ScheduleError{Reason: "invalid placeholder block position/set"}
	}
	if len(b.Transactions) != 0 || len(b.References) != 0 {
		return fmt.Errorf("PoA placeholder block carries user transactions")
	}
	return nil
}

// Signing binds the entire execution-finalized header and exact chain binding.
func Signing(h composed.Header) (signcap.Domain, []byte, error) {
	if len(h.Binding) != 32 {
		return signcap.Domain{}, nil, fmt.Errorf("invalid chain binding")
	}
	b, e := wirecodec.Marshal(h)
	return signcap.Domain{Chain: core.ID(string(h.Binding)), Purpose: "composed/authority-block", Version: "1"}, b, e
}
func (r *Rules) Validate(ctx context.Context, h core.ChainStore, parent, b composed.Envelope, sealed bool) error {
	if e := r.ValidateCandidate(ctx, h, parent, b); e != nil {
		if !sealed {
			return localSchedule(e)
		}
		return e
	}
	// A member may otherwise sign blocks for its own far-future heights. This
	// is an admission check against the local clock; such blocks become
	// acceptable once the clock reaches them.
	if sealed && b.Header.Timestamp > r.cfg.Clock().Unix()+r.cfg.FutureDrift {
		return fmt.Errorf("PoA block too far in future")
	}
	if !sealed {
		if len(b.Proof) != 0 {
			return fmt.Errorf("proposal already sealed")
		}
		return nil
	}
	if composed.IsPlaceholder(b) {
		if len(b.Proof) != 0 {
			return fmt.Errorf("PoA placeholder block carries a seal")
		}
		due, e := r.PlaceholderDue(b.Header.Height)
		if e != nil {
			return e
		}
		if r.cfg.Clock().Before(due) {
			return fmt.Errorf("PoA placeholder block before its slot is missed")
		}
		return nil // unsigned by definition; no producer to observe
	}
	m, _, e := r.Expected(ctx, parent, b.Header)
	if e != nil {
		return e
	}
	domain, payload, e := Signing(b.Header)
	if e != nil {
		return e
	}
	if e = r.deps.Verifier.Verify(ctx, m.Key, domain, payload, b.Proof); e != nil {
		return e
	}
	r.observe(m, b)
	return nil
}

// observe records a validly sealed block and reports a second, different
// block of the same producer at the same (height, view) as evidence.
func (r *Rules) observe(m valcap.Member, b composed.Envelope) {
	pos := position{b.Header.Height, b.Header.View}
	signed := SignedHeader{Header: b.Header, Proof: bytes.Clone(b.Proof)}
	r.mu.Lock()
	defer r.mu.Unlock()
	prior, ok := r.sealed[pos]
	if !ok {
		r.sealed[pos] = signed
		if pos.height > r.top {
			r.top = pos.height
			for p := range r.sealed {
				if p.height+evidenceWindow < r.top {
					delete(r.sealed, p)
				}
			}
		}
		return
	}
	if (composed.Envelope{Header: prior.Header}).ID() == b.ID() {
		return
	}
	ev := BlockEvidence{Kind: "double-block", Member: []byte(m.ID), Height: pos.height, View: pos.view, A: prior, B: signed}
	for _, x := range r.evidence {
		if x.Height == ev.Height && x.View == ev.View && (composed.Envelope{Header: x.B.Header}).ID() == b.ID() {
			return
		}
	}
	r.evidence = append(r.evidence, ev)
	if r.cfg.EvidenceFile == "" {
		return
	}
	line, _ := wirecodec.Marshal(ev)
	f, e := os.OpenFile(r.cfg.EvidenceFile, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if e != nil {
		return
	}
	_, _ = f.Write(line)
	_ = f.Sync()
	_ = f.Close()
}

// BlockEvidence returns the double-block proofs detected so far.
func (r *Rules) BlockEvidence() []BlockEvidence {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]BlockEvidence(nil), r.evidence...)
}

var _ composed.Rule = (*Rules)(nil)
var _ composed.ViewRule = (*Rules)(nil)

// AllowsSideBranchPruning declares that authority validation reads only the
// parent envelope and never other historical blocks (cap/chain.SideBranchPruning).
func (r *Rules) AllowsSideBranchPruning() bool { return true }

// MembershipID binds a checkpoint committee to the production roster.
func (r *Rules) MembershipID() core.ID { return r.deps.Members.Identity() }

// Verify checks a locally produced proof with the configured authority suite.
func (r *Rules) Verify(ctx context.Context, k signcap.PublicKey, d signcap.Domain, p, s []byte) error {
	return r.deps.Verifier.Verify(ctx, k, d, p, s)
}
