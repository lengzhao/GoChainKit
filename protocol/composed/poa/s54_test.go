package poa

import (
	"errors"
	"net/http/httptest"
	"path/filepath"
	"testing"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
)

// S5.4 review of the three-shard linked rollback (development-plan.md S5
// 必做故障演练: 替换源块 + 数据不可用) with every fault in one run, on the
// tree B–A, B–C (B = 0 root, A = 1, C = 2), K = 30, four PoA members per
// shard and a different, height-dependent fee table on every chain:
//
//   - A100 carries x1 (30 to B) and x2 (40 to C, two hops A→B→C);
//   - B130 credits x1, forwards x2 and executes y (25 to C, needs x1);
//     B131 executes z (local spend, B's fee rose at 131);
//   - C160 credits y and x2, C161 executes w (C's fee rose at 150);
//   - A then replaces A100 by A100′ without the transfers while A's data is
//     unavailable to B: B keeps building on what it prefetched, then, once
//     A is back, returns to 129 (and C to 159) and rebuilds slot by slot.
//
// Members of every shard are killed and restarted around the rollback;
// blocks and votes are delivered twice and the rollback check is repeated.
// C never talks to A: it learns of the replacement only from B's reference
// hashes, so no shard-wide or network-wide reverse index is involved.
func TestS54RollbackFaultReplayThreeShards(t *testing.T) {
	if testing.Short() {
		t.Skip("230 slots on three PoA shards")
	}
	const k, top = 30, 230
	n := newNeighborNetWith(t, neighborSpec{k: k, shards: 3, balances: []uint64{7, 100, 0}, fees: []account.FeeTable{
		{{Transfer: 3, CrossTransfer: 3}, {From: 131, Transfer: 4, CrossTransfer: 4}},
		{{Transfer: 2, CrossTransfer: 2}},
		{{Transfer: 1, CrossTransfer: 1}, {From: 150, Transfer: 2, CrossTransfer: 2}},
	}})
	ctx := n.ctx
	alice, bob := n.user.addr, xsUser(1, 'b').addr
	A, B, C := n.shards[shardA], n.shards[shardB], n.shards[shardC]
	// C has only B as neighbor: it can never fetch A's data.
	if nb := treeNeighbors(shardC, 3); len(nb) != 1 || nb[0] != shardB {
		t.Fatalf("C's neighbors %v", nb)
	}
	var x1, x2, y, z, w core.Transaction
	var oldB130, oldB131, oldC160 core.Block
	var oldA160 core.ID
	var b129, c159 core.ID
	var outageHead uint64
	for slot := uint64(1); slot <= top; slot++ {
		switch slot {
		case 95:
			A.mute = true // A100 must stay replaceable
		case 100:
			x1 = n.submit(shardA, xfer(shardA, shardB, 1, 30, 2, alice))
			x2 = n.submit(shardA, xfer(shardA, shardC, 2, 40, 2, alice))
		case 130:
			y = n.submit(shardB, xfer(shardB, shardC, 1, 25, 3, alice))
		case 131:
			z = n.submit(shardB, local(shardB, 2, 5, 4, bob))
		case 161:
			w = n.submit(shardC, local(shardC, 1, 10, 2, bob))
		case 165:
			A.crash(A.nodes[1]) // A member dies while A rebuilds on A100′
		case 170:
			A.start(A.nodes[1])
		case 174:
			// A is reachable again. B member 2 learns of the replacement,
			// rewinds exactly to B129 and is killed before rebuilding.
			n.down[shardA].Store(false)
			if e := n.syncs[shardB].Prefetch(ctx); e != nil && !errors.Is(e, shardcap.ErrUnavailable) {
				t.Fatal(e)
			}
			m2 := B.nodes[2]
			change, e := neighbor.Rewind(ctx, m2.p, m2.store)
			if e != nil || len(change.Detached) == 0 {
				t.Fatalf("rewind before crash: %+v %v", change, e)
			}
			if head, _ := m2.store.Head(ctx); head != b129 {
				t.Fatal("member did not rewind to B129")
			}
			t.Logf("B member 2 rewound %d blocks (head %d) to B129", len(change.Detached), outageHead)
			// A repeated notification is a no-op.
			if again, e := neighbor.Rewind(ctx, m2.p, m2.store); e != nil || len(again.Detached) != 0 {
				t.Fatalf("second rewind: %+v %v", again, e)
			}
			B.crash(m2)
		case 178:
			B.start(B.nodes[2])
			B.start(B.nodes[3])
		case 200:
			C.crash(C.nodes[1])
		case 203:
			C.start(C.nodes[1])
		}
		n.step()
		switch {
		case slot == 161:
			b129, c159 = n.atHeight(shardB, 129), n.atHeight(shardC, 159)
			oldB130 = B.raw(B.nodes[0], n.atHeight(shardB, 130))
			oldB131 = B.raw(B.nodes[0], n.atHeight(shardB, 131))
			oldC160 = C.raw(C.nodes[0], n.atHeight(shardC, 160))
			oldA160 = n.atHeight(shardA, 160)
			n.checkS54Optimistic(x1, x2, y, z, w)
			B.crash(B.nodes[3]) // dies before the rollback
			n.down[shardA].Store(true)
			fill := n.replace(shardA, 100)
			if len(fill.Header.Timeout) == 0 || len(fill.Transactions) != 0 || n.atHeight(shardA, 100) != fill.ID() {
				t.Fatal("A did not switch to the fill block A100′")
			}
			A.mute = false
		case slot > 161 && slot < 174:
			// A's data is missing: B cannot see the replacement and keeps
			// the old branch, built only from prefetched data; nobody votes
			// across the unfinal dependency.
			if n.atHeight(shardB, 130) != oldB130.ID() || B.rewinds[0] != 0 {
				t.Fatalf("slot %d: B rolled back without A's data", slot)
			}
			outageHead = B.head(B.nodes[0]).Header.Height
			for _, m := range B.nodes {
				if m.online {
					if target, _ := m.voter.Lock(); target >= 130 {
						t.Fatalf("slot %d: B member %d voted for %d", slot, m.index, target)
					}
				}
			}
		case slot == 190:
			// Repeated notifications after the rebuild: every member of B
			// and C refetches and rechecks twice; nothing moves.
			for _, s := range []int{shardB, shardC} {
				for range 2 {
					if e := n.syncs[s].Prefetch(ctx); e != nil {
						t.Fatal(e)
					}
				}
				for _, m := range n.shards[s].nodes {
					head, _ := m.store.Head(ctx)
					for range 2 {
						if ch, e := neighbor.Rewind(ctx, m.p, m.store); e != nil || len(ch.Detached) != 0 {
							t.Fatalf("shard %d member %d repeated check: %+v %v", s, m.index, ch, e)
						}
					}
					if again, _ := m.store.Head(ctx); again != head {
						t.Fatalf("shard %d member %d head moved on a repeated check", s, m.index)
					}
				}
			}
		}
	}
	for s, c := range n.shards {
		if heads := c.heads(); len(heads) != 1 {
			t.Fatalf("shard %d members disagree: %v", s, heads)
		}
	}
	// Rollback points: B kept 129, C kept 159; B130, C160 rebuilt by fill
	// blocks on A100′ / the new B130; A's own A160 references the new B130.
	if n.atHeight(shardB, 129) != b129 || n.atHeight(shardC, 159) != c159 {
		t.Fatal("blocks below the first affected slot changed")
	}
	b130 := B.block(B.nodes[0], n.atHeight(shardB, 130))
	if b130.ID() == oldB130.ID() || len(b130.Header.Timeout) == 0 || refOf(b130, shardcap.Left) != n.atHeight(shardA, 100) {
		t.Fatal("B130 not rebuilt on A100′")
	}
	c160 := C.block(C.nodes[0], n.atHeight(shardC, 160))
	if c160.ID() == oldC160.ID() || len(c160.Header.Timeout) == 0 || refOf(c160, shardcap.Parent) != b130.ID() {
		t.Fatal("C160 not rebuilt on the new B130")
	}
	a160 := A.block(A.nodes[0], n.atHeight(shardA, 160))
	if a160.ID() == oldA160 || refOf(a160, shardcap.Parent) != b130.ID() {
		t.Fatal("A160 does not reference the new B130")
	}
	// Both directions agree on every rebuilt slot: each reference of B is
	// A's canonical block K slots earlier and vice versa, same for B–C.
	for h := uint64(130); h <= top; h++ {
		bh := B.block(B.nodes[0], n.atHeight(shardB, h))
		if refOf(bh, shardcap.Left) != n.atHeight(shardA, h-k) || refOf(bh, shardcap.Right) != n.atHeight(shardC, h-k) {
			t.Fatalf("B%d references off the canonical A/C chains", h)
		}
		for _, s := range []int{shardA, shardC} {
			if refOf(n.shards[s].block(n.shards[s].nodes[0], n.atHeight(s, h)), shardcap.Parent) != n.atHeight(shardB, h-k) {
				t.Fatalf("shard %d@%d references off B's canonical chain", s, h)
			}
		}
	}
	for _, m := range []int{0, 1, 3} {
		if B.rewinds[m] == 0 {
			t.Fatalf("B member %d never rolled back", m)
		}
	}
	for _, m := range C.nodes {
		if C.rewinds[m.index] == 0 {
			t.Fatalf("C member %d never rolled back", m.index)
		}
	}
	if B.deepest <= 161-129 || C.deepest == 0 {
		t.Fatalf("rollback depths B %d C %d", B.deepest, C.deepest)
	}
	t.Logf("deepest rollback: B %d blocks, C %d blocks (outage head B%d)", B.deepest, C.deepest, outageHead)
	// Undone: no transfer, forward, credit or dependent spend; no record,
	// receipt or API view; balances, nonces and supply as if never sent.
	for name, at := range map[string]struct {
		s  int
		tx core.Transaction
	}{"x1": {shardA, x1}, "x2": {shardA, x2}, "y": {shardB, y}, "z": {shardB, z}, "w": {shardC, w}} {
		if h := n.includedAt(at.s, at.tx, top); h != 0 {
			t.Fatalf("%s re-executed at %d", name, h)
		}
		if _, e := n.shards[at.s].nodes[0].store.Receipt(ctx, at.tx.ID()); !errors.Is(e, core.ErrNotFound) {
			t.Fatalf("%s receipt still queryable: %v", name, e)
		}
	}
	for s := range n.shards {
		for name, tx := range map[string]core.Transaction{"x1": x1, "x2": x2} {
			if _, ok := n.record(s, top, shardA, tx); ok {
				t.Fatalf("shard %d still records %s", s, name)
			}
			if v := n.transferView(s, shardA, tx); v.Found {
				t.Fatalf("shard %d API still reports %s: %+v", s, name, v)
			}
		}
		if _, ok := n.record(s, top, shardB, y); ok {
			t.Fatalf("shard %d still records y", s)
		}
	}
	tip := func(s int) core.ID { return n.atHeight(s, top) }
	for s, want := range map[int]uint64{shardA: 100, shardB: 7, shardC: 0} {
		if a := n.account(s, tip(s), alice); a.Balance != want || a.Nonce != 0 {
			t.Fatalf("Alice on %d: %+v, want %d", s, a, want)
		}
	}
	for s := range n.shards {
		if b := n.account(s, tip(s), bob); b.Balance != 0 {
			t.Fatalf("Bob on %d: %+v", s, b)
		}
		if f := n.supply(s, tip(s)); f != (account.Supply{}) {
			t.Fatalf("shard %d supply %+v", s, f)
		}
	}
	n.conserved(107, alice, bob)
	// The replaced branch never comes back.
	m := B.nodes[0]
	if e := B.deliver(m, oldB130); e == nil {
		t.Fatal("old B130 accepted again")
	}
	if e := B.deliver(m, oldB131); e == nil {
		t.Fatal("old B131 accepted without its parent")
	}
	if e := C.deliver(C.nodes[0], oldC160); e == nil {
		t.Fatal("old C160 accepted again")
	}
	if head, _ := m.store.Head(ctx); head != tip(shardB) {
		t.Fatal("re-delivery moved the head")
	}
	// Signing records never roll back.
	for _, m := range B.nodes {
		if v, h := m.sealer.Signed(); v == 0 && h < 130 {
			t.Fatalf("B member %d sealer record %d/%d", m.index, v, h)
		}
	}
	// Finality: no replaced block was ever finalized (cluster.check runs
	// every slot and records every finalized height globally); what is
	// final is on the new branches and on disk.
	n.checkS54Finality(top, map[int]core.ID{shardA: n.atHeight(shardA, 100), shardB: b130.ID(), shardC: c160.ID()})
	// Equal to a full replay of every new branch from the archive alone,
	// under each chain's own fee table by height.
	for s := range n.shards {
		n.replay(s, top)
	}
}

