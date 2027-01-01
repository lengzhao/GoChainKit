package poa

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"testing"

	heightapi "github.com/lengzhao/GoChainKit/api/height"
	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	cmodel "github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	storagecap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
)

// Two real PoA shards (1 and 2, K=3) reference each other through
// replication/neighbor over the D10 HTTP interface: every member drafts and
// validates links through a Sync whose verifier is this package's
// NeighborVerifier and whose provider is the other shard's ledger.

const nbrK = 3

// clusterServing serves the current ledger of a cluster's first online
// node; with every node down the shard serves nothing.
type clusterServing struct{ c *cluster }

func (s clusterServing) local() (*neighbor.Local, error) {
	var n *clusterNode
	for _, x := range s.c.nodes {
		if x.online {
			n = x
			break
		}
	}
	if n == nil {
		return nil, fmt.Errorf("shard offline: %w", storagecap.ErrNotFound)
	}
	idx, e := heightapi.New(heightapi.Config{}, heightapi.Deps{Protocol: n.p, Ledger: n.store})
	if e != nil {
		return nil, e
	}
	return neighbor.NewLocal(n.store, idx, n.p)
}

func (s clusterServing) Height(ctx context.Context, h uint64) (neighbor.Candidate, error) {
	l, e := s.local()
	if e != nil {
		return neighbor.Candidate{}, e
	}
	return l.Height(ctx, h)
}

func (s clusterServing) Block(ctx context.Context, id core.ID) ([]byte, error) {
	l, e := s.local()
	if e != nil {
		return nil, e
	}
	return l.Block(ctx, id)
}

func (s clusterServing) Outbox(ctx context.Context, id core.ID, hop uint64) ([][]byte, error) {
	l, e := s.local()
	if e != nil {
		return nil, e
	}
	return l.Outbox(ctx, id, hop)
}

type neighborNet struct {
	t       *testing.T
	ctx     context.Context
	k       uint64
	layouts [2]*shardcap.Layout
	shards  [2]*cluster
	syncs   [2]*neighbor.Sync
	vs      [2]*NeighborVerifier
	dbs     [2]string
	open_   [2]storagecap.Database
	user    *user
	urls    [2]string
}

func newNeighborNet(t *testing.T) *neighborNet {
	return newNeighborNetWith(t, neighborSpec{k: nbrK, balances: [2]uint64{1_000_000, 0}})
}

// neighborSpec configures a neighborNet: K, the user's genesis balance on
// each shard (the same address on both chains) and each chain's fee table.
type neighborSpec struct {
	contracts   *account.ContractConfig
	placeholder bool
	compact     bool
	full        bool
	k           uint64
	balances    [2]uint64
	fees        [2]account.FeeTable
}

