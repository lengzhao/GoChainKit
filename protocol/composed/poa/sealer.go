// The PoA sealer holds local signing authority separately from consensus validation.
package poa

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/observe"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

type SealingRule interface {
	Position(context.Context, composed.Envelope, *composed.Header) error
	Expected(context.Context, composed.Envelope, composed.Header) (valcap.Member, []byte, error)
}
type SealerDeps struct {
	Rule   SealingRule    `json:"rule"`
	Signer signcap.Signer `json:"signer"`
	// Observer optionally receives the outcome of each position assigned to
	// this signer: signed, or missed when the chain moved past it unsigned.
	Observer observe.AuthorityObserver `json:"observer,omitempty"`
	// Support, with SupportMajority, gates signing on child signer support
	// (S5.5 experiment, see SealerConfig.SupportMajority).
	Support ChildSupport `json:"support,omitempty"`
}

// ChildSupport reports whether a block's references, except to the skipped
// neighbors, carry need distinct signers in their own shards.
type ChildSupport interface {
	SupportedExcept(ctx context.Context, b core.Block, need int, skip ...uint32) error
}
type SealerConfig struct {
	// SlotFile persists the highest signed (View, Height) before every
	// signature, so a restarted sealer never signs twice at one position.
	// Empty keeps the guard in memory only (tests and throwaway devnets).
	SlotFile string           `json:"slotFile,omitempty"`
	Clock    func() time.Time `json:"-"`
	// SupportMajority > 0 (S5.5 experiment, not the default protocol): the
	// member signs a block only when every reference to a child shard (all
	// neighbors but SupportParent) has SupportMajority distinct signers in
	// that child. Its signature then attests its children's support, so a
	// parent counting this shard's signers transitively counts support of
	// the whole subtree. Never waits on finality or on the parent. Unsigned
	// placeholders fill the slot instead.
	SupportMajority int     `json:"supportMajority,omitempty"`
	SupportParent   *uint32 `json:"supportParent,omitempty"`
}

// slotRecord orders positions lexicographically by (View, Height): within a
// view heights strictly increase; a higher view (rebuilding after a timeout
// certificate) may sign a lower height, never the same position twice
// (consensus.md §3.5).
type slotRecord struct{ View, Height uint64 }

func (a slotRecord) after(b slotRecord) bool {
	return a.View > b.View || a.View == b.View && a.Height > b.Height
}

type Sealer struct {
	deps  SealerDeps
	clock func() time.Time
	// mu serializes Seal so that at most one block is signed per position.
	// With SlotFile the record is persisted before signing and reloaded on
	// start; it is never reset, whatever happens to the ledger.
	mu     sync.Mutex
	signed slotRecord
	record durable
	// assigned is the latest position Ready found to be this signer's; once
	// the chain moves past its height unsigned it is reported as missed.
	assigned *slotRecord
	need     int
	skip     []uint32
	// Refused counts blocks not signed for lack of child support.
	Refused int
}

func NewSealer(c SealerConfig, d SealerDeps) (*Sealer, error) {
	if d.Rule == nil || d.Signer == nil {
		return nil, fmt.Errorf("authority sealer dependencies required")
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.SupportMajority > 0 && d.Support == nil {
		return nil, fmt.Errorf("authority sealer: support gating needs a support source")
	}
	s := &Sealer{deps: d, clock: c.Clock, record: durable{c.SlotFile}, need: c.SupportMajority}
	if c.SupportParent != nil {
		s.skip = []uint32{*c.SupportParent}
	}
	if _, e := s.record.load(&s.signed); e != nil {
		return nil, fmt.Errorf("authority sealer slot record: %w", e)
	}
	return s, nil
}

// Signed returns the highest signed position.
func (s *Sealer) Signed() (view, height uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signed.View, s.signed.Height
}

// track reports a missed assignment once the chain moved past it, then
// remembers next (nil: not this signer's turn).
func (s *Sealer) track(parentHeight uint64, next *slotRecord) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a := s.assigned; a != nil && parentHeight >= a.Height && (next == nil || *next != *a) {
		if s.signed != *a && s.deps.Observer != nil {
			s.deps.Observer.AuthoritySlot(false)
		}
		s.assigned = nil
	}
	if next != nil {
		s.assigned = next
	}
}

