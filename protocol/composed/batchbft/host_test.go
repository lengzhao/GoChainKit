package batchbft

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/network/router"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

// Use the same router and importer contracts as the production graph.
func observerFactory(t *testing.T, n *network) func() *Host {
	db, err := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "observer.db")})
	must(t, err)
	l := &link{ProtocolBound: n.protocols[0]}
	rt, err := router.New(router.Config{}, router.Deps{Network: l})
	must(t, err)
	must(t, rt.Start(n.ctx))
	t.Cleanup(func() { must(t, rt.Stop(context.Background())) })
	return func() *Host {
		h, err := NewHost(struct{}{}, HostDeps{Protocol: n.protocols[0], Ledger: n.ledger, Importer: n.importer.(BlockInstaller), Journal: db, Peers: l, Router: rt})
		must(t, err)
		return h
	}
}

func TestHostPendingRestart(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	makeHost := observerFactory(t, n)
	h := makeHost()
	must(t, h.Start(ctx))
	parent := n.extend(n.genesis, 22, true)
	tx := n.tx(0)
	n.add(parent, false, tx)
	target := n.add(parent, true)
	must(t, h.active.batch.Accept(ctx, n.proof(t, Position{0, Precommit}, target)))
	n.chainDB.db.at, n.chainDB.db.committed = 1, true
	run, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := h.Run(run); !errors.Is(err, core.ErrCommitUnknown) {
		t.Fatal(err)
	}
	n.check(target, target, true)
	must(t, h.Stop(ctx))
	must(t, n.ledger.Stop(ctx))
	n.start()
	bad := makeHost()
	bad.d.Journal = backend.NewMemory()
	reject(t, bad.Start(ctx))
	if bad.active != nil || bad.db != nil {
		t.Fatal("failed startup retained resources")
	}
	h = makeHost()
	must(t, h.Start(ctx))
	defer func() { must(t, h.Stop(ctx)) }()
	must(t, h.PreReady())
	n.check(target, target, false)
	pool, err := n.pool.Candidates(ctx)
	must(t, err)
	if len(pool) != 1 || pool[0].ID() != tx.ID() || h.active.batch.Checkpoint().H != 47 {
		t.Fatal("advanced without reconciliation")
	}
}

// Replay the child lifecycle using the host instead of manually choosing F.
func checkChildHost(t *testing.T, node fullNode, x *elections) {
	p, c := node[0], node[1]
	observer := observerFactory(t, c.network)
	slot := filepath.Join(t.TempDir(), "slot.cbor")
	makeHost := func() *Host {
		d := observer().d
		d.Signer = x.rosters[1].keys[20]
		var err error
		d.Sealer, err = poa.NewSealer(poa.SealerConfig{SlotFile: slot}, poa.SealerDeps{Rule: c.schedule.(poa.SealingRule), Signer: d.Signer})
		must(t, err)
		h, err := NewHost(struct{}{}, d)
		must(t, err)
		return h
	}
	ctx := c.ctx
	h := makeHost()
	must(t, h.Start(ctx))
	defer func() { must(t, h.Stop(ctx)) }()
	restart := func() {
		must(t, h.Stop(ctx))
		node.close()
		must(t, node.open())
		h = makeHost()
		must(t, h.Start(ctx))
		must(t, h.PreReady())
	}
	parent := func(end uint64) {
		for p.point.F < end {
			id := p.extend(p.tip(), int(p.point.H-p.point.F), true)
			p.confirm(id)
			if p.point.H == 239 {
				next := *x.rosters[1]
				p.fixture = &next
				p.deps.Signer = p.keys[20]
			}
			p.create()
		}
	}
	parent(239)
	for _, height := range []uint64{23, 47, 71, 95, 119, 120, 143, 167, 191, 215, 239, 263} {
		if height == 120 {
			parent(263)
		}
		if height == 167 {
			parent(383)
		}
		cp := h.active.batch.Checkpoint()
		if cp.H != height || h.active.batch.deps.Observer != (height <= 120) {
			t.Fatal(cp)
		}
		id := c.tip()
		for i := cp.F + 1; i <= height; i++ {
			id = c.add(id, true)
			if i == 121 {
				restart()
				c.check(id, cp.Anchor, false)
			}
		}
		c.Committee = h.active.batch.journal.committee
		must(t, h.active.batch.Accept(ctx, c.proof(t, Position{0, Precommit}, id)))
		if height == 120 {
			c.chainDB.db.at, c.chainDB.db.committed = 1, true
			if err := h.active.tick(ctx, time.Now()); !errors.Is(err, core.ErrCommitUnknown) {
				t.Fatal(err)
			}
			restart()
			next := *x.rosters[1]
			c.fixture = &next
		} else {
			must(t, h.runBatch(ctx))
		}
		c.check(id, id, false)
		if height == 119 || height == 239 || height == 263 {
			restart()
		}
		if h.active.batch.Checkpoint().F != height {
			t.Fatal("stale cursor", height)
		}
	}
}

type faultyRegistration struct {
	closeRoute func() error
	fault      error
}

func (r faultyRegistration) Close() error { return errors.Join(r.closeRoute(), r.fault) }

func TestHostRouteFailure(t *testing.T) {
	n := newNetwork(t)
	h := observerFactory(t, n)()
	must(t, h.Start(n.ctx))
	disk := errors.New("inbound disk failure")
	drain := errors.New("route drain failure")
	h.active.reg = faultyRegistration{h.active.reg.Close, drain}
	h.active.failInbound(errors.Join(context.Canceled, disk))
	err := h.Run(n.ctx)
	if !errors.Is(err, disk) || !errors.Is(err, drain) || h.active.batch.Checkpoint().F != 0 {
		t.Fatal(err)
	}
	must(t, h.Stop(n.ctx))
}
