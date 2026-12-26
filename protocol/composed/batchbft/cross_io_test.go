package batchbft

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/api/height"
	"github.com/lengzhao/GoChainKit/cap/chain"
	querycap "github.com/lengzhao/GoChainKit/cap/query"
	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/cap/shard"
	dbcap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

func TestCrossMissingReceipts(t *testing.T) {
	b := newFullNode(t, 2)[1]
	must(t, b.server.Close(t.Context()))
	idx, err := height.New(height.Config{}, height.Deps{Protocol: b.protocols[0], Ledger: b.ledger})
	must(t, err)
	for _, hub := range []shard.NeighborHub{nil, b.group} {
		srv, err := neighbor.NewServer(neighbor.ServerConfig{Shard: 2}, neighbor.ServerDeps{
			Protocol: struct{ neighbor.ServingProtocol }{b.protocols[0]},
			Ledger:   struct{ neighbor.Ledger }{b.ledger}, Heights: idx, Hub: hub,
		})
		if srv != nil || err == nil || !strings.Contains(err.Error(), "ReceiptBlock") {
			t.Errorf("missing receipt reader (hub=%t): server=%t err=%v", hub != nil, srv != nil, err)
		}
	}
	if _, err := b.group.Lookup(2); !errors.Is(err, shard.ErrUnavailable) {
		t.Fatalf("incomplete server registered: %v", err)
	}
}

type receiptLedger struct {
	neighbor.Ledger
	reader querycap.BlockReceipts
	reads  []core.ID
}

func (l *receiptLedger) ReceiptBlock(ctx context.Context, id core.ID) (core.ID, []core.Receipt, error) {
	l.reads = append(l.reads, id)
	return l.reader.ReceiptBlock(ctx, id)
}

func TestCrossColdReceipts(t *testing.T) {
	ctx := t.Context()
	node := newFullNode(t, 2)
	a, b := node[0], node[1]
	first := b.add(b.genesis, false)
	final := b.extend(first, 22, false)
	b.confirm(final)
	b.create() // Replay the next batch without executing B1 again.
	base := a.extend(a.genesis, 60, true)
	node.close()
	must(t, node.open())
	a.check(base, a.genesis, false)
	b.check(final, final, false)
	bp := b.protocols[0]
	must(t, b.server.Close(ctx))
	idx, err := height.New(height.Config{}, height.Deps{Protocol: bp, Ledger: b.ledger})
	must(t, err)
	ledger := &receiptLedger{Ledger: b.ledger, reader: b.ledger}
	b.server, err = neighbor.NewServer(neighbor.ServerConfig{Shard: 2}, neighbor.ServerDeps{
		Protocol: struct{ neighbor.ServingProtocol }{bp},
		Ledger:   ledger, Heights: idx, Hub: struct{ shard.NeighborHub }{b.group},
	})
	must(t, err)
	must(t, a.group.CheckReference(ctx, chain.BranchReference{Shard: 2, Height: 1, ID: first}))
	if _, hit := bp.CachedOutput(first, 1); hit {
		t.Fatal("B1 output already cached before A61")
	}
	p := a.protocols[poa.Proposer(61, 0, Members)]
	must(t, p.NextReady(ctx, a.block(base)))
	if _, hit := bp.CachedOutput(first, 1); !hit {
		t.Fatal("B1 output not reconstructed")
	}
	for _, empty := range []bool{true, false} {
		must(t, a.importer.Import(ctx, a.build(base, empty), nil))
	}
	if len(ledger.reads) != 1 || ledger.reads[0] != first {
		t.Fatalf("expected one receipt read for B1 %x, got %x", first, ledger.reads)
	}
}