// newNeighborNetWith builds two sharded account chains under the neighbor
// protocol: cross-shard transfers are credited K slots later from the
// neighbor input, without claims.
func newNeighborNetWith(t *testing.T, spec neighborSpec) *neighborNet {
	ctx := context.Background()
	platform := sha256.Sum256([]byte("neighbor test platform"))
	hub, _ := neighbor.NewHub(struct{}{}, struct{}{})
	net := &neighborNet{t: t, ctx: ctx, k: spec.k, user: xsUser(0, 'n')}
	var raws [2][]byte
	ids := make([]core.ID, 2)
	for s := range uint64(2) {
		l := &shardcap.Layout{Platform: platform, Shard: s + 1, Delay: spec.k, PairMessages: 8, Chains: shardcap.Table([]uint64{0, 0}, []core.ID{core.ID(make([]byte, 32)), core.ID(make([]byte, 32))})}

		c := newClusterSpec(t, 4, byte(s+1))
		c.placeholderBlocks = spec.placeholder
		c.network = account.ShardNetwork(platform[:], s+1)
		var alloc []assetcap.Allocation
		if b := spec.balances[s]; b != 0 {
			alloc = []assetcap.Allocation{{Address: net.user.addr, Amount: assetcap.Units(b)}}
		}
		self, fees := s+1, spec.fees[s]
		c.model = func() (cmodel.Engine, error) {
			return account.New(account.Config{Contracts: spec.contracts, Network: c.network, Signatures: suite.Verifier{}, Allocations: alloc, Fees: fees,
				Shard: &account.ShardConfig{Platform: platform[:], ID: self}})
		}
		c.layout = l
		engine, e := c.model()
		if e != nil {
			t.Fatal(e)
		}
		members, _ := NewMembers(MembersConfig{Members: c.members})
		rule, _ := New(Config{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, PlaceholderBlocks: spec.placeholder}, Deps{Members: members, Verifier: &suite.Verifier{}})
		choice, _ := NewChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: &suite.Verifier{}})
		p, e := composed.New(composed.Config{Network: c.network, GenesisTime: clusterGenesis, StateCommitment: "state-tree/v1", Shard: l}, engine, rule, choice)
		if e != nil {
			t.Fatal(e)
		}
		g, _, e := p.Genesis(ctx)
		if e != nil {
			t.Fatal(e)
		}
		gv, _ := composed.Unwrap(g)
		if raws[s], e = composed.EncodeNeighbor(gv); e != nil {
			t.Fatal(e)
		}
		ids[s], net.layouts[s], net.shards[s] = g.ID(), l, c
	}
	for _, l := range net.layouts {
		l.Chains = shardcap.Table([]uint64{0, 0}, ids)
	}
	for s := range 2 {
		o := 1 - s
		v, e := NewNeighborVerifier(NeighborVerifierConfig{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot,
			Shards: []NeighborShard{{Layout: net.layouts[o], Members: net.shards[o].members, Genesis: raws[o], PlaceholderBlocks: spec.placeholder}}}, NeighborVerifierDeps{Verifier: &suite.Verifier{}})
		if e != nil {
			t.Fatal(e)
		}
		net.vs[s] = v
		if spec.full {
			svc, err := neighbor.NewService(neighbor.ServiceConfig{Layout: net.layouts[s]}, neighbor.ServiceDeps{Verifier: v, Backend: testbackend.Bolt(t, filepath.Join(t.TempDir(), "hub.db")), Hub: hub})
			if err != nil {
				t.Fatal(err)
			}
			if err = svc.Start(ctx); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { svc.Stop(ctx) })
			net.syncs[s] = svc.Sync()
			net.shards[s].refs = svc
			continue
		}
		srv := httptest.NewServer(neighbor.Handler(neighbor.Static(map[uint64]neighbor.Serving{uint64(o + 1): clusterServing{net.shards[o]}}), 2))
		t.Cleanup(srv.Close)
		net.urls[s] = srv.URL
		net.dbs[s] = filepath.Join(t.TempDir(), "neighbor.db")
		net.syncs[s] = net.open(s, true)
		net.shards[s].refs = net.syncs[s]
	}
	for s, c := range net.shards {
		if spec.full {
			c.linked = hub
		}
		c.boot()
		if spec.full {
			n := c.nodes[0]
			idx, err := heightapi.New(heightapi.Config{}, heightapi.Deps{Protocol: n.p, Ledger: n.store})
			if err != nil {
				t.Fatal(err)
			}
			srv, err := neighbor.NewServer(neighbor.ServerConfig{Shard: uint64(s + 1)}, neighbor.ServerDeps{Protocol: n.p, Ledger: n.store, Heights: idx, Hub: hub})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { srv.Close(ctx) })
		}
	}
	t.Cleanup(func() {
		for _, c := range net.shards {
			c.close()
		}
	})
	return net
}

