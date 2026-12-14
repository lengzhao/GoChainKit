// The PoA sealer holds local signing authority separately from consensus validation.
package poa

import (
	"bytes"
	"context"
	"fmt"
	"github.com/lengzhao/GoChainKit/cap/observe"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"

	"sync"
	"time"
)

type SealingRule interface {
	Slot(int64) (uint64, error)
	Expected(context.Context, composed.Envelope, composed.Header) (valcap.Member, []byte, error)
}
type SealerDeps struct {
	Rule   SealingRule    `json:"rule"`
	Signer signcap.Signer `json:"signer"`
	// Observer optionally receives the outcome of each slot assigned to this
	// signer: signed, or missed when the slot ended without a signature.
	Observer observe.AuthorityObserver `json:"observer,omitempty"`
}
type SealerConfig struct {
	// SlotFile persists the highest signed slot before every signature, so a
	// restarted sealer never signs a second block for the same slot. Empty
	// keeps the guard in memory only (tests and throwaway devnets).
	SlotFile string           `json:"slotFile,omitempty"`
	Clock    func() time.Time `json:"-"`
}
type slotRecord struct{ Signed uint64 }
type Sealer struct {
	deps  SealerDeps
	clock func() time.Time
	// mu serializes Seal so that at most one block is signed per slot. signed
	// is the highest slot this sealer has produced a signature for; a reorg
	// within that slot must not cause a second, conflicting block (equivocation).
	// With SlotFile the guard is persisted before signing and reloaded on start.
	mu     sync.Mutex
	signed uint64
	record durable
	// tracked is the latest slot seen by Ready and assigned whether Ready
	// found it to be this signer's turn. When Ready first sees a later slot,
	// an assigned tracked slot that was not signed is reported as missed.
	// Slots signed are reported by Seal, at most once each (see signed).
	tracked  uint64
	assigned bool
}

func NewSealer(c SealerConfig, d SealerDeps) (*Sealer, error) {
	if d.Rule == nil || d.Signer == nil {
		return nil, fmt.Errorf("authority sealer dependencies required")
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	s := &Sealer{deps: d, clock: c.Clock, record: durable{c.SlotFile}}
	var r slotRecord
	if _, e := s.record.load(&r); e != nil {
		return nil, fmt.Errorf("authority sealer slot record: %w", e)
	}
	s.signed = r.Signed
	return s, nil
}

func (s *Sealer) lastSigned() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.signed
}

// advance closes the tracked slot once the clock reached a later one. Slots
// between two Ready calls that were never observed are not judged.
func (s *Sealer) advance(slot uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot <= s.tracked {
		return
	}
	if s.assigned && s.signed != s.tracked && s.deps.Observer != nil {
		s.deps.Observer.AuthoritySlot(false)
	}
	s.tracked, s.assigned = slot, false
}

// assign records that the current slot belongs to this signer.
func (s *Sealer) assign(slot uint64) {
	s.mu.Lock()
	if slot == s.tracked {
		s.assigned = true
	}
	s.mu.Unlock()
}

// Ready is local scheduling only; historical rule validation never uses the clock.
func (s *Sealer) Ready(ctx context.Context, parent core.Block) error {
	p, e := composed.Unwrap(parent)
	if e != nil {
		return e
	}
	now := s.clock().Unix()
	slot, e := s.deps.Rule.Slot(now)
	if e != nil {
		if _, ok := e.(*ScheduleError); ok {
			return core.ErrNoProposal
		}
		return e
	}
	s.advance(slot)
	old, e := s.deps.Rule.Slot(p.Header.Timestamp)
	if e != nil {
		return e
	}
	if slot <= old || slot <= s.lastSigned() {
		return core.ErrNoProposal
	}
	h := composed.Header{Timestamp: now}
	m, _, e := s.deps.Rule.Expected(ctx, p, h)
	if e != nil {
		return e
	}
	key, e := s.deps.Signer.PublicKey(ctx)
	if e != nil {
		return e
	}
	if key.Algorithm != m.Key.Algorithm || !bytes.Equal(key.Bytes, m.Key.Bytes) {
		return core.ErrNoProposal
	}
	s.assign(slot)
	return nil
}
func (s *Sealer) Seal(ctx context.Context, parent, b core.Block) (core.Block, error) {
	v, e := composed.Unwrap(b)
	if e != nil {
		return nil, e
	}
	slot, e := s.deps.Rule.Slot(v.Header.Timestamp)
	if e != nil {
		return nil, e
	}
	now := s.clock().Unix()
	current, e := s.deps.Rule.Slot(now)
	if e != nil {
		if _, ok := e.(*ScheduleError); ok {
			return nil, core.ErrNoProposal
		}
		return nil, e
	}
	if slot != current || v.Header.Timestamp > now {
		return nil, core.ErrNoProposal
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
		return nil, e
	}
	key, e := s.deps.Signer.PublicKey(ctx)
	if e != nil {
		return nil, e
	}
	if !bytes.Equal(v.Header.Producer, []byte(m.ID)) || !bytes.Equal(consensus, v.Header.Consensus) || key.Algorithm != m.Key.Algorithm || !bytes.Equal(key.Bytes, m.Key.Bytes) {
		return nil, core.ErrNoProposal
	}
	domain, payload, e := Signing(v.Header)
	if e != nil {
		return nil, e
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if slot <= s.signed {
		return nil, core.ErrNoProposal
	}
	// Record the slot before signing: a crash after this point can only lose
	// the slot, never sign it twice.
	if e = s.record.store(slotRecord{Signed: slot}); e != nil {
		return nil, fmt.Errorf("authority sealer slot record: %w", e)
	}
	v.Proof, e = s.deps.Signer.Sign(ctx, domain, payload)
	if e != nil {
		return nil, e
	}
	s.signed = slot
	if s.deps.Observer != nil {
		s.deps.Observer.AuthoritySlot(true)
	}
	return composed.Wrap(v)
}
