package c1

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/cap/replication"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
)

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
	normal, empty := a.build(parent.ID(), false), a.build(parent.ID(), true)
	for _, tc := range []struct {
		key   core.ID
		cause error
		local bool
	}{
		{"head", interrupted, true},
		{"head", errors.Join(shard.ErrUnavailable, interrupted), true},
		{"head", context.Canceled, false},
		{"head", &replication.LocalServiceError{Cause: context.DeadlineExceeded}, true},
		{"finalityCursor", errors.Join(shard.ErrUnavailable, interrupted), true},
		{"finalityCursor", context.DeadlineExceeded, false},
	} {
		inject("meta", tc.key, tc.cause, func() {
			if tc.key == "head" {
				check("second height", l.CheckDraft(ctx, h, 60), tc.cause, tc.local)
			}
			check("ready", p.NextReady(ctx, parent), tc.cause, tc.local)
			_, err := p.Draft(ctx, parent, nil)
			check("draft", err, tc.cause, tc.local)
			_, err = p.Empty(ctx, parent)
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
	worker, err := poa.NewEmptyWorker(poa.EmptyConfig{Clock: a.clock, Interval: "1ms"}, poa.EmptyDeps{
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
	must(t, p.NextReady(ctx, parent))
	must(t, a.importer.Import(ctx, empty, nil))
	must(t, a.importer.Import(ctx, normal, nil))
	a.check(normal.ID(), a.genesis, false)
}