func TestCrossLocalReads(t *testing.T) {
	ctx := t.Context()
	node := newFullNode(t, 2)
	a, b := node[0], node[1]
	first := b.add(b.genesis, false)
	b.confirm(b.extend(first, 22, false))
	parent := a.block(a.extend(a.genesis, 60, true))
	p := a.protocols[poa.Proposer(61, 0, Members)]
	db := b.chainDB.db
	inject := func(ns string, key core.ID, cause error, check func()) {
		t.Helper()
		inj := &candidateDB{Database: db.Database, ns: ns, key: key, fail: cause}
		inj.enabled.Store(true)
		db.Database = inj
		defer func() { db.Database = inj.Database }()
		check()
		if inj.hits.Load() == 0 {
			t.Fatalf("missed %s fault", ns)
		}
	}
	check := func(op string, err, cause error, local bool) {
		t.Helper()
		if cause == core.ErrNotFound && errors.Is(err, chain.ErrDependency) {
			t.Errorf("%s: missing required head classified as dependency: %v", op, err)
		}
		var fault *replication.LocalServiceError
		if !errors.Is(err, cause) || errors.As(err, &fault) != local || errors.Is(err, core.ErrNoProposal) {
			t.Errorf("%s: want local=%v cause=%v, got %v", op, local, cause, err)
		}
	}
	// Cold header fetch and executed output have distinct local read paths.
	mixed := errors.Join(core.ErrNotFound, interrupted)
	inject("blocks", first, mixed, func() {
		check("cold", p.NextReady(ctx, parent), mixed, true)
	})
	h, err := a.service.Header(ctx, 2, first)
	must(t, err)
	inject("branchLinks", first, interrupted, func() {
		_, err := a.service.List(ctx, 2, first)
		check("list", err, interrupted, true)
	})
	l, err := a.group.Lookup(2)
	must(t, err)
	// Hide the optional ancestor index to exercise the Height fallback
	// against the same Bolt ledger as the indexed provider.
	idx, err := height.New(height.Config{}, height.Deps{Protocol: b.protocols[0], Ledger: b.ledger})
	must(t, err)
	fallback, err := neighbor.NewLocal(struct{ core.ChainStore }{b.ledger}, idx, b.protocols[0])
	must(t, err)
	_, err = a.service.Reference(ctx, 2, 24)
	check("ahead", err, shard.ErrUnavailable, false)
	_, err = a.service.Header(ctx, 2, "missing")
	check("missing block", err, shard.ErrUnavailable, false)
	normal, empty := a.build(parent.ID(), false), a.build(parent.ID(), true)
	for _, tc := range []struct {
		key   core.ID
		cause error
		local bool
	}{
		{"head", core.ErrNotFound, true},
		{"head", interrupted, true},
		{"head", errors.Join(shard.ErrUnavailable, interrupted), true},
		{"head", context.Canceled, false},
		{"head", &replication.LocalServiceError{Cause: context.DeadlineExceeded}, true},
		{"finalityCursor", errors.Join(shard.ErrUnavailable, interrupted), true},
		{"finalityCursor", context.DeadlineExceeded, false},
	} {
		fault := tc.cause
		if fault == core.ErrNotFound {
			// KV translates a missing storage key to core.ErrNotFound.
			fault = dbcap.ErrNotFound
		}
		inject("meta", tc.key, fault, func() {
			if tc.key == "head" {
				check("second height", l.CheckDraft(ctx, h, 60), tc.cause, tc.local)
				check("fallback", fallback.CheckDraft(ctx, h, 60), tc.cause, tc.local)
			}
			check("ready", p.NextReady(ctx, parent), tc.cause, tc.local)
			_, err := p.Draft(ctx, parent, nil)
			check("draft", err, tc.cause, tc.local)
			_, err = p.Placeholder(ctx, parent)
			check("empty", err, tc.cause, tc.local)
			for _, block := range []core.Block{normal, empty} {
				release, err := a.group.BeginSeal(ctx, a.ledger.LedgerID(), parent.ID(), block)
				if release != nil {
					release()
				}
				check("before signing", err, tc.cause, tc.local)
				check("seal", p.ValidateSeal(ctx, a.ledger, parent, block), tc.cause, tc.local)
				check("import", a.importer.Import(ctx, block, nil), tc.cause, tc.local)
				if _, err = a.ledger.Block(ctx, block.ID()); !errors.Is(err, core.ErrNotFound) {
					t.Fatal("stored despite read failure", err)
				}
			}
		})
		a.check(parent.ID(), a.genesis, false)
	}
	exec, err := composed.NewExecutor(p, a.ledger)
	must(t, err)
	worker, err := poa.NewPlaceholderWorker(poa.PlaceholderConfig{Clock: a.clock, Interval: "1ms"}, poa.PlaceholderDeps{
		Protocol: p, Ledger: a.ledger, Executor: exec, Importer: a.importer, Rule: a.schedule,
	})
	must(t, err)
	inject("meta", "head", interrupted, func() {
		run, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		check("empty worker", worker.Run(run), interrupted, true)
	})
	fault := errors.Join(shard.ErrUnavailable, interrupted)
	inject("meta", "head", fault, func() {
		run, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		check("prefetch", a.service.Run(run), fault, true)
		wait, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		_, err := a.service.Sync().Wait(wait, 61)
		check("wait", err, fault, true)
	})
	must(t, fallback.CheckDraft(ctx, h, 60))
	must(t, p.NextReady(ctx, parent))
	must(t, a.importer.Import(ctx, empty, nil))
	must(t, a.importer.Import(ctx, normal, nil))
	a.check(normal.ID(), a.genesis, false)
}

// tipView exposes a new head between the initial read and a missing record's
// recheck without deleting records or relying on goroutine scheduling.
type tipView struct {
	core.ChainStore
	head, next core.ID
	recheck    error
	reads      int
}

