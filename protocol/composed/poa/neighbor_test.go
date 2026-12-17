package poa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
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
	k        uint64
	balances [2]uint64
	fees     [2]account.FeeTable
}

// newNeighborNetWith builds two sharded account chains under the neighbor
// protocol: cross-shard transfers are credited K slots later from the
// neighbor input, without claims.
func newNeighborNetWith(t *testing.T, spec neighborSpec) *neighborNet {
	ctx := context.Background()
	platform := sha256.Sum256([]byte("neighbor test platform"))
	net := &neighborNet{t: t, ctx: ctx, k: spec.k, user: xsUser(0, 'n')}
	var raws [2][]byte
	ids := make([]core.ID, 2)
	for s := range uint64(2) {
		l := &shardcap.Layout{Platform: platform, Shard: s + 1, Delay: spec.k, PairMessages: 8, Chains: shardcap.Table([]uint64{0, 0}, []core.ID{core.ID(make([]byte, 32)), core.ID(make([]byte, 32))})}
		c := newClusterSpec(t, 4, byte(s+1))
		c.network = account.ShardNetwork(platform[:], s+1)
		var alloc []assetcap.Allocation
		if b := spec.balances[s]; b != 0 {
			alloc = []assetcap.Allocation{{Address: net.user.addr, Amount: assetcap.Units(b)}}
		}
		self, fees := s+1, spec.fees[s]
		c.model = func() (cmodel.Engine, error) {
			return account.New(account.Config{Network: c.network, Signatures: suite.Verifier{}, Allocations: alloc, Fees: fees,
				Shard: &account.ShardConfig{Platform: platform[:], ID: self}})
		}
		c.layout = l
		engine, e := c.model()
		if e != nil {
			t.Fatal(e)
		}
		members, _ := NewMembers(MembersConfig{Members: c.members})
		rule, _ := New(Config{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot}, Deps{Members: members, Verifier: &suite.Verifier{}})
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
			Shards: []NeighborShard{{Layout: net.layouts[o], Members: net.shards[o].members, Genesis: raws[o]}}}, NeighborVerifierDeps{Verifier: &suite.Verifier{}})
		if e != nil {
			t.Fatal(e)
		}
		net.vs[s] = v
		srv := httptest.NewServer(neighbor.Handler(neighbor.Static(map[uint64]neighbor.Serving{uint64(o + 1): clusterServing{net.shards[o]}}), 2))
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

// transfer submits one cross-shard transfer of 1 from the user on shard 1 to
// the same address on shard 2.
func (n *neighborNet) transfer() {
	n.user.nonce++
	n.submit(0, account.Transaction{Kind: account.KindXTransfer, Shard: account.ShardID(1), DstShard: account.ShardID(2), Nonce: n.user.nonce, To: n.user.addr, Amount: assetcap.Units(1), Fee: assetcap.Units(1)})
}

