package poa

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"testing"

	heightapi "github.com/lengzhao/GoChainKit/api/height"
	cmodel "github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	storagecap "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/replication/neighbor"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
)

// Two real PoA shards (0 and 1, K=3) reference each other through
// replication/neighbor over the D10 HTTP interface: every member drafts and
// validates links through a Sync whose verifier is this package's
// NeighborVerifier and whose provider is the other shard's ledger.

const nbrK = 3

// outboundModel turns every receipt into one transfer envelope to the other
// shard, so blocks with transactions carry non-empty lists.
type outboundModel struct {
	*account.Engine
	self, other uint32
	platform    [32]byte
}

func (m outboundModel) OutboundEnvelopes(rs []core.Receipt) ([]shardcap.Envelope, error) {
	var out []shardcap.Envelope
	for _, r := range rs {
		tx := sha256.Sum256([]byte(r.TransactionID))
		out = append(out, shardcap.Envelope{Version: shardcap.EnvelopeVersion, Kind: shardcap.KindTransfer, Platform: m.platform,
			Origin: m.self, OriginTx: tx, Dst: m.other, NextHop: m.other, Payload: shardcap.Transfer{From: tx, To: tx, Amount: 1}.Encode()})
	}
	return out, nil
}

// clusterServing serves the current ledger of a cluster's first member.
type clusterServing struct{ c *cluster }