func (v *tipView) Head(context.Context) (core.ID, error) {
	v.reads++
	if v.reads == 1 {
		return v.head, nil
	}
	return v.next, v.recheck
}

func TestCrossAnchoredReads(t *testing.T) {
	ctx := t.Context()
	b := newFullNode(t, 2)[1]
	first := b.add(b.genesis, false)
	parent := b.extend(first, 22, false)
	b.confirm(parent)
	other := b.add(parent, true)
	head := b.add(parent, false)
	b.check(head, parent, false)
	walk := struct{ height.Ledger }{b.ledger}
	idx, err := height.New(height.Config{}, height.Deps{Protocol: b.protocols[0], Ledger: walk})
	must(t, err)
	h := shard.NeighborHeader{ID: first, Height: 1}
	for _, path := range []struct {
		name, ns string
		key      core.ID
		indexed  bool
	}{
		{"tip link", "branchLinks", head, true},
		{"tip block", "blocks", head, false},
		{"ancestor ID", "canonical", core.ID(binary.BigEndian.AppendUint64(nil, h.Height)), true},
		{"ancestor block", "blocks", first, false},
	} {
		t.Run(path.name, func(t *testing.T) {
			db := b.chainDB.db
			inj := &candidateDB{Database: db.Database, ns: path.ns, key: path.key}
			db.Database = inj
			defer func() { db.Database = inj.Database }()
			mixed := errors.Join(core.ErrNotFound, interrupted)
			marked := &replication.LocalServiceError{Cause: core.ErrNotFound}
			for _, tc := range []struct {
				next                   core.ID
				failure, recheck, want error
				local                  bool
				reads                  int
			}{
				{head, dbcap.ErrNotFound, nil, core.ErrNotFound, true, 2},
				{other, dbcap.ErrNotFound, nil, shard.ErrUnavailable, false, 2},
				{other, dbcap.ErrNotFound, interrupted, interrupted, true, 2},
				{other, dbcap.ErrNotFound, context.Canceled, context.Canceled, false, 2},
				{other, mixed, nil, mixed, true, 1},
				{other, marked, nil, marked, true, 1},
				{other, context.DeadlineExceeded, nil, context.DeadlineExceeded, false, 1},
			} {
				v := &tipView{ChainStore: b.ledger, head: head, next: tc.next, recheck: tc.recheck}
				var store core.ChainStore = v
				if path.indexed {
					store = struct {
						core.ChainStore
						chain.AncestorIndex
					}{v, b.ledger}
				}
				l, err := neighbor.NewLocal(store, idx, b.protocols[0])
				must(t, err)
				inj.fail = tc.failure
				inj.enabled.Store(true)
				err = l.CheckDraft(ctx, h, 60)
				var fault *replication.LocalServiceError
				if v.reads != tc.reads || !errors.Is(err, tc.want) || errors.As(err, &fault) != tc.local ||
					(tc.want != shard.ErrUnavailable && errors.Is(err, chain.ErrDependency)) {
					t.Errorf("want %v local=%v reads=%d, got %v reads=%d", tc.want, tc.local, tc.reads, err, v.reads)
				}
				inj.enabled.Store(false)
				v.reads = 0
				must(t, l.CheckDraft(ctx, h, 60))
				if v.reads != 1 {
					t.Fatalf("successful lookup read Head %d times", v.reads)
				}
			}
		})
	}
}

// A canonical height lookup can succeed even when the referenced block's
// own body or link is missing. Exercise both sides of proof publication.
func TestCrossCoveredReads(t *testing.T) {
	t.Run("direct", func(t *testing.T) { testCoveredReads(t, false) })
	t.Run("wrapped", func(t *testing.T) { testCoveredReads(t, true) })
}

// Replace only the serving side. The same joined ledger and installed
// proof must remain authoritative through public interface wrappers.
func serveLocal(t *testing.T, b *fullShard, wrapped bool) {
	t.Helper()
	must(t, b.server.Close(t.Context()))
	var p neighbor.ServingProtocol = b.protocols[0]
	if wrapped {
		p = struct{ neighbor.ServingProtocol }{p}
	}
	idx, err := height.New(height.Config{}, height.Deps{Protocol: b.protocols[0], Ledger: b.ledger})
	must(t, err)
	b.server, err = neighbor.NewServer(neighbor.ServerConfig{Shard: b.layout.Shard}, neighbor.ServerDeps{
		Protocol: p, Ledger: b.ledger, Heights: idx, Hub: struct{ shard.NeighborHub }{b.group},
	})
	must(t, err)
}

