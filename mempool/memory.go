// Package memory implements a format-independent bounded transaction pool.
package mempool

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/observe"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/mempool/policy"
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
	// oldest deferred entry by default.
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
	Policy   policy.Policy            `json:"policy,omitempty"`
	Protocol core.TransactionProtocol `json:"protocol"`
	Ledger   core.LedgerReader        `json:"ledger,omitempty"`
	// Observer optionally counts admission rejections (full or invalid).
	Observer observe.MempoolObserver `json:"observer,omitempty"`
}

// Replaceable is opt-in local pool policy. Keys must include the transaction
// domain and identify one mutually exclusive slot. Empty keys opt out.
type Replaceable interface {
	ReplacementKey() string
	CanReplace(core.Transaction) bool
}

type entry struct {
	slot string
	id   core.ID
	data []byte
	// tx is the decoded transaction. Transactions are immutable
	// (core.Transaction), so listings share it instead of decoding — and
	// re-verifying — every entry on each call: replication lists the pool
	// for every peer on every round.
	tx core.Transaction
	// head is the canonical head the classification below was made against.
	head     core.ID
	deferred bool
	blocked  bool
	reason   string
	sender   string
	gap      uint64    // missing predecessors at head (Admission.Gap)
	since    time.Time // when the entry last became deferred
	order    uint64    // stable arrival order across rechecks
	checked  uint64    // classification sequence; lower was checked earlier
}

func (e entry) metadata() policy.Entry {
	return policy.Entry{ID: e.id, Sender: e.sender, Bytes: len(e.data), Gap: e.gap}
}

type pool struct {
	journal             *journal
	policy              policy.Policy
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
	slots               map[string]int
	bytes               int
	deferred            int
	senders             map[string]int
	seq                 uint64 // last classification sequence number
}

func NewMemory(cfg MemoryConfig, deps Deps) (core.Mempool, error) {
	p, err := newPool(cfg, deps)
	if err != nil {
		return nil, err
	}
	return p, nil
}
func newPool(cfg MemoryConfig, deps Deps) (*pool, error) {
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
	p := &pool{admissionConfigured: admissionConfigured, cfg: cfg, ttl: ttl, protocol: deps.Protocol, observer: deps.Observer, now: time.Now, slots: make(map[string]int), ids: make(map[core.ID]bool), senders: make(map[string]int)}
	if !capability.IsNil(deps.Policy) {
		p.policy = deps.Policy
	}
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
	// Each transaction reaches a member from up to every peer; a pooled ID
	// was fully checked on entry, so repeats skip validation and refresh.
	p.mu.Lock()
	if err := p.journal.status(); err != nil {
		p.mu.Unlock()
		return err
	}
	known := p.ids[t.ID()]
	p.mu.Unlock()
	if known {
		return nil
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
	e := entry{id: owned.ID(), data: bytes.Clone(data), tx: owned}
	if p.checker != nil {
		if err := p.refresh(ctx); err != nil {
			return err
		}
		p.mu.Lock()
		if err := p.journal.status(); err != nil {
			p.mu.Unlock()
			return err
		}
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
		e.reason = a.Reason
		e.blocked = a.Blocked
		e.head, e.deferred, e.sender, e.gap = h.id, a.Deferred, a.Sender, a.Gap
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := p.journal.status(); err != nil {
		return err
	}
	if p.ids[e.id] {
		return nil
	}
	err = p.insert(e)
	if writeErr := p.flush(ctx); writeErr != nil {
		return writeErr
	}
	return err
}

// insert holds mu or runs on a private startup pool.
func (p *pool) insert(e entry) error {
	now := p.now()
	p.expire(now)
	if candidate, ok := e.tx.(Replaceable); ok {
		e.slot = candidate.ReplacementKey()
		if i, exists := p.slots[e.slot]; exists {
			old := p.entries[i]
			if old.sender != e.sender || !candidate.CanReplace(old.tx) {
				return core.ErrReplacement
			}
			if len(e.data) > p.cfg.MaxBytes-(p.bytes-len(old.data)) || e.deferred && !old.deferred && p.deferred >= p.cfg.MaxDeferred {
				return core.ErrFull
			}
			if e.deferred {
				e.since = old.since
				if !old.deferred {
					e.since = now
				}
			}
			// Keep arrival priority and deferred age. Both journal changes flush
			// in the same write transaction, even at the sender/capacity limit.
			p.seq++
			e.order, e.checked = old.order, p.seq
			p.account(old, -1)
			p.account(e, 1)
			delete(p.ids, old.id)
			p.ids[e.id] = true
			p.bytes += len(e.data) - len(old.data)
			p.entries[i] = e
			if p.journal != nil {
				p.journal.drop(old.id)
				p.journal.record(e)
			}
			return nil
		}
	}
	if len(e.data) > p.cfg.MaxBytes || e.sender != "" && p.senders[e.sender] >= p.cfg.MaxPerSender {
		return core.ErrFull
	}
	// Only deferred entries are evicted, oldest first by default, and only when the new
	// entry then fits; executable entries are never displaced.
	need := 0
	if e.deferred {
		need = p.deferred - p.cfg.MaxDeferred + 1
	}
	fits := func(n, freed int) bool {
		return n >= need && len(p.entries)-n < p.cfg.MaxTransactions && len(e.data) <= p.cfg.MaxBytes-p.bytes+freed
	}
	if !fits(0, 0) && !p.evictUntil(fits) {
		return core.ErrFull
	}
	if e.deferred && e.since.IsZero() {
		e.since = now
	}
	p.seq++
	e.checked = p.seq
	e.order = p.seq
	if p.journal != nil {
		p.journal.record(e)
	}
	if e.slot != "" {
		p.slots[e.slot] = len(p.entries)
	}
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
			if e.slot != "" {
				p.slots[e.slot] = len(kept)
			}
			kept = append(kept, e)
		} else {
			if p.journal != nil {
				p.journal.drop(e.id)
			}
			delete(p.slots, e.slot)
			delete(p.ids, e.id)
			p.bytes -= len(e.data)
			p.account(e, -1)
		}
	}
	clear(p.entries[len(kept):])
	p.entries = kept
}