func (s clusterServing) local() (*neighbor.Local, error) {
	n := s.c.nodes[0]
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

func (s clusterServing) Outbox(ctx context.Context, id core.ID, hop uint32) ([][]byte, error) {
	l, e := s.local()
	if e != nil {
		return nil, e
	}
	return l.Outbox(ctx, id, hop)
}

type neighborNet struct {
	t       *testing.T
	ctx     context.Context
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
	ctx := context.Background()
	platform := sha256.Sum256([]byte("neighbor test platform"))
	net := &neighborNet{t: t, ctx: ctx, user: xsUser(0, 'n')}
	var raws [2][]byte
	ids := make([]core.ID, 2)
	for s := range uint32(2) {
		l := &shardcap.Layout{Platform: platform, Shard: s, Delay: nbrK, PairMessages: 8, Activation: []uint64{0, 0}, Genesis: []core.ID{core.ID(make([]byte, 32)), core.ID(make([]byte, 32))}}
		c := newClusterSpec(t, 4, byte(s+1))
		c.network = account.ShardNetwork(platform[:], s)
		var alloc []assetcap.Allocation
		if s == 0 {
			alloc = []assetcap.Allocation{{Address: net.user.addr, Amount: 1_000_000}}
		}
		self, other := s, 1-s
		c.model = func() (cmodel.Engine, error) {
			e, err := account.New(account.Config{Network: c.network, Signatures: suite.Verifier{}, Allocations: alloc})
			return outboundModel{Engine: e, self: self, other: other, platform: platform}, err
		}
		c.layout = l
		engine, e := c.model()
		if e != nil {
			t.Fatal(e)
		}
		members, _ := NewMembers(MembersConfig{Members: c.members})
		rule, _ := New(Config{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, EpochSlots: 100}, Deps{Members: members, Verifier: &suite.Verifier{}})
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
		copy(l.Genesis, ids)
	}
	for s := range 2 {
		o := 1 - s
		v, e := NewNeighborVerifier(NeighborVerifierConfig{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, EpochSlots: 100,
			Shards: []NeighborShard{{Layout: net.layouts[o], Members: net.shards[o].members, Genesis: raws[o]}}}, NeighborVerifierDeps{Verifier: &suite.Verifier{}})
		if e != nil {
			t.Fatal(e)
		}
		net.vs[s] = v
		srv := httptest.NewServer(neighbor.Handler(neighbor.Static(map[uint32]neighbor.Serving{uint32(o): clusterServing{net.shards[o]}}), 2))
		t.Cleanup(srv.Close)
		net.urls[s] = srv.URL
		net.dbs[s] = filepath.Join(t.TempDir(), "neighbor.db")
		net.syncs[s] = net.open(s, true)
		net.shards[s].refs = net.syncs[s]
	}
	for _, c := range net.shards {
		c.boot()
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
	}
	sync, e := neighbor.New(n.ctx, cfg, n.vs[s], store, providers...)
	if e != nil {
		n.t.Fatal(e)
	}
	return sync
}

func (n *neighborNet) transfer() {
	u := n.user
	u.nonce++
	raw := account.Transaction{Kind: account.KindTransfer, Shard: account.ShardID(0), Nonce: u.nonce, To: u.addr, Amount: 1, Fee: 1}
	chain := n.shards[0].nodes[0].p.ExecutionModel().(outboundModel).Chain()
	if e := raw.Sign(n.ctx, suite.Key(u.key), chain); e != nil {
		n.t.Fatal(e)
	}
	tx, e := account.Wrap(raw, chain)
	if e != nil {
		n.t.Fatal(e)
	}
	n.shards[0].pool = append(n.shards[0].pool, tx)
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
	// Every block of shard 1 above K references shard 0 at h−K, and the
	// lists it consumes are the ones shard 0 committed.
	var nonEmpty int
	for h := uint64(nbrK + 1); h <= 14; h++ {
		b1 := n.shards[1].block(n.shards[1].nodes[0], n.atHeight(1, h))
		want := n.atHeight(0, h-nbrK)
		if core.ID(string(b1.Header.Links[shardcap.Parent].Ref)) != want {
			t.Fatalf("shard 1@%d references %x, want %x", h, b1.Header.Links[shardcap.Parent].Ref, want)
		}
		in, e := n.syncs[1].Inputs(ctx, h)
		if e != nil || len(in) != 1 || in[0].Block != want {
			t.Fatalf("inputs %d: %+v %v", h, in, e)
		}
		src := n.shards[0].block(n.shards[0].nodes[0], want)
		if len(in[0].Items) != len(src.Transactions) {
			t.Fatalf("shard 0@%d has %d transactions, list holds %d", h-nbrK, len(src.Transactions), len(in[0].Items))
		}
		for _, it := range in[0].Items {
			m, e := shardcap.DecodeEnvelope(it)
			if e != nil || m.Dst != 1 || m.Origin != 0 {
				t.Fatalf("envelope %+v %v", m, e)
			}
		}
		nonEmpty += len(in[0].Items)
	}
	if nonEmpty == 0 {
		t.Fatal("no non-empty list exercised")
	}
	// Finality evidence from shard 0's own certificates.
	f, _ := HeaderFinality(heads[0])
	if f.Finalized.Height == 0 || !n.syncs[1].Finalized(0, core.ID(string(f.Finalized.ID))) {
		t.Fatalf("finalized %d not proven to the neighbor", f.Finalized.Height)
	}
	// Restart offline: every fetched slot replays from the archive.
	if e := n.open_[1].Close(); e != nil {
		t.Fatal(e)
	}
	off := n.open(1, false)
	for h := uint64(nbrK); h <= 14; h++ {
		in, e := off.Inputs(ctx, h)
		if e != nil || in[0].Block != n.atHeight(0, h-nbrK) {
			t.Fatalf("offline %d: %+v %v", h, in, e)
		}
	}
	if st := off.Stats(); st.Misses != 0 {
		t.Fatalf("offline replay fetched: %+v", st)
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
	g, _ := v.Genesis(0)
	parent := g
	for h := uint64(1); h <= 4; h++ {
		raw, _ := clusterServing{n.shards[0]}.Block(ctx, n.atHeight(0, h))
		if parent, e = v.Verify(ctx, 0, raw, parent); e != nil {
			t.Fatal(e)
		}
	}
	if string(parent.Raw) != string(parentRaw) {
		t.Fatal("verified chain mismatch")
	}
	raw, _ := clusterServing{n.shards[0]}.Block(ctx, n.atHeight(0, 5))
	if _, e := v.Verify(ctx, 0, raw, parent); e != nil {
		t.Fatal(e)
	}
	env, _ := composed.DecodeNeighbor(raw)
	for name, mutate := range map[string]func(*composed.Envelope){
		"seal":       func(e *composed.Envelope) { e.Proof[len(e.Proof)-1] ^= 1 },
		"out root":   func(e *composed.Envelope) { e.Header.Links[shardcap.Left].Out[0] ^= 1 },
		"early ref":  func(e *composed.Envelope) { e.Header.Links[shardcap.Left].Ref = nil },
		"extra link": func(e *composed.Envelope) { e.Header.Links[shardcap.Parent] = &composed.Link{Out: make([]byte, 32)} },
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
			t.Fatal(err)
		}
		if _, e := v.Verify(ctx, 0, fr, parent); e == nil {
			t.Fatalf("%s forgery accepted", name)
		}
	}
	// Out roots: the verifier recomputes the root of the committed list.
	h5, _ := v.Verify(ctx, 0, raw, parent)
	items, e := clusterServing{n.shards[0]}.Outbox(ctx, h5.ID, 1)
	if e != nil {
		t.Fatal(e)
	}
	if r, e := v.OutRoot(h5, 1, items); e != nil || string(r) != string(h5.Out[1]) {
		t.Fatalf("out root %v", e)
	}
	if len(items) > 0 {
		if r, _ := v.OutRoot(h5, 1, items[1:]); string(r) == string(h5.Out[1]) {
			t.Fatal("shortened list matches")
		}
	}
	if _, e := v.OutRoot(h5, 1, [][]byte{[]byte("junk")}); e == nil {
		t.Fatal("junk envelope accepted")
	}
}

func cloneEnv(e composed.Envelope) composed.Envelope {
	raw, _ := composed.EncodeNeighbor(e)
	out, _ := composed.DecodeNeighbor(raw)
	return out
}

// atHeight is shard s's canonical block ID at h on its first member.
func (n *neighborNet) atHeight(s int, h uint64) core.ID {
	c, e := clusterServing{n.shards[s]}.Height(n.ctx, h)
	if e != nil || len(c.IDs) == 0 {
		n.t.Fatalf("shard %d height %d: %v", s, h, e)
	}
	return c.IDs[0]
}