func testCoveredReads(t *testing.T, wrapped bool) {
	ctx := t.Context()
	node := newFullNode(t, 2)
	a, b := node[0], node[1]
	if wrapped {
		serveLocal(t, b, true)
	}
	other := b.add(b.genesis, true)
	one := b.add(b.genesis, false)
	two := b.add(one, false)
	f := b.extend(two, 21, false)
	parent := a.block(a.extend(a.genesis, 60, true))
	p := a.protocols[poa.Proposer(61, 0, Members)]
	db := b.chainDB.db
	inj := &candidateDB{Database: db.Database, ns: "blocks", key: one, fail: dbcap.ErrNotFound}
	db.Database = inj
	defer func() { db.Database = inj.Database }()
	check := func(op string, call func() error, required bool) {
		t.Helper()
		inj.hits.Store(0)
		inj.enabled.Store(true)
		err := call()
		inj.enabled.Store(false)
		var fault *replication.LocalServiceError
		if inj.hits.Load() != 1 || errors.As(err, &fault) != required ||
			(required && (!errors.Is(err, core.ErrNotFound) || errors.Is(err, chain.ErrDependency) || errors.Is(err, core.ErrNoProposal))) ||
			(!required && !errors.Is(err, shard.ErrUnavailable)) {
			t.Fatalf("%s: reads=%d required=%v err=%v", op, inj.hits.Load(), required, err)
		}
	}

	verify := func(id core.ID) error { return a.service.VerifyReference(ctx, 2, 1, id, b.genesis) }
	check("not yet finalized", func() error { return verify(one) }, false)
	b.confirm(f)
	b.add(f, true)
	must(t, a.group.CheckReference(ctx, chain.BranchReference{Shard: 2, Height: 1, ID: one}))
	inj.key = other
	check("displaced sibling", func() error { return verify(other) }, false)
	inj.key = one
	ready := func() error { return p.NextReady(ctx, parent) }
	check("cold reference", ready, true)
	verifyChild := func() error { return a.service.VerifyReference(ctx, 2, 2, two, one) }
	check("cold parent", verifyChild, true)
	check("cold by ID", func() error { _, err := a.service.Header(ctx, 2, one); return err }, true)
	local, err := a.group.Lookup(2)
	must(t, err)
	check("hub block", func() error { _, err := local.Block(ctx, one); return err }, true)

	// The registered reader can hide the index while the joined ledger
	// still verifies the same finality proof.
	idx, err := height.New(height.Config{}, height.Deps{Protocol: b.protocols[0], Ledger: b.ledger})
	must(t, err)
	fallback, err := neighbor.NewLocal(struct{ core.ChainStore }{b.ledger}, idx, b.protocols[0])
	must(t, err)
	must(t, b.server.Close(ctx))
	release, err := a.group.Register(2, fallback)
	must(t, err)
	check("unindexed parent", verifyChild, true)
	must(t, verifyChild())
	check("unindexed output", func() error { _, err := a.service.List(ctx, 2, one); return err }, true)
	release()
	serveLocal(t, b, wrapped)

	inj.ns = "branchLinks"
	check("warm header output", ready, true)
	check("normal", func() error { _, err := p.Draft(ctx, parent, nil); return err }, true)
	check("empty", func() error { _, err := p.Placeholder(ctx, parent); return err }, true)
	must(t, ready())
	must(t, a.importer.Import(ctx, a.build(parent.ID(), true), nil))
	must(t, a.importer.Import(ctx, a.build(parent.ID(), false), nil))
}

func TestCrossPlaceholderTip(t *testing.T) {
	for _, name := range []string{"direct", "wrapped"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			node := newFullNode(t, 2)
			a, b := node[0], node[1]
			if name == "wrapped" {
				serveLocal(t, b, true)
			}
			tip := b.extend(b.genesis, 23, true)
			wait := func() {
				t.Helper()
				_, err := a.service.Reference(ctx, 2, 23)
				if !errors.Is(err, shard.ErrUnavailable) {
					t.Fatalf("unpublished empty tip: %v", err)
				}
			}
			wait()
			b.decide(tip)
			wait()
			must(t, b.batch.Publish(ctx))
			db := b.chainDB.db
			inj := &candidateDB{Database: db.Database, ns: "meta", key: "finalityCursor", fail: dbcap.ErrNotFound}
			db.Database = inj
			defer func() { db.Database = inj.Database }()
			inj.enabled.Store(true)
			_, err := a.service.Reference(ctx, 2, 23)
			var fault *replication.LocalServiceError
			if inj.hits.Load() != 1 || !errors.As(err, &fault) || !errors.Is(err, core.ErrNotFound) || errors.Is(err, chain.ErrDependency) {
				t.Fatalf("missing finality cursor: reads=%d err=%v", inj.hits.Load(), err)
			}
			inj.enabled.Store(false)
			got, err := a.service.Reference(ctx, 2, 23)
			must(t, err)
			if got != tip {
				t.Fatalf("got %x want %x", got, tip)
			}
		})
	}
}
