// Package memory implements a format-independent bounded transaction pool.
package mempool

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
	"slices"
	"sync"
	"time"
)

type MemoryConfig struct {
	MaxTransactions int `json:"maxTransactions"`
	MaxBytes        int `json:"maxBytes"`
	// The fields below take effect only with stateful admission: a ledger
	// dependency and a protocol implementing core.AdmissionChecker. Zero or
	// empty selects the default.
	//
	// MaxDeferred bounds entries not executable at head; default
	// max(1, maxTransactions/4). A new deferred entry beyond it evicts the
	// oldest deferred entry.
	MaxDeferred int `json:"maxDeferred"`
	// DeferredTTL evicts entries that stay deferred this long; default 10m,
	// at most 24h.
	DeferredTTL string `json:"deferredTTL"`
	// MaxPerSender bounds entries sharing one Admission.Sender; default 64.
	MaxPerSender int `json:"maxPerSender"`
	// NonceWindow rejects entries more than this many sequence predecessors
	// ahead of head state; default 64.
	NonceWindow uint64 `json:"nonceWindow"`
	// RecheckBudget bounds how many entries one Add, Candidates or Executable
	// call reclassifies after the head moves; default 256. Entries beyond it
	// keep their previous classification and are rechecked by later calls,
	// least recently checked first. Block building does not depend on it:
	// execution still disposes of entries that became invalid.
	RecheckBudget int `json:"recheckBudget"`
}

const (
	defaultDeferredTTL  = 10 * time.Minute
	maxDeferredTTL      = 24 * time.Hour
	defaultMaxPerSender = 64
	defaultNonceWindow  = 64
	defaultRecheck      = 256
)

// Deps.Ledger is optional. With it and a protocol implementing
// core.AdmissionChecker, every Add classifies the transaction against the
// canonical head, and entries are reclassified after the head moves. Without
// either, the pool keeps stateless admission.
type Deps struct {
	Protocol core.TransactionProtocol `json:"protocol"`
	Ledger   core.LedgerReader        `json:"ledger,omitempty"`
	// Observer optionally counts admission rejections (full or invalid).
	Observer observe.MempoolObserver `json:"observer,omitempty"`
}
type entry struct {
	id   core.ID
	data []byte
	// head is the canonical head the classification below was made against.
	head     core.ID
	deferred bool
	sender   string
	since    time.Time // when the entry last became deferred
	checked  uint64    // classification sequence; lower was checked earlier
}
type pool struct {
	mu                  sync.Mutex
	maintain            sync.Mutex // serializes rechecks; always acquired before mu
	cfg                 MemoryConfig
	ttl                 time.Duration
	protocol            core.TransactionProtocol
	ledger              core.LedgerReader
	admissionConfigured bool
	checker             core.AdmissionChecker
	observer            observe.MempoolObserver
	now                 func() time.Time
	entries             []entry // arrival order
	ids                 map[core.ID]bool
	bytes               int
	deferred            int
	senders             map[string]int
	seq                 uint64 // last classification sequence number
}

func NewMemory(cfg MemoryConfig, deps Deps) (core.Mempool, error) {
	admissionConfigured := deps.Ledger != nil || cfg.MaxDeferred != 0 || cfg.DeferredTTL != "" || cfg.MaxPerSender != 0 || cfg.NonceWindow != 0 || cfg.RecheckBudget != 0
	if capability.IsNil(deps.Protocol) || cfg.MaxTransactions <= 0 || cfg.MaxBytes <= 0 {
		return nil, fmt.Errorf("mempool/memory: protocol and positive limits required")
	}
	if err := deps.Protocol.Protocol().Validate(); err != nil {
		return nil, err
	}
	if cfg.MaxDeferred == 0 {
		cfg.MaxDeferred = max(1, cfg.MaxTransactions/4)
	}
	if cfg.MaxPerSender == 0 {
		cfg.MaxPerSender = defaultMaxPerSender
	}
	if cfg.NonceWindow == 0 {
		cfg.NonceWindow = defaultNonceWindow
	}
	if cfg.RecheckBudget == 0 {
		cfg.RecheckBudget = defaultRecheck
	}
	if cfg.MaxDeferred < 0 || cfg.MaxDeferred > cfg.MaxTransactions || cfg.MaxPerSender < 0 || cfg.RecheckBudget < 0 {
		return nil, fmt.Errorf("mempool/memory: maxDeferred must be 1..maxTransactions, maxPerSender and recheckBudget positive")
	}
	ttl := defaultDeferredTTL
	if cfg.DeferredTTL != "" {
		var err error
		if ttl, err = time.ParseDuration(cfg.DeferredTTL); err != nil || ttl <= 0 || ttl > maxDeferredTTL {
			return nil, fmt.Errorf("mempool/memory: deferredTTL must be a duration in (0, 24h]")
		}
	}
	p := &pool{admissionConfigured: admissionConfigured, cfg: cfg, ttl: ttl, protocol: deps.Protocol, observer: deps.Observer, now: time.Now, ids: make(map[core.ID]bool), senders: make(map[string]int)}
	if !capability.IsNil(deps.Ledger) {
		if deps.Ledger.LedgerID() == nil {
			return nil, core.ErrLedgerMismatch
		}
		if err := core.RequireCompatible(deps.Protocol.Protocol(), deps.Ledger); err != nil {
			return nil, err
		}
		if checker, ok := deps.Protocol.(core.AdmissionChecker); ok {
			p.ledger, p.checker = deps.Ledger, checker
		}
	}
	return p, nil
}
func (p *pool) Protocol() core.ProtocolDescriptor { return p.protocol.Protocol() }

