package poa

// The placeholder block worker fills a missed slot with its deterministic placeholder
// block (composed.Protocol.Placeholder, 2026-12-16-architecture.md §2). Every
// node — member or not — builds the same block once the slot is Delay old
// with no block at its height on the head, then imports it like any block:
// no message, signature or timeout certificate is needed, and forced
// neighbor inputs keep being consumed while every member of the shard is
// down. Missing inputs make it wait, never build. A normal block of the
// slot that arrives later still replaces the unfinalized placeholder block
// (Choice score); a finalized one is never replaced (storage).

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lengzhao/GoChainKit/cap/capability"
	"github.com/lengzhao/GoChainKit/cap/chain"
	replicationcap "github.com/lengzhao/GoChainKit/cap/replication"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/pluginkit"
)

func init() { pluginkit.Register("protocol/composed/poa/placeholder", NewPlaceholderWorker) }

type PlaceholderConfig struct {
	// Delay after a slot's start before its placeholder block is built (default
	// one slot, when its member stops signing it: Sealer; minimum half a
	// slot: Rules.PlaceholderDue). During a catch-up every past slot is due at
	// once. Local timing only, never validity.
	Delay    string           `json:"delay,omitempty"`
	Interval string           `json:"interval,omitempty"`
	Clock    func() time.Time `json:"-"`
}

type PlaceholderLedger interface {
	core.BlockReader
	core.LedgerBound
	Head(context.Context) (core.ID, error)
	core.StateStore
}

type PlaceholderProtocol interface {
	core.ProtocolBound
	Placeholder(context.Context, core.Block) (core.Block, error)
	Finalize(context.Context, core.Block, core.ExecutionResult) (core.Block, error)
}

type SlotSchedule interface {
	SlotPolicy
	composed.SlotClock
}

type PlaceholderDeps struct {
	Protocol PlaceholderProtocol          `json:"protocol"`
	Ledger   PlaceholderLedger            `json:"ledger"`
	Executor core.Executor                `json:"executor"`
	Importer replicationcap.BlockImporter `json:"importer"`
	Rule     SlotSchedule                 `json:"rule"`
}

type PlaceholderWorker struct {
	d        PlaceholderDeps
	delay    time.Duration
	interval time.Duration
	clock    func() time.Time
	built    int
}

func NewPlaceholderWorker(c PlaceholderConfig, d PlaceholderDeps) (*PlaceholderWorker, error) {
	if capability.IsNil(d.Protocol) || capability.IsNil(d.Ledger) || capability.IsNil(d.Executor) || capability.IsNil(d.Importer) || capability.IsNil(d.Rule) {
		return nil, fmt.Errorf("placeholder blocks: protocol, ledger, executor, importer and rule required")
	}
	if err := core.RequireCompatible(d.Protocol.Protocol(), d.Ledger, d.Executor, d.Importer); err != nil {
		return nil, err
	}
	if d.Ledger.LedgerID() == nil || d.Importer.LedgerID() != d.Ledger.LedgerID() {
		return nil, core.ErrLedgerMismatch
	}
	if !d.Rule.PlaceholderBlocks() {
		return nil, fmt.Errorf("placeholder blocks: the rule does not enable them")
	}
	slot := time.Duration(d.Rule.SlotSeconds()) * time.Second
	if slot <= 0 {
		return nil, fmt.Errorf("placeholder blocks: positive slot duration required")
	}
	w := &PlaceholderWorker{d: d, delay: slot, interval: 100 * time.Millisecond, clock: c.Clock}
	for _, x := range []struct {
		s   string
		dst *time.Duration
	}{{c.Delay, &w.delay}, {c.Interval, &w.interval}} {
		if x.s == "" {
			continue
		}
		v, e := time.ParseDuration(x.s)
		if e != nil || v <= 0 {
			return nil, fmt.Errorf("placeholder blocks: invalid duration %q", x.s)
		}
		*x.dst = v
	}
	if w.delay < slot/2 {
		return nil, fmt.Errorf("placeholder blocks: delay below half a slot")
	}
	if w.clock == nil {
		w.clock = time.Now
	}
	return w, nil
}

// Built counts the placeholder blocks this node built and imported.
func (w *PlaceholderWorker) Built() int { return w.built }

// Step builds and imports the placeholder block for the height above the head
// when its slot is due; it reports whether one was imported. Waiting for
// neighbor data is not an error.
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
	if w.clock().Before(time.Unix(ts, 0).Add(w.delay)) {
		return false, nil
	}
	draft, e := w.d.Protocol.Placeholder(ctx, hb)
	if replicationcap.OnlyExpected(e, func(cause error) bool { return cause == core.ErrNoProposal }) {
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
		if replicationcap.OnlyExpected(e, func(cause error) bool { return cause == core.ErrAlreadyCommitted }) {
			return false, nil
		}
		if errors.Is(e, shardcap.ErrUnavailable) && replicationcap.OnlyExpected(e, func(cause error) bool { return cause == chain.ErrDependency }) {
			// The neighbor view moved since drafting (WaitDeps): retry.
			return false, nil
		}
		return false, e
	}
	w.built++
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
		// Retry a head race or rejected import, but let the runner see a
		// failed local service even when the cause also mentions a dependency.
		var local *replicationcap.LocalServiceError
		if _, err := w.Step(ctx); errors.As(err, &local) {
			return err
		}
	}
}