// checkS54Optimistic asserts the state at slot 161 before A replaces A100.
func (n *neighborNet) checkS54Optimistic(x1, x2, y, z, w core.Transaction) {
	t := n.t
	for name, at := range map[string]struct {
		s    int
		tx   core.Transaction
		want uint64
	}{"x1": {shardA, x1, 100}, "x2": {shardA, x2, 100}, "y": {shardB, y, 130}, "z": {shardB, z, 131}, "w": {shardC, w, 161}} {
		if got := n.includedAt(at.s, at.tx, 161); got != at.want {
			t.Fatalf("%s included at %d, want %d", name, got, at.want)
		}
	}
	for _, hop := range []struct {
		s    int
		h    uint64
		role account.TransferRole
	}{{shardA, 100, account.TransferSent}, {shardB, 130, account.TransferForwarded}, {shardC, 160, account.TransferCredited}} {
		if r, ok := n.record(hop.s, hop.h, shardA, x2); !ok || r.Role != hop.role {
			t.Fatalf("x2 hop record on %d@%d: %+v %v", hop.s, hop.h, r, ok)
		}
	}
	if a := n.account(shardC, n.atHeight(shardC, 160), n.user.addr); a.Balance != 65 {
		t.Fatalf("C160 credit: %+v", a)
	}
	if a := n.account(shardB, n.atHeight(shardB, 131), n.user.addr); a.Balance != 0 || a.Nonce != 2 {
		t.Fatalf("B131 after y and z: %+v", a)
	}
	if fb, fc := n.finalized(shardB), n.finalized(shardC); fb >= 130 || fc >= 160 {
		t.Fatalf("finalized past unfinal references: B %d C %d", fb, fc)
	}
}

