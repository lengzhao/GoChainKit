package poa

// S5x experiment (not part of the default protocol): builds the
// deterministic placeholder of a slot whose scheduled member did not
// produce (composed.Protocol.Placeholder). Every node builds the same block
// once the slot is Delay old with no block at its height, then imports it
// like any block, so no message, signature or timeout certificate is
// needed. The rule must have Placeholders enabled to accept it.

import (
	"context"
	"errors"
	"fmt"
	"time"

	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("protocol/composed/poa/placeholder", NewPlaceholderWorker) }

type PlaceholderConfig struct {
	// Delay after a slot's start before its placeholder is built (default
	// one slot: the next slot's member then builds on it).
	Delay string `json:"delay,omitempty"`
	// Grace is how long this node must have had the current head before it
	// fills the next slot (default Delay/2): during a catch-up every past
	// slot is due at once, and the slot's member gets time to produce on a
	// parent that just arrived. Local timing only, never validity.
	Grace    string           `json:"grace,omitempty"`
	Interval string           `json:"interval,omitempty"`
	Clock    func() time.Time `json:"-"`
}

type PlaceholderLedger interface {
	core.ChainStore
	core.StateStore
}

type PlaceholderDeps struct {
	Protocol *composed.Protocol           `json:"protocol"`
	Ledger   PlaceholderLedger            `json:"ledger"`
	Executor core.Executor                `json:"executor"`
	Importer replicationcap.BlockImporter `json:"importer"`
	Rule     *Rules                       `json:"rule"`
}

type PlaceholderWorker struct {
	d        PlaceholderDeps
	delay    time.Duration
	grace    time.Duration
	interval time.Duration
	head     core.ID
	seenAt   time.Time
	clock    func() time.Time
	// Built counts placeholders this node built and imported.
	Built int
}

func NewPlaceholderWorker(c PlaceholderConfig, d PlaceholderDeps) (*PlaceholderWorker, error) {
	if d.Protocol == nil || d.Ledger == nil || d.Executor == nil || d.Importer == nil || d.Rule == nil {
		return nil, fmt.Errorf("placeholder: protocol, ledger, executor, importer and rule required")
	}
	w := &PlaceholderWorker{d: d, delay: time.Duration(d.Rule.SlotSeconds()) * time.Second, interval: 100 * time.Millisecond, clock: c.Clock}
	for _, x := range []struct {
		s   string
		dst *time.Duration
	}{{c.Delay, &w.delay}, {c.Grace, &w.grace}, {c.Interval, &w.interval}} {
		if x.s == "" {
			continue
		}
		v, e := time.ParseDuration(x.s)
		if e != nil || v <= 0 {
			return nil, fmt.Errorf("placeholder: invalid duration %q", x.s)
		}
		*x.dst = v
	}
	if c.Grace == "" {
		w.grace = w.delay / 2
	}
	if w.clock == nil {
		w.clock = time.Now
	}
	return w, nil
}

// Step builds and imports the placeholder for the height above the head
// when its slot is due; it reports whether one was imported. Invalid
// placeholders (the rule's cap, missing neighbor data) are not errors.
func (w *PlaceholderWorker) Step(ctx context.Context) (bool, error) {
	head, e := w.d.Ledger.Head(ctx)
	if e != nil {
		return false, e
	}
	hb, e := w.d.Ledger.Block(ctx, head)
	if e != nil {
		return false, e
	}
	hv, e := composed.Unwrap(hb)
	if e != nil {
		return false, e
	}
	ts, e := w.d.Rule.Timestamp(hv.Header.Height + 1)
	if e != nil {
		return false, e
	}
	now := w.clock()
	if head != w.head {
		w.head, w.seenAt = head, now
	}
	if now.Before(time.Unix(ts, 0).Add(w.delay)) || now.Sub(w.seenAt) < w.grace {
		return false, nil
	}
	// Never for this node's own slot: its producer makes the normal block
	// (during a catch-up every past slot is due at once).
	next := hv.Header
	next.Height, next.Timestamp, next.Timeout = hv.Header.Height+1, ts, nil
	if m, _, e := w.d.Rule.Expected(ctx, hv, next); e == nil && string(m.ID) == string(w.d.Protocol.Producer()) {
		return false, nil
	}
	draft, e := w.d.Protocol.Placeholder(ctx, hb)
	if errors.Is(e, core.ErrNoProposal) {
		return false, nil // waiting for neighbor data
	}
	if e != nil {
		return false, e
	}
	snap, e := w.d.Ledger.Snapshot(ctx, head)
	if e != nil {
		return false, e
	}
	r, e := w.d.Executor.Execute(ctx, snap, draft)
	snap.Close()
	if e != nil {
		return false, e
	}
	b, e := w.d.Protocol.Finalize(ctx, draft, r)
	if e != nil {
		return false, e
	}
	if e = w.d.Importer.Import(ctx, b, nil); e != nil {
		if errors.Is(e, core.ErrAlreadyCommitted) {
			return false, nil
		}
		var se *ScheduleError
		if errors.As(e, &se) {
			return false, nil // e.g. the consecutive cap: wait for a normal block
		}
		if errors.Is(e, shardcap.ErrUnavailable) {
			// The neighbor view diverged from this chain since drafting
			// (consensus.md WaitDeps, as ValidateProposal for normal
			// blocks): wait for the linked rollback, not a fault.
			return false, nil
		}
		return false, e
	}
	w.Built++
	return true, nil
}

func (w *PlaceholderWorker) Run(ctx context.Context) error {
	t := time.NewTicker(w.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		if _, e := w.Step(ctx); e != nil && ctx.Err() == nil {
			// Transient (a head race, a rejected import): retry next tick.
			continue
		}
	}
}