// open builds shard s's Sync on its archive, online or offline.
func (n *neighborNet) open(s int, online bool) *neighbor.Sync {
	db, e := testbackend.Bolt(n.t, n.dbs[s]).Open(n.ctx)
	if e != nil {
		n.t.Fatal(e)
	}
	n.t.Cleanup(func() { db.Close() })
	n.open_[s] = db
	store, e := neighbor.NewStore(n.ctx, db)
	if e != nil {
		n.t.Fatal(e)
	}
	cfg, e := neighbor.ConfigFor(n.layouts[s])
	if e != nil {
		n.t.Fatal(e)
	}
	var providers []neighbor.Provider
	if online {
		c, e := neighbor.NewClient(n.urls[s], nil)
		if e != nil {
			n.t.Fatal(e)
		}
		providers = append(providers, c)
		cfg.Trust.Nodes = providers
	}
	sync, e := neighbor.New(n.ctx, cfg, n.vs[s], store, providers...)
	if e != nil {
		n.t.Fatal(e)
	}
	return sync
}

// transfer submits one cross-shard transfer of 1 from the user on shard 1 to
// the same address on shard 2.
func (n *neighborNet) transfer() {
	n.user.nonce++
	n.submit(0, account.Transaction{Shard: account.ShardID(1), Nonce: n.user.nonce, MaxFee: assetcap.Units(1), Call: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: 2, To: n.user.addr, Amount: assetcap.Units(1)})})
}

// submit signs raw with the user's key for shard s and pools it there.
func (n *neighborNet) submit(s int, raw account.Transaction) core.Transaction {
	n.t.Helper()
	chain := n.shards[s].nodes[0].p.ExecutionModel().(*account.Engine).Chain()
	if v, ok := raw.Native(); ok {
		raw.Allowance = v.Principal()
	}
	if e := raw.Sign(n.ctx, suite.Key(n.user.key), chain); e != nil {
		n.t.Fatal(e)
	}
	tx, e := account.Wrap(raw, chain)
	if e != nil {
		n.t.Fatal(e)
	}
	n.shards[s].pool = append(n.shards[s].pool, tx)
	return tx
}

// step advances both shards one slot; each first prefetches its neighbor.
func (n *neighborNet) step() {
	for s, c := range n.shards {
		if e := n.syncs[s].Prefetch(n.ctx); e != nil && !errors.Is(e, shardcap.ErrUnavailable) {
			n.t.Fatal(e)
		}
		c.step()
	}
}

func TestNeighborSyncBetweenPoAShards(t *testing.T) {
	n := newNeighborNet(t)
	for slot := 1; slot <= 14; slot++ {
		if slot%3 == 1 {
			n.transfer()
		}
		n.step()
	}
	ctx := n.ctx
	heads := [2]composed.Envelope{n.shards[0].head(n.shards[0].nodes[0]), n.shards[1].head(n.shards[1].nodes[0])}
	for s, h := range heads {
		if h.Header.Height != 14 {
			t.Fatalf("shard %d stopped at %d", s, h.Header.Height)
		}
	}
	// Every block of shard 2 above K references shard 1 at h−K, and the
	// lists it consumes are the ones shard 1 committed.
	var nonEmpty int
	for h := uint64(nbrK + 1); h <= 14; h++ {
		b1 := n.shards[1].block(n.shards[1].nodes[0], n.atHeight(1, h))
		want := n.atHeight(0, h-nbrK)
		if core.ID(string(b1.Header.NeighborRefs[shardcap.Parent][:])) != want {
			t.Fatalf("shard 2@%d references %x, want %x", h, b1.Header.NeighborRefs[shardcap.Parent][:], want)
		}
		in, e := n.syncs[1].Inputs(ctx, h)
		if e != nil || len(in) != 1 || in[0].Block != want {
			t.Fatalf("inputs %d: %+v %v", h, in, e)
		}
		src := n.shards[0].block(n.shards[0].nodes[0], want)
		if len(in[0].Items) != len(src.Transactions) {
			t.Fatalf("shard 1@%d has %d transactions, list holds %d", h-nbrK, len(src.Transactions), len(in[0].Items))
		}
		for _, it := range in[0].Items {
			m, e := shardcap.DecodeEnvelope(it, n.layouts[0].Platform, 1)
			if e != nil || m.Dst != 2 || m.Origin != 1 {
				t.Fatalf("envelope %+v %v", m, e)
			}
		}
		nonEmpty += len(in[0].Items)
	}
	if nonEmpty == 0 {
		t.Fatal("no non-empty list exercised")
	}
	// Confirmation follows ordinary signatures. Rebuild derived lists from a trusted source after restart.
	f, err := n.shards[0].checkpoint(n.shards[0].nodes[0])
	if err != nil || f.Finalized.Height == 0 {
		t.Fatal("unconfirmed chain", err)
	}
	if e := n.open_[1].Close(); e != nil {
		t.Fatal(e)
	}
	off := n.open(1, true)
	for h := uint64(nbrK); h <= 14; h++ {
		in, e := off.Inputs(ctx, h)
		if e != nil || in[0].Block != n.atHeight(0, h-nbrK) {
			t.Fatalf("offline %d: %+v %v", h, in, e)
		}
	}
	if st := off.Stats(); st.Misses == 0 {
		t.Fatalf("missing rebuilt outputs: %+v", st)
	}
	if st := n.syncs[1].Stats(); st.Hits == 0 || st.Faults != 0 {
		t.Fatalf("prefetch stats %+v", st)
	}
}