// checkS54Finality logs each shard's head and finality, requires that a
// finality at or above the replaced height is the rebuilt block, then
// restarts one member per shard from disk: the head, its finality and the
// refusal to rewind below it survive, and the full ledger re-verifies.
func (n *neighborNet) checkS54Finality(top uint64, rebuilt map[int]core.ID) {
	t := n.t
	for s, c := range n.shards {
		at := rebuilt[s]
		rb := c.block(c.nodes[0], at)
		f := n.finalized(s)
		t.Logf("shard %d: head %d, finalized %d (rebuilt block at %d)", s, c.head(c.nodes[0]).Header.Height, f, rb.Header.Height)
		if f >= rb.Header.Height && n.atHeight(s, rb.Header.Height) != at {
			t.Fatalf("shard %d finalized a block other than the rebuilt one at %d", s, rb.Header.Height)
		}
		m := c.nodes[1]
		head := c.head(m)
		before, e := HeaderFinality(head)
		if e != nil {
			t.Fatal(e)
		}
		c.crash(m)
		c.start(m)
		again := c.head(m)
		after, e := HeaderFinality(again)
		if e != nil || again.ID() != head.ID() || after.Finalized.Height != before.Finalized.Height || string(after.Finalized.ID) != string(before.Finalized.ID) {
			t.Fatalf("shard %d restart lost head or finality: %d → %d %v", s, before.Finalized.Height, after.Finalized.Height, e)
		}
		if e := m.store.VerifyAll(n.ctx); e != nil {
			t.Fatalf("shard %d ledger re-verification: %v", s, e)
		}
		if before.Finalized.Height > 0 {
			if _, e := m.store.Rewind(n.ctx, n.atHeight(s, before.Finalized.Height-1)); !errors.Is(e, chaincap.ErrBelowFinality) {
				t.Fatalf("shard %d rewind below persisted finality: %v", s, e)
			}
		}
	}
}