// Plan first so an oversized admission never partially evicts the pool.
func (p *pool) evictUntil(fits func(count, freed int) bool) bool {
	if p.deferred == 0 {
		return false
	}
	// FIFO needs only a count and no auxiliary storage.
	if p.policy == nil {
		n, freed := 0, 0
		for _, e := range p.entries {
			if !e.deferred {
				continue
			}
			n++
			freed += len(e.data)
			if fits(n, freed) {
				p.filter(func(e entry) bool {
					if !e.deferred || n == 0 {
						return true
					}
					n--
					return false
				})
				return true
			}
		}
		return false
	}
	victims := make([]policy.Entry, 0, p.deferred)
	for _, e := range p.entries {
		if e.deferred {
			victims = append(victims, e.metadata())
		}
	}
	slices.SortStableFunc(victims, p.policy.Eviction)
	freed := 0
	for i, v := range victims {
		freed += v.Bytes
		if !fits(i+1, freed) {
			continue
		}
		drop := make(map[core.ID]bool, i+1)
		for _, v := range victims[:i+1] {
			drop[v.ID] = true
		}
		p.filter(func(e entry) bool { return !drop[e.id] })
		return true
	}
	return false
}

func (p *pool) expire(now time.Time) {
	if p.deferred == 0 {
		return
	}
	p.filter(func(e entry) bool {
		if !e.deferred {
			return true
		}
		age := now.Sub(e.since)
		return age < p.ttl && (p.policy == nil || !p.policy.Expired(e.metadata(), age))
	})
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
	if err := p.journal.status(); err != nil {
		p.mu.Unlock()
		return err
	}
	p.expire(p.now())
	if err := p.flush(ctx); err != nil {
		p.mu.Unlock()
		return err
	}
	for _, e := range p.entries {
		if e.head != head {
			work = append(work, entry{id: e.id, data: e.data, tx: e.tx, checked: e.checked})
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
		a, err := p.classify(ctx, h, w.tx)
		if err != nil && !invalidAtHead(err) {
			return err
		}
		results[w.id] = result{err == nil, a}
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.journal.status(); err != nil {
		return err
	}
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
		changed := r.a.Deferred != e.deferred
		if changed {
			e.since = time.Time{}
			if r.a.Deferred {
				e.since = now
			}
		}
		e.reason = r.a.Reason
		e.blocked = r.a.Blocked
		e.head, e.deferred, e.sender, e.gap = h.id, r.a.Deferred, r.a.Sender, r.a.Gap
		p.seq++
		e.checked = p.seq
		p.account(*e, 1)
		if changed && p.journal != nil {
			p.journal.record(*e)
		}
	}
	// Entries that turned deferred still respect the deferred bound.
	if excess := p.deferred - p.cfg.MaxDeferred; excess > 0 {
		p.evictUntil(func(n, _ int) bool { return n >= excess })
	}
	return p.flush(ctx)
}

// Candidates lists every entry in an order that executes: entries executable
// at head first, then each sender's pooled successors by distance from the
// head nonce, then the remaining entries (deferred for other reasons, or
// classified against an older head) in arrival order. Arrival order alone put
// deferred entries amid executable ones, and the builder re-executed its
// draft once per deferred entry until it ran out of its slot (shard 04).
func (p *pool) Candidates(ctx context.Context) ([]core.Transaction, error) {
	return p.list(ctx, false)
}

// Executable lists, for propagation, the leading part of Candidates that can
// execute: a peer can include a pooled successor once it has the
// predecessors, which it receives in the same listing. Entries not yet
// reclassified at head are listed when they were executable before.
func (p *pool) Executable(ctx context.Context) ([]core.Transaction, error) {
	return p.list(ctx, true)
}

// PendingReason returns the last admission result without mutating the pool.
func (p *pool) PendingReason(id core.ID) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.journal.status() == nil {
		for _, e := range p.entries {
			if e.id == id && e.deferred {
				return e.reason
			}
		}
	}
	return ""
}