func TestNeighborVerifierRejectsForgery(t *testing.T) {
	n := newNeighborNet(t)
	for range 6 {
		n.transfer()
		n.step()
	}
	v, ctx := n.vs[1], n.ctx
	parentID := n.atHeight(0, 4)
	parentRaw, e := clusterServing{n.shards[0]}.Block(ctx, parentID)
	if e != nil {
		t.Fatal(e)
	}
	g, _ := v.Genesis(1)
	parent := g
	for h := uint64(1); h <= 4; h++ {
		raw, _ := clusterServing{n.shards[0]}.Block(ctx, n.atHeight(0, h))
		if parent, e = v.Verify(ctx, 1, raw, parent); e != nil {
			t.Fatal(e)
		}
	}
	if string(parent.Raw) != string(parentRaw) {
		t.Fatal("verified chain mismatch")
	}
	raw, _ := clusterServing{n.shards[0]}.Block(ctx, n.atHeight(0, 5))
	if _, e := v.Verify(ctx, 1, raw, parent); e != nil {
		t.Fatal(e)
	}
	env, _ := composed.DecodeNeighbor(raw)
	for name, mutate := range map[string]func(*composed.Envelope){
		"seal": func(e *composed.Envelope) { e.Proof[len(e.Proof)-1] ^= 1 },

		"early ref":  func(e *composed.Envelope) { e.Header.NeighborRefs[shardcap.Left] = [32]byte{} },
		"extra link": func(e *composed.Envelope) { e.Header.NeighborRefs[shardcap.Parent] = [32]byte{1} },
		"finality": func(e *composed.Envelope) {
			e.Header.Finality = []byte(`{"Justified":{"Height":4,"ID":null},"Finalized":{"Height":4,"ID":null}}`)
		},
		"view":    func(e *composed.Envelope) { e.Header.View = 1 },
		"binding": func(e *composed.Envelope) { e.Header.Binding = make([]byte, 32) },
	} {
		forged := cloneEnv(env)
		mutate(&forged)
		fr, err := composed.EncodeNeighbor(forged)
		if err != nil {
			if name != "view" && name != "finality" {
				t.Fatal(err)
			}
			continue
		}
		if _, e := v.Verify(ctx, 1, fr, parent); e == nil {
			t.Fatalf("%s forgery accepted", name)
		}
	}
	// Validate the syntax and direction of the derived list.
	h5, _ := v.Verify(ctx, 1, raw, parent)
	items, e := clusterServing{n.shards[0]}.Outbox(ctx, h5.ID, 2)
	if e != nil {
		t.Fatal(e)
	}
	if e := v.ValidateList(h5, 2, items); e != nil {
		t.Fatal(e)
	}
	if e := v.ValidateList(h5, 2, [][]byte{[]byte("junk")}); e == nil {
		t.Fatal("junk envelope accepted")
	}
}