// syncAt opens a fresh neighbor Sync for shard s on its own archive at path,
// fetching from the given provider URLs.
func (n *neighborNet) syncAt(s int, path string, urls ...string) (*neighbor.Sync, func()) {
	n.t.Helper()
	db, e := testbackend.Bolt(n.t, path).Open(n.ctx)
	if e != nil {
		n.t.Fatal(e)
	}
	store, e := neighbor.NewStore(n.ctx, db)
	if e != nil {
		n.t.Fatal(e)
	}
	cfg, e := neighbor.ConfigFor(n.layouts[s])
	if e != nil {
		n.t.Fatal(e)
	}
	var providers []neighbor.Provider
	for _, u := range urls {
		c, e := neighbor.NewClient(u, nil)
		if e != nil {
			n.t.Fatal(e)
		}
		providers = append(providers, c)
	}
	sync, e := neighbor.New(n.ctx, cfg, n.vs[s], store, providers...)
	if e != nil {
		n.t.Fatal(e)
	}
	return sync, func() { db.Close() }
}

// CV-20 on three real PoA shards: A's whole member set equivocates — a
// twin of A with the same keys and genesis finalizes a different chain. B,
// fetching A from an honest and from the twin's server, holds two validly
// finalized conflicting headers: it raises the isolation alert (SafetyHalt)
// naming both, stops voting on and rebuilding over A, keeps serving C, and
// the alert survives a restart. (Forged finality is rejected outright:
// TestNeighborVerifierRejectsForgery.)
func TestS54ConflictingFinalityIsolatesThreeShards(t *testing.T) {
	const k = 30
	n := newNeighborNetWith(t, neighborSpec{k: k, shards: 3, balances: []uint64{0, 100, 0}})
	A := n.shards[shardA]
	twin := newClusterSpec(t, len(A.members), byte(shardA+1))
	twin.network, twin.model, twin.layout = A.network, A.model, A.layout
	refs, closeRefs := n.syncAt(shardA, filepath.Join(t.TempDir(), "twin-neighbor.db"), n.urls[shardA])
	defer closeRefs()
	twin.refs = refs
	twin.boot()
	defer twin.close()
	if twin.genesis != A.genesis {
		t.Fatal("twin does not share A's genesis")
	}
	// The twin diverges at height 2 with a transaction the real A never saw.
	chain := twin.nodes[0].p.ExecutionModel().(*account.Engine).Chain()
	raw := local(shardA, 1, 1, 0, xsUser(1, 't').addr)
	if e := raw.Sign(n.ctx, suite.Key(n.user.key), chain); e != nil {
		t.Fatal(e)
	}
	tx, e := account.Wrap(raw, chain)
	if e != nil {
		t.Fatal(e)
	}
	for slot := 1; slot <= 12; slot++ {
		if slot == 2 {
			twin.pool = append(twin.pool, tx)
		}
		n.step()
		twin.step()
	}
	honest, forked := A.head(A.nodes[0]), twin.head(twin.nodes[0])
	hf, _ := HeaderFinality(honest)
	tf, _ := HeaderFinality(forked)
	if hf.Finalized.Height < 3 || tf.Finalized.Height < 3 {
		t.Fatalf("both sides must finalize past the fork: %d / %d", hf.Finalized.Height, tf.Finalized.Height)
	}
	if A.block(A.nodes[0], n.atHeight(shardA, 2)).ID() == twin.block(twin.nodes[0], twin.ancestorAt(twin.nodes[0], 2)).ID() {
		t.Fatal("twin did not diverge at 2")
	}
	srv := httptest.NewServer(neighbor.Handler(neighbor.Static(map[uint32]neighbor.Serving{shardA: clusterServing{c: twin}}), 2))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "observer.db")
	obs, closeObs := n.syncAt(shardB, path, n.urls[shardB], srv.URL)
	if e := obs.Prefetch(n.ctx); e != nil && !errors.Is(e, shardcap.ErrUnavailable) && !errors.Is(e, neighbor.ErrSafetyHalt) {
		t.Fatal(e)
	}
	if _, e := obs.Header(n.ctx, shardA, forked.ID()); !errors.Is(e, neighbor.ErrSafetyHalt) {
		if _, e2 := obs.Header(n.ctx, shardA, honest.ID()); !errors.Is(e2, neighbor.ErrSafetyHalt) {
			t.Fatalf("conflicting finality not detected: %v / %v", e, e2)
		}
	}
	halts := obs.Halts()
	if len(halts) != 1 || halts[0].Shard != shardA {
		t.Fatalf("halts %+v", halts)
	}
	named := map[core.ID]bool{}
	for _, raw := range [][]byte{halts[0].A, halts[0].B} {
		id, _, e := n.vs[shardB].Link(shardA, raw)
		if e != nil {
			t.Fatal(e)
		}
		named[id] = true
	}
	t.Logf("isolation alert on A: %s (evidence names %d headers)", halts[0].Err, len(named))
	if len(named) != 2 {
		t.Fatal("evidence does not name two conflicting headers")
	}
	if ok, e := obs.Finalized(n.ctx, shardA, n.atHeight(shardA, 1)); ok || !errors.Is(e, neighbor.ErrSafetyHalt) {
		t.Fatalf("votes over A not stopped: %v %v", ok, e)
	}
	if _, _, e := obs.Fork(n.ctx, shardA, n.atHeight(shardA, 1)); !errors.Is(e, neighbor.ErrSafetyHalt) {
		t.Fatalf("rollback over A not stopped: %v", e)
	}
	cf, _ := HeaderFinality(n.shards[shardC].head(n.shards[shardC].nodes[0]))
	if ok, e := obs.Finalized(n.ctx, shardC, core.ID(string(cf.Finalized.ID))); e != nil || !ok {
		t.Fatalf("C isolated too: %v %v", ok, e)
	}
	closeObs()
	again, closeAgain := n.syncAt(shardB, path)
	defer closeAgain()
	if h := again.Halts(); len(h) != 1 || h[0].Shard != shardA {
		t.Fatalf("restart forgot the alert: %+v", h)
	}
}
