// The PoA sealer holds local signing authority separately from consensus validation.
package poa

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/observe"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/signing"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// SlotPolicy determines whether a local signer must reject expired slots.
type SlotPolicy interface {
	PlaceholderBlocks() bool
	SlotSeconds() int64
}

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
}
type SealerConfig struct {
	// SlotFile persists the highest signed (View, Height) before every
	// signature, so a restarted sealer never signs twice at one position.
	// Empty keeps the guard in memory only (tests and throwaway devnets).
	SlotFile string           `json:"slotFile,omitempty"`
	Clock    func() time.Time `json:"-"`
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
}

func NewSealer(c SealerConfig, d SealerDeps) (*Sealer, error) {
	if capability.IsNil(d.Rule) || capability.IsNil(d.Signer) {
		return nil, fmt.Errorf("authority sealer dependencies required")
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	s := &Sealer{deps: d, clock: c.Clock, record: durable{c.SlotFile}}
	if _, e := s.record.load(&s.signed); e != nil {
		return nil, fmt.Errorf("authority sealer slot record: %w", e)
	}
	// A configured producer must be able to read its key before the node
	// advertises readiness. Membership still depends on the parent state.
	if _, err := d.Signer.PublicKey(context.Background()); err != nil {
		return nil, fmt.Errorf("authority sealer public key: %w", err)
	}
	return s, nil
}

// EnsureSlot initializes the durable watermark only alongside a new ledger.
func (s *Sealer) EnsureSlot(fresh bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pos slotRecord
	exists, err := s.record.load(&pos)
	if err != nil {
		return err
	}
	if s.record.path == "" || exists == fresh || pos != s.signed {
		return fmt.Errorf("sealer slot record inconsistent with ledger startup")
	}
	if fresh {
		return s.record.store(pos)
	}
	return nil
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

// expired reports whether the slot of a header stamped ts is over under a
// rule with placeholder blocks: its placeholder block may already fill it, and a member
// signing it late (e.g. restarting behind the clock) would replace the
// history built meanwhile. Rules without placeholder blocks never expire slots.
func (s *Sealer) expired(ts int64) bool {
	r, ok := s.deps.Rule.(SlotPolicy)
	return ok && r.PlaceholderBlocks() && s.clock().Unix() >= ts+r.SlotSeconds()
}

// Ready is local scheduling only; historical rule validation never uses the
// clock. The next height on parent is due once the clock reaches its exact
// timestamp; without placeholder blocks a node behind the clock produces
// consecutive heights at once, with them only the current slot is signed.
func (s *Sealer) startup(height uint64) bool {
	r, ok := s.deps.Rule.(interface{ StartupPlaceholder(uint64) bool })
	return ok && r.StartupPlaceholder(height)
}
func (s *Sealer) Ready(ctx context.Context, parent core.Block) error {
	p, e := composed.Unwrap(parent)
	if e != nil {
		return e
	}
	h := composed.Header{Height: p.Header.Height + 1}
	if s.startup(h.Height) {
		return core.ErrNoProposal
	}
	if e = s.deps.Rule.Position(ctx, p, &h); e != nil {
		return e
	}
	if h.Timestamp > s.clock().Unix() || s.expired(h.Timestamp) {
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
	if s.startup(v.Header.Height) {
		return nil, core.ErrNoProposal
	}
	if v.Header.Timestamp > s.clock().Unix() || s.expired(v.Header.Timestamp) {
		return nil, core.ErrNoProposal // never sign a future or expired height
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
	if len(v.Header.Producer) == 0 || (v.Header.Type != composed.ShardBlockType && !bytes.Equal(v.Header.Producer, []byte(m.ID))) || !bytes.Equal(consensus, v.Header.Consensus) || key.Algorithm != m.Key.Algorithm || !bytes.Equal(key.Bytes, m.Key.Bytes) {
		return nil, core.ErrNoProposal
	}
	if len(v.Header.Timeout) != 0 && (len(v.Transactions) != 0 || len(v.References) != 0) {
		return nil, fmt.Errorf("fill block with user transactions")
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
	if verifier, ok := s.deps.Rule.(signcap.Verifier); ok {
		v.Proof, e = signing.Member(ctx, s.deps.Signer, verifier, m.Key, domain, payload)
	} else {
		v.Proof, e = signing.Compatible(ctx, s.deps.Signer, m.Key, domain, payload)
	}
	if e != nil {
		return nil, e
	}
	if s.deps.Observer != nil {
		s.deps.Observer.AuthoritySlot(true)
	}
	return composed.Wrap(v)
}