// Ready is local scheduling only; historical rule validation never uses the
// clock. The next height on parent is due once the clock reaches its exact
// timestamp; a node behind the clock produces consecutive heights at once.
func (s *Sealer) Ready(ctx context.Context, parent core.Block) error {
	p, e := composed.Unwrap(parent)
	if e != nil {
		return e
	}
	h := composed.Header{Height: p.Header.Height + 1}
	if e = s.deps.Rule.Position(ctx, p, &h); e != nil {
		return e
	}
	if h.Timestamp > s.clock().Unix() {
		s.track(p.Header.Height, nil)
		return core.ErrNoProposal
	}
	m, _, e := s.deps.Rule.Expected(ctx, p, h)
	if e != nil {
		return localSchedule(e)
	}
	key, e := s.deps.Signer.PublicKey(ctx)
	if e != nil {
		return e
	}
	if key.Algorithm != m.Key.Algorithm || !bytes.Equal(key.Bytes, m.Key.Bytes) {
		s.track(p.Header.Height, nil)
		return core.ErrNoProposal
	}
	pos := slotRecord{h.View, h.Height}
	s.track(p.Header.Height, &pos)
	s.mu.Lock()
	defer s.mu.Unlock()
	if !pos.after(s.signed) {
		return core.ErrNoProposal
	}
	return nil
}

func (s *Sealer) Seal(ctx context.Context, parent, b core.Block) (core.Block, error) {
	v, e := composed.Unwrap(b)
	if e != nil {
		return nil, e
	}
	if v.Header.Timestamp > s.clock().Unix() {
		return nil, core.ErrNoProposal // never sign a future height
	}
	if len(v.Header.StateRoot) != 32 || len(v.Header.ReceiptsRoot) != 32 {
		return nil, fmt.Errorf("execution-finalized header required")
	}
	old, e := composed.Unwrap(parent)
	if e != nil {
		return nil, e
	}
	if !bytes.Equal(v.Header.Parent, []byte(parent.ID())) {
		return nil, core.ErrConflict
	}
	m, consensus, e := s.deps.Rule.Expected(ctx, old, v.Header)
	if e != nil {
		return nil, localSchedule(e)
	}
	key, e := s.deps.Signer.PublicKey(ctx)
	if e != nil {
		return nil, e
	}
	if !bytes.Equal(v.Header.Producer, []byte(m.ID)) || !bytes.Equal(consensus, v.Header.Consensus) || key.Algorithm != m.Key.Algorithm || !bytes.Equal(key.Bytes, m.Key.Bytes) {
		return nil, core.ErrNoProposal
	}
	if len(v.Header.Timeout) != 0 && (len(v.Transactions) != 0 || len(v.References) != 0) {
		return nil, fmt.Errorf("fill block with user transactions")
	}
	if s.need > 0 {
		if e := s.childSupport(ctx, parent, b); e != nil {
			s.mu.Lock()
			s.Refused++
			s.mu.Unlock()
			return nil, fmt.Errorf("%w: child support: %v", core.ErrNoProposal, e)
		}
	}
	domain, payload, e := Signing(v.Header)
	if e != nil {
		return nil, e
	}
	pos := slotRecord{v.Header.View, v.Header.Height}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !pos.after(s.signed) {
		return nil, core.ErrNoProposal
	}
	// Record the position before signing: a crash after this point can only
	// lose the position, never sign it twice.
	if e = s.record.store(pos); e != nil {
		return nil, fmt.Errorf("authority sealer slot record: %w", e)
	}
	s.signed = pos
	v.Proof, e = s.deps.Signer.Sign(ctx, domain, payload)
	if e != nil {
		return nil, e
	}
	if s.deps.Observer != nil {
		s.deps.Observer.AuthoritySlot(true)
	}
	return composed.Wrap(v)
}

// childSupport checks b's child references. It also covers every earlier
// reference of b's chain on those edges — the unsigned placeholders right
// before b and any block signed without checking (a faulty member) — by
// reference continuity, without walking back or keeping state:
//
//   - every block in the local ledger passed validateLinks, so on each
//     Referencing edge its reference's parent is its parent block's
//     reference (VerifyReference with prev, CV-18); an edge never leaves
//     the Referencing state and a direction always names the same
//     neighbor; Draft builds b's references the same way. So on the local
//     chain the references of one edge form one child chain: each earlier
//     reference is an ancestor of b's;
//   - support is monotone along a child chain: an ancestor of a canonical
//     block is canonical, and its signers (per epoch, shardcap.Support)
//     include those of the descendant; an earlier epoch is covered by any
//     later one (Met), never pooled.
//
// Hence b's references supported in the current view imply every earlier
// reference supported in the same view, whatever signed the blocks between.
// Nothing is cached, so restarts and child reorgs need no extra handling:
// after a child reorg the old references are no longer canonical, b's
// draft cannot continue them (VerifyReference fails) and the chain rolls
// back first.
func (s *Sealer) childSupport(ctx context.Context, _, b core.Block) error {
	return s.deps.Support.SupportedExcept(ctx, b, s.need, s.skip...)
}