// headView is one canonical head block and its snapshot.
type headView struct {
	id    core.ID
	block core.Block
	state core.StateReader
}

func (p *pool) openHead(ctx context.Context) (headView, error) {
	id, err := p.ledger.Head(ctx)
	if err != nil {
		return headView{}, err
	}
	b, err := p.ledger.Block(ctx, id)
	if err != nil {
		return headView{}, err
	}
	if b == nil || b.ID() != id {
		return headView{}, fmt.Errorf("mempool/memory: head identity mismatch")
	}
	s, err := p.ledger.Snapshot(ctx, id)
	if err != nil {
		return headView{}, err
	}
	return headView{id, b, s}, nil
}

// classify returns the admission at head. A permanently invalid transaction
// yields an error whose only cause is core.ErrInvalidTransaction (see
// invalidAtHead), so HTTP reports 422 and sync treats it as a peer fault.
func (p *pool) classify(ctx context.Context, h headView, t core.Transaction) (core.Admission, error) {
	a, err := p.checker.CheckAdmission(ctx, p.ledger, h.block, h.state, t)
	if err != nil {
		if ctx.Err() == nil && errors.Is(err, core.ErrInvalidTransaction) {
			return a, fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
		}
		return a, err
	}
	if a.Gap > p.cfg.NonceWindow {
		return a, fmt.Errorf("%w: %d missing predecessors exceed window %d", core.ErrInvalidTransaction, a.Gap, p.cfg.NonceWindow)
	}
	return a, nil
}
func invalidAtHead(err error) bool {
	one, ok := err.(interface{ Unwrap() error })
	return ok && one.Unwrap() == core.ErrInvalidTransaction
}

func (p *pool) Add(ctx context.Context, t core.Transaction) error {
	err := p.add(ctx, t)
	if err != nil && p.observer != nil {
		if errors.Is(err, core.ErrFull) {
			p.observer.MempoolRejected(observe.MempoolFull)
		} else if errors.Is(err, core.ErrInvalidTransaction) {
			p.observer.MempoolRejected(observe.MempoolInvalid)
		}
	}
	return err
}
func (p *pool) add(ctx context.Context, t core.Transaction) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if t == nil || t.ID() == "" {
		return core.ErrInvalidTransaction
	}
	if err := p.protocol.ValidateTransaction(ctx, t); err != nil {
		return fmt.Errorf("%w: %v", core.ErrInvalidTransaction, err)
	}
	data, err := p.protocol.EncodeTransaction(t)
	if err != nil {
		return err
	}
	owned, err := p.protocol.DecodeTransaction(data)
	if err != nil {
		return err
	}
	if owned == nil || owned.ID() != t.ID() {
		return fmt.Errorf("transaction codec changed identity")
	}
	e := entry{id: owned.ID(), data: bytes.Clone(data)}
	if p.checker != nil {
		if err := p.refresh(ctx); err != nil {
			return err
		}
		p.mu.Lock()
		known := p.ids[e.id]
		p.mu.Unlock()
		if known {
			return nil
		}
		h, err := p.openHead(ctx)
		if err != nil {
			return err
		}
		a, err := p.classify(ctx, h, owned)
		if closeErr := h.state.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		e.head, e.deferred, e.sender = h.id, a.Deferred, a.Sender
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if p.ids[e.id] {
		return nil
	}
	now := p.now()
	p.expire(now)
	if len(e.data) > p.cfg.MaxBytes || e.sender != "" && p.senders[e.sender] >= p.cfg.MaxPerSender {
		return core.ErrFull
	}
	// Only deferred entries are evicted, oldest first, and only when the new
	// entry then fits; executable entries are never displaced.
	need := 0
	if e.deferred {
		need = p.deferred - p.cfg.MaxDeferred + 1
	}
	fits := func(n, freed int) bool {
		return n >= need && len(p.entries)-n < p.cfg.MaxTransactions && len(e.data) <= p.cfg.MaxBytes-p.bytes+freed
	}
	n, freed := 0, 0
	for _, old := range p.entries {
		if fits(n, freed) {
			break
		}
		if old.deferred {
			n++
			freed += len(old.data)
		}
	}
	if !fits(n, freed) {
		return core.ErrFull
	}
	p.evictOldestDeferred(n)
	if e.deferred {
		e.since = now
	}
	p.seq++
	e.checked = p.seq
	p.entries = append(p.entries, e)
	p.ids[e.id] = true
	p.bytes += len(e.data)
	p.account(e, 1)
	return nil
}