// submit signs raw with the user's key for shard s and pools it there.
func (n *neighborNet) submit(s int, raw account.Transaction) core.Transaction {
	n.t.Helper()
	chain := n.shards[s].nodes[0].p.ExecutionModel().(*account.Engine).Chain()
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
		if core.ID(string(b1.Header.Links[shardcap.Parent].Ref)) != want {
			t.Fatalf("shard 2@%d references %x, want %x", h, b1.Header.Links[shardcap.Parent].Ref, want)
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
			m, e := shardcap.DecodeEnvelope(it)
			if e != nil || m.Dst != 2 || m.Origin != 1 {
				t.Fatalf("envelope %+v %v", m, e)
			}
		}
		nonEmpty += len(in[0].Items)
	}
	if nonEmpty == 0 {
		t.Fatal("no non-empty list exercised")
	}
	// Finality evidence from shard 1's own certificates.
	f, _ := HeaderFinality(heads[0])
	if f.Finalized.Height == 0 || !n.syncs[1].Finalized(1, core.ID(string(f.Finalized.ID))) {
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
		if _, e := v.Verify(ctx, 1, fr, parent); e == nil {
			t.Fatalf("%s forgery accepted", name)
		}
	}
	// Out roots: the verifier recomputes the root of the committed list.
	h5, _ := v.Verify(ctx, 1, raw, parent)
	items, e := clusterServing{n.shards[0]}.Outbox(ctx, h5.ID, 2)
	if e != nil {
		t.Fatal(e)
	}
	if r, e := v.OutRoot(h5, 2, items); e != nil || string(r) != string(h5.Out[2]) {
		t.Fatalf("out root %v", e)
	}
	if len(items) > 0 {
		if r, _ := v.OutRoot(h5, 2, items[1:]); string(r) == string(h5.Out[2]) {
			t.Fatal("shortened list matches")
		}
	}
	if _, e := v.OutRoot(h5, 2, [][]byte{[]byte("junk")}); e == nil {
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

// A shard-1 proposer goes offline: shard 1 fills its height under a timeout
// certificate in the next view, shard 2's neighbor verifier accepts the view
// change and rejects a missing or forged certificate, and shard 2 keeps
// referencing shard 1 at h−K across the fill. With shard 1 then stalled (no
// quorum), shard 2 waits at the first height whose reference is missing,
// signs no timeouts and never substitutes an empty list; once shard 1
// recovers, both catch up with the slot clock.
func TestNeighborViewChangeAndRecovery(t *testing.T) {
	n := newNeighborNet(t)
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
	if len(fill.Header.Timeout) == 0 || fill.Header.View != h0.Header.View+1 || len(fill.Transactions) != 0 {
		t.Fatalf("height %d not filled under a certificate: view %d", fill.Header.Height, fill.Header.View)
	}
	hf := fill.Header.Height
	// Legal view change, then the following block in the same view.
	parent, _ := n.verified(hf - 1)
	raw, _ := clusterServing{s0}.Block(ctx, fill.ID())
	fh, e := n.vs[1].Verify(ctx, 1, raw, parent)
	if e != nil || fh.Score.View != fill.Header.View {
		t.Fatalf("legal view change rejected: %v", e)
	}
	nextRaw, _ := clusterServing{s0}.Block(ctx, n.atHeight(0, hf+1))
	if _, e = n.vs[1].Verify(ctx, 1, nextRaw, fh); e != nil {
		t.Fatalf("block after the fill: %v", e)
	}
	tc, _ := DecodeTimeoutCertificate(fill.Header.Timeout)
	encode := func(c TimeoutCertificate) []byte {
		b, err := c.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	short := tc
	short.Signatures = tc.Signatures[1:]
	short.Signers = bytes.Clone(tc.Signers)
	first := tc.Indices()[0]
	short.Signers[first/8] &^= 0x80 >> (first % 8)
	for len(short.Signers) > 1 && short.Signers[len(short.Signers)-1] == 0 {
		short.Signers = short.Signers[:len(short.Signers)-1]
	}
	badSig := tc
	badSig.Signatures = append([][]byte(nil), tc.Signatures...)
	badSig.Signatures[0] = bytes.Clone(tc.Signatures[0])
	badSig.Signatures[0][0] ^= 1
	otherHeight := tc
	otherHeight.Height++
	for name, mutate := range map[string]func(*composed.Envelope){
		"missing certificate": func(e *composed.Envelope) { e.Header.Timeout = nil },
		"view skips":          func(e *composed.Envelope) { e.Header.View++ },
		"below quorum":        func(e *composed.Envelope) { e.Header.Timeout = encode(short) },
		"forged signature":    func(e *composed.Envelope) { e.Header.Timeout = encode(badSig) },
		"other height":        func(e *composed.Envelope) { e.Header.Timeout = encode(otherHeight) },
		"garbage":             func(e *composed.Envelope) { e.Header.Timeout = []byte{1, 2, 3} },
	} {
		forged, _ := composed.DecodeNeighbor(raw)
		mutate(&forged)
		fr, err := composed.EncodeNeighbor(forged)
		if err != nil {
			t.Fatal(err)
		}
		if _, e := n.vs[1].Verify(ctx, 1, fr, parent); e == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	regress, _ := composed.DecodeNeighbor(nextRaw)
	regress.Header.View = h0.Header.View
	if rr, _ := composed.EncodeNeighbor(regress); func() error { _, e := n.vs[1].Verify(ctx, 1, rr, fh); return e }() == nil {
		t.Fatal("view regression after the fill accepted")
	}
	// Shard 2 referenced the fill at hf+K.
	s1 := n.shards[1]
	if b := s1.block(s1.nodes[0], n.atHeight(1, hf+nbrK)); core.ID(string(b.Header.Links[shardcap.Parent].Ref)) != fill.ID() {
		t.Fatal("shard 2 did not reference the fill block")
	}
	// Shard 1 loses its quorum: it stops at an offline proposer's height.
	h0 = s0.head(s0.nodes[0])
	var down []*clusterNode
	for i := range 2 {
		down = append(down, s0.nodes[Proposer(h0.Header.Height+1+uint64(i), h0.Header.View, len(s0.nodes))])
	}
	for _, d := range down {
		s0.crash(d)
	}
	for range 3 * nbrK {
		n.step()
	}
	stall := s0.head(s0.online()).Header.Height
	if stall != h0.Header.Height {
		t.Fatalf("shard 1 advanced to %d without quorum (from %d)", stall, h0.Header.Height)
	}
	h1 := s1.head(s1.nodes[0]).Header.Height
	if h1 != stall+nbrK {
		t.Fatalf("shard 2 at %d, want to wait at %d (shard 1 stalled at %d)", h1, stall+nbrK, stall)
	}
	if s1.fills() != 0 {
		t.Fatal("shard 2 filled a height while waiting for neighbor data")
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
		if core.ID(string(b.Header.Links[shardcap.Parent].Ref)) != n.atHeight(0, h-nbrK) {
			t.Fatalf("shard 2@%d references a non-canonical shard 1 block", h)
		}
	}
}