// Stats reads counters only; it never reclassifies entries.
func (p *pool) Stats() core.MempoolStats {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.journal.status() != nil {
		return core.MempoolStats{}
	}
	return core.MempoolStats{Transactions: len(p.entries), Deferred: p.deferred, Bytes: p.bytes}
}

func (p *pool) list(ctx context.Context, executable bool) ([]core.Transaction, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.checker == nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		entries := p.entries
		if p.policy != nil {
			entries = slices.Clone(entries)
			slices.SortStableFunc(entries, func(a, b entry) int { return p.policy.Candidate(a.metadata(), b.metadata()) })
		}
		out := make([]core.Transaction, len(entries))
		for i, e := range entries {
			out[i] = e.tx
		}
		return out, nil
	}
	if err := p.refresh(ctx); err != nil {
		return nil, err
	}
	head, err := p.ledger.Head(ctx)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.journal.status(); err != nil {
		return nil, err
	}
	ready := p.chains(head)
	var current, rest []entry
	for _, e := range p.entries {
		if !e.blocked && e.head == head && (!e.deferred || e.sender != "" && e.gap > 0 && e.gap < ready[e.sender]) {
			current = append(current, e)
		} else {
			rest = append(rest, e)
		}
	}
	// Policy breaks ties within one distance from the head nonce.
	slices.SortStableFunc(current, func(a, b entry) int {
		ga, gb := a.gap, b.gap
		if !a.deferred {
			ga = 0
		}
		if !b.deferred {
			gb = 0
		}
		if ga == gb && p.policy != nil {
			return p.policy.Candidate(a.metadata(), b.metadata())
		}
		return cmp.Compare(ga, gb)
	})
	out := make([]core.Transaction, 0, len(current)+len(rest))
	for _, e := range current {
		out = append(out, e.tx)
	}
	for _, e := range rest {
		if !executable || e.head != head && !e.deferred {
			out = append(out, e.tx)
		}
	}
	return out, nil
}

// chains returns, per sender, how many consecutive transactions starting at
// the head nonce this pool holds (classified at head, the first executable).
// A deferred entry whose missing predecessors are all pooled becomes
// executable once they are included, so propagation lists it too: otherwise
// only the receiving member can include a sender's second transaction of a
// slot and every other producer takes one per sender per block (shard 04).
// Entries deferred for another reason (balance) at gap 0 start no chain.
// Callers hold mu.
func (p *pool) chains(head core.ID) map[string]uint64 {
	gaps := map[string]map[uint64]bool{}
	for _, e := range p.entries {
		if e.blocked || e.head != head || e.sender == "" || e.gap == 0 && e.deferred {
			continue
		}
		if gaps[e.sender] == nil {
			gaps[e.sender] = map[uint64]bool{}
		}
		gaps[e.sender][e.gap] = true
	}
	out := make(map[string]uint64, len(gaps))
	for sender, g := range gaps {
		n := uint64(0)
		for g[n] {
			n++
		}
		if n > 0 {
			out[sender] = n
		}
	}
	return out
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
	if err := p.journal.status(); err != nil {
		return err
	}
	remove := make(map[core.ID]bool, len(ids))
	for _, id := range ids {
		remove[id] = true
	}
	p.filter(func(e entry) bool { return !remove[e.id] })
	return p.flush(ctx)
}

var (
	_ core.MempoolInspector  = (*pool)(nil)
	_ core.ExecutableMempool = (*pool)(nil)
)