func cloneEnv(e composed.Envelope) composed.Envelope {
	b, err := composed.Wrap(e)
	if err != nil {
		panic(err)
	}
	v, _ := composed.Unwrap(b)
	return v
}

// atHeight is shard s's canonical block ID at h on its first member.
func (n *neighborNet) atHeight(s int, h uint64) core.ID {
	c, e := clusterServing{n.shards[s]}.Height(n.ctx, h)
	if e != nil || len(c.IDs) == 0 {
		n.t.Fatalf("shard %d height %d: %v", s, h, e)
	}
	return c.IDs[0]
}

// verified returns shard 1's verified neighbor header at h on shard 2's
// verifier, checking the chain from genesis.
func (n *neighborNet) verified(h uint64) (shardcap.NeighborHeader, []byte) {
	n.t.Helper()
	v := n.vs[1]
	head, e := v.Genesis(1)
	if e != nil {
		n.t.Fatal(e)
	}
	var raw []byte
	for i := uint64(1); i <= h; i++ {
		if raw, e = (clusterServing{n.shards[0]}).Block(n.ctx, n.atHeight(0, i)); e != nil {
			n.t.Fatal(e)
		}
		if head, e = v.Verify(n.ctx, 1, raw, head); e != nil {
			n.t.Fatalf("verify shard 1@%d: %v", i, e)
		}
	}
	return head, raw
}

// Missed slots are filled without votes and referenced by the neighbor after K slots.
func TestNeighborPlaceholderAndRecovery(t *testing.T) {
	n := newNeighborNetWith(t, neighborSpec{k: nbrK, placeholder: true, balances: [2]uint64{1_000_000, 0}})
	ctx := n.ctx
	for range 4 {
		n.step()
	}
	s0 := n.shards[0]
	h0 := s0.head(s0.nodes[0])
	gone := s0.nodes[Proposer(h0.Header.Height+1, h0.Header.View, len(s0.nodes))]
	s0.crash(gone)
	for range 3 {
		n.step()
	}
	s0.start(gone)
	for range 2 {
		n.step()
	}
	fill := n.shards[0].block(s0.nodes[0], n.atHeight(0, h0.Header.Height+1))
	if !composed.IsPlaceholder(fill) || len(fill.Header.Timeout) != 0 || len(fill.Transactions) != 0 {
		t.Fatalf("height %d not filled with a placeholder block: view %d", fill.Header.Height, fill.Header.View)
	}
	hf := fill.Header.Height
	// Verify the unsigned placeholder block and its signed successor.
	parent, _ := n.verified(hf - 1)
	raw, _ := clusterServing{s0}.Block(ctx, fill.ID())
	fh, e := n.vs[1].Verify(ctx, 1, raw, parent)
	if e != nil || fh.Score.View != fill.Header.View {
		t.Fatalf("placeholder block rejected: %v", e)
	}
	nextRaw, _ := clusterServing{s0}.Block(ctx, n.atHeight(0, hf+1))
	if _, e = n.vs[1].Verify(ctx, 1, nextRaw, fh); e != nil {
		t.Fatalf("block after the fill: %v", e)
	}
	forged, _ := composed.DecodeNeighbor(raw)
	forged.Header.Timeout = []byte{1}
	if fr, err := composed.EncodeNeighbor(forged); err == nil {
		if _, err = n.vs[1].Verify(ctx, 1, fr, parent); err == nil {
			t.Fatal("timeout accepted")
		}
	}
	// Shard 2 referenced the fill at hf+K.
	s1 := n.shards[1]
	if b := s1.block(s1.nodes[0], n.atHeight(1, hf+nbrK)); core.ID(string(b.Header.NeighborRefs[shardcap.Parent][:])) != fill.ID() {
		t.Fatal("shard 2 did not reference the fill block")
	}
	// Multiple missed slots also require no timeout votes.
	h0 = s0.head(s0.nodes[0])
	var down []*clusterNode
	for i := range 2 {
		d := s0.nodes[Proposer(h0.Header.Height+1+uint64(i), 0, len(s0.nodes))]
		down = append(down, d)
		s0.crash(d)
	}
	for range 3 * nbrK {
		n.step()
	}
	if s0.head(s0.online()).Header.Height <= h0.Header.Height {
		t.Fatal("placeholder slots stalled")
	}
	for _, m := range s1.nodes {
		m.voter.mu.Lock()
		waiting := len(m.voter.tvotes)
		m.voter.mu.Unlock()
		if waiting != 0 {
			t.Fatal("shard 2 member signed a timeout while waiting for neighbor data")
		}
	}
	for _, d := range down {
		s0.start(d)
	}
	for range 8 {
		n.step()
	}
	slot := uint64((s0.now - clusterGenesis) / clusterSlot)
	for s, c := range n.shards {
		if h := c.head(c.nodes[0]).Header.Height; h != slot {
			t.Fatalf("shard %d at %d after recovery, slot %d", s, h, slot)
		}
	}
	for h := uint64(nbrK + 1); h <= slot; h++ {
		b := s1.block(s1.nodes[0], n.atHeight(1, h))
		if core.ID(string(b.Header.NeighborRefs[shardcap.Parent][:])) != n.atHeight(0, h-nbrK) {
			t.Fatalf("shard 2@%d references a non-canonical shard 1 block", h)
		}
	}
}