func (p *pool) account(e entry, delta int) {
	if e.deferred {
		p.deferred += delta
	}
	if e.sender != "" {
		p.senders[e.sender] += delta
		if p.senders[e.sender] == 0 {
			delete(p.senders, e.sender)
		}
	}
}

// filter keeps entries for which keep returns true; callers hold mu.
func (p *pool) filter(keep func(entry) bool) {
	kept := p.entries[:0]
	for _, e := range p.entries {
		if keep(e) {
			kept = append(kept, e)
		} else {
			delete(p.ids, e.id)
			p.bytes -= len(e.data)
			p.account(e, -1)
		}
	}
	clear(p.entries[len(kept):])
	p.entries = kept
}
func (p *pool) evictOldestDeferred(n int) {
	if n <= 0 {
		return
	}
	p.filter(func(e entry) bool {
		if e.deferred && n > 0 {
			n--
			return false
		}
		return true
	})
}
func (p *pool) expire(now time.Time) {
	if p.deferred == 0 {
		return
	}
	p.filter(func(e entry) bool { return !e.deferred || now.Sub(e.since) < p.ttl })
}

// refresh reclassifies at most RecheckBudget entries checked against another
// head, least recently checked first, evicting those now permanently invalid.
// Checks run outside mu; results apply only to entries still present and not
// reclassified meanwhile. Entries beyond the budget keep their previous
// classification until a later call reaches them.
func (p *pool) refresh(ctx context.Context) error {
	p.maintain.Lock()
	defer p.maintain.Unlock()
	head, err := p.ledger.Head(ctx)
	if err != nil {
		return err
	}
	var work []entry
	p.mu.Lock()
	p.expire(p.now())
	for _, e := range p.entries {
		if e.head != head {
			work = append(work, entry{id: e.id, data: e.data, checked: e.checked})
		}
	}
	p.mu.Unlock()
	if len(work) > p.cfg.RecheckBudget {
		slices.SortStableFunc(work, func(a, b entry) int { return cmp.Compare(a.checked, b.checked) })
		work = work[:p.cfg.RecheckBudget]
	}
	if len(work) == 0 {
		return nil
	}
	h, err := p.openHead(ctx)
	if err != nil {
		return err
	}
	defer h.state.Close()
	type result struct {
		valid bool
		a     core.Admission
	}
	results := make(map[core.ID]result, len(work))
	for _, w := range work {
		t, err := p.protocol.DecodeTransaction(w.data)
		if err != nil {
			return err
		}
		a, err := p.classify(ctx, h, t)
		if err != nil && !invalidAtHead(err) {
			return err
		}
		results[w.id] = result{err == nil, a}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	p.filter(func(e entry) bool {
		r, ok := results[e.id]
		return !ok || e.head == h.id || r.valid
	})
	for i := range p.entries {
		e := &p.entries[i]
		r, ok := results[e.id]
		if !ok || e.head == h.id {
			continue
		}
		p.account(*e, -1)
		if r.a.Deferred && !e.deferred {
			e.since = now
		}
		e.head, e.deferred, e.sender = h.id, r.a.Deferred, r.a.Sender
		p.seq++
		e.checked = p.seq
		p.account(*e, 1)
	}
	// Entries that turned deferred still respect the deferred bound.
	p.evictOldestDeferred(p.deferred - p.cfg.MaxDeferred)
	return nil
}

func (p *pool) Candidates(ctx context.Context) ([]core.Transaction, error) {
	return p.list(ctx, false)
}

// Executable lists entries whose latest classification is executable, for
// propagation; deferred entries stay local.
func (p *pool) Executable(ctx context.Context) ([]core.Transaction, error) {
	return p.list(ctx, true)
}

// Stats reads counters only; it never reclassifies entries.
func (p *pool) Stats() core.MempoolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	return core.MempoolStats{Transactions: len(p.entries), Deferred: p.deferred, Bytes: p.bytes}
}

func (p *pool) list(ctx context.Context, executable bool) ([]core.Transaction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.checker != nil {
		if err := p.refresh(ctx); err != nil {
			return nil, err
		}
	}
	p.mu.Lock()
	var selected [][]byte
	for _, e := range p.entries {
		if !executable || !e.deferred {
			selected = append(selected, bytes.Clone(e.data))
		}
	}
	p.mu.Unlock()
	var out []core.Transaction
	for _, data := range selected {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		t, err := p.protocol.DecodeTransaction(data)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}
func (p *pool) Remove(ctx context.Context, ids []core.ID) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	remove := make(map[core.ID]bool, len(ids))
	for _, id := range ids {
		remove[id] = true
	}
	p.filter(func(e entry) bool { return !remove[e.id] })
	return nil
}

var (
	_ core.MempoolInspector  = (*pool)(nil)
	_ core.ExecutableMempool = (*pool)(nil)
)