// A second independently executed history is the oracle for both state
// roots. Same signed message, but in slot 56 instead of 55.
func TestLinkedReorg57(t *testing.T) {
	spec := neighborSpec{k: 2, full: true, balances: [2]uint64{0, 1000000}}
	n := newNeighborNetWith(t, spec)
	alt := newNeighborNetWith(t, spec)
	tx := xfer(1, 0, 1, 100, 1, n.user.addr)
	var txID core.ID
	for slot := 1; slot <= 58; slot++ {
		if slot == 55 {
			txID = n.submit(1, tx).ID()
		}
		if slot == 56 {
			if alt.submit(1, tx).ID() != txID {
				t.Fatal("message origin changed")
			}
		}
		if slot <= 57 {
			n.step()
		}
		alt.step()
	}
	ctx := n.ctx
	message := shardcap.MessageID(n.layouts[1].Platform, 2, [32]byte([]byte(txID)), 0)
	checkMessage := func(height uint64, want bool) {
		t.Helper()
		snap, err := n.shards[0].nodes[0].store.Snapshot(ctx, n.atHeight(0, height))
		if err != nil {
			t.Fatal(err)
		}
		defer snap.Close()
		if _, got, err := account.ReadMessageResult(ctx, snap, message); err != nil || got != want {
			t.Fatalf("message at %d: %v %v", height, got, err)
		}
	}
	checkMessage(57, true)
	if n.atHeight(0, 56) != alt.atHeight(0, 56) || n.atHeight(1, 55) == alt.atHeight(1, 55) {
		t.Fatal("unexpected fork")
	}
	if u64(n.supply(0, n.atHeight(0, 57)).In) != 100 {
		t.Fatal("old credit missing")
	}
	for s, c := range n.shards {
		c.now = alt.shards[s].now
	}
	importAt := func(s int, height uint64) {
		c := n.shards[s]
		b, e := alt.shards[s].nodes[0].store.Block(ctx, alt.atHeight(s, height))
		if e != nil {
			t.Fatal(e)
		}
		if e = c.deliver(c.nodes[0], b); e != nil {
			t.Fatalf("shard %d slot %d: %v", s+1, height, e)
		}
	}
	for slot := uint64(55); slot <= 58; slot++ {
		importAt(1, slot)
	}
	head, e := n.shards[0].nodes[0].store.Head(ctx)
	if e != nil || head != alt.atHeight(0, 56) || u64(n.supply(0, head).In) != 0 {
		t.Fatalf("dependent head not rewound to 56: %x %v", head, e)
	}
	checkMessage(56, false)
	if record, err := n.shards[1].nodes[0].store.Transaction(ctx, txID); err != nil || record.BlockID != alt.atHeight(1, 56) {
		t.Fatalf("transaction index: %v %v", record, err)
	}
	n.conserved(1000000, n.user.addr)
	importAt(0, 57)
	if u64(n.supply(0, n.atHeight(0, 57)).In) != 0 {
		t.Fatal("old credit survived")
	}
	checkMessage(57, false)
	importAt(0, 58)
	importAt(0, 58)
	checkMessage(58, true)
	for s, c := range n.shards {
		got, err := c.nodes[0].store.Head(ctx)
		if err != nil || got != alt.atHeight(s, 58) {
			t.Fatalf("shard %d replay divergence: %x %v", s+1, got, err)
		}
		if err = c.nodes[0].store.VerifyAll(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if u64(n.supply(0, n.atHeight(0, 58)).In) != 100 {
		t.Fatal("replayed credit missing or duplicated")
	}
	n.conserved(1000000, n.user.addr)
}

// A1 pays B, A1' removes that payment, then a longer chain on A1 wins.
// B5 is already on disk: no peer re-delivers it and no member signs again.
func TestLinkedPoAReturn(t *testing.T) {
	spec := neighborSpec{k: 4, full: true, balances: [2]uint64{0, 1000000}}
	n, alt, original := newNeighborNetWith(t, spec), newNeighborNetWith(t, spec), newNeighborNetWith(t, spec)
	tx := xfer(1, 0, 1, 100, 1, n.user.addr)
	txID := n.submit(1, tx).ID()
	original.submit(1, tx)
	n.step()
	for range 4 {
		if err := n.syncs[0].Prefetch(n.ctx); err != nil {
			t.Fatal(err)
		}
		n.shards[0].step()
	}
	for range 2 {
		alt.step()
	}
	for range 3 {
		original.step()
	}
	ctx := n.ctx
	dst := n.shards[0].nodes[0].store
	old := n.atHeight(0, 5)
	prefix := n.atHeight(0, 4)
	if n.atHeight(1, 1) != original.atHeight(1, 1) {
		t.Fatal("different transfer histories")
	}
	message := shardcap.MessageID(n.layouts[1].Platform, 2, [32]byte([]byte(txID)), 0)
	check := func(want core.ID, amount uint64) {
		t.Helper()
		got, err := dst.Head(ctx)
		if err != nil || got != want {
			t.Fatalf("destination head %x, want %x: %v", got, want, err)
		}
		snap, err := dst.Snapshot(ctx, got)
		if err != nil {
			t.Fatal(err)
		}
		defer snap.Close()
		if _, exists, err := account.ReadMessageResult(ctx, snap, message); err != nil || exists != (amount != 0) {
			t.Fatalf("message consumed %v: %v", exists, err)
		}
		if u64(n.account(0, got, n.user.addr).Balance) != amount || u64(n.supply(0, got).In) != amount {
			t.Fatal("incorrect credit")
		}
		n.conserved(1000000, n.user.addr)
	}
	deliver := func(from *neighborNet, slot uint64) {
		t.Helper()
		src := n.shards[1]
		src.now = from.shards[1].now
		b, err := from.shards[1].nodes[0].store.Block(ctx, from.atHeight(1, slot))
		if err != nil {
			t.Fatal(err)
		}
		if err = src.deliver(src.nodes[0], b); err != nil {
			t.Fatal(err)
		}
	}
	check(old, 100)
	deliver(alt, 1)
	deliver(alt, 2)
	check(prefix, 0)
	deliver(original, 2)
	deliver(original, 3)
	check(old, 100)
	for _, c := range n.shards {
		if err := c.nodes[0].store.VerifyAll(ctx); err != nil {
			t.Fatal(err)
		}
	}
}
