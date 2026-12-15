package poa

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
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

// clusterServing serves the current ledger of a cluster's first member,
// unavailable while down is set.
type clusterServing struct {
	c    *cluster
	down *atomic.Bool
	// from, when set, picks the member whose ledger is served.
	from *atomic.Int32
}

func (s clusterServing) local() (*neighbor.Local, error) {
	if s.down != nil && s.down.Load() {
		return nil, fmt.Errorf("%w: shard offline", shardcap.ErrUnavailable)
	}
	// from (S5.4 partition drills) overrides serve (S5.3 handover) once set
	n := s.c.nodes[s.c.serve]
	if s.from != nil && s.from.Load() != 0 {
		n = s.c.nodes[s.from.Load()]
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

func (s clusterServing) Outbox(ctx context.Context, id core.ID, hop uint32) ([][]byte, error) {
	l, e := s.local()
	if e != nil {
		return nil, e
	}
	return l.Outbox(ctx, id, hop)
}

type neighborNet struct {
	t       *testing.T
	spec    neighborSpec
	ctx     context.Context
	k       uint64
	layouts []*shardcap.Layout
	shards  []*cluster
	syncs   []*neighbor.Sync
	vs      []*NeighborVerifier
	dbs     []string
	open_   []storagecap.Database
	user    *user
	urls    []string
	// down makes shard s's neighbor API unavailable to its neighbors.
	down []*atomic.Bool
	// from picks the member of shard s whose ledger its neighbors read.
	from []*atomic.Int32
	// s56: every Sync uses the S5.6 choice (neighbor signer majority 3,
	// the local chain as evidence).
	s56 bool
	// served[s] logs the requests shard s's Sync made (its server serves
	// only s's direct neighbors).
	served []*requestLog
}

func newNeighborNet(t *testing.T) *neighborNet {
	return newNeighborNetWith(t, neighborSpec{k: nbrK, balances: []uint64{1_000_000, 0}})
}

// neighborSpec configures a neighborNet: K, the number of shards of the
// 0-rooted binary tree (default 2), the user's genesis balance on each shard
// (the same address on every chain) and each chain's fee table.
type neighborSpec struct {
	// s5x: root (shard 0) votes once child references have a signer
	// majority; non-root shards do not vote (finality from signers and the
	// parent's anchor, tracked by SupportFinality).
	s5x bool
	// bs2p: the root finalizes with block-signature votes (S5x phase 2).
	bs2p bool
	// placeholders: every shard fills missed slots with S5x deterministic
	// placeholders (no timeout certificates).
	placeholders bool
	// rootCap bounds consecutive placeholders on the root (shard 0) when
	// placeholders are on (0: no cap); it enters the root's rule identity.
	rootCap uint64
	// signGate: every non-root member signs only blocks whose child
	// references have signGate distinct signers (S5.5 upward support).
	signGate int
	// s56 turns on the S5.6 neighbor choice: direct signer majority and
	// local references only.
	s56    bool
	k      uint64
	shards int
	// handover reshapes shard handoverShard's cluster (default 1) before
	// genesis (S5x pre-authorized member-set epochs).
	handover      func(*cluster)
	handoverShard int
	// members per shard (default 4).
	members int
	// childMajority is the child signer support the root's votes need
	// (default 3, a majority of 4).
	childMajority int
	// claims turns on S5.9 signed finality declarations on every non-root
	// shard.
	claims bool
	// descent (S5.10): "majority" runs DescentChoice with the shard's
	// majority on every non-root shard and Peer.Descent with the neighbor's
	// majority in every Sync; "final" is the score-only control (majority
	// 0 on both sides: only finalized parent anchors constrain the choice).
	descent string
	// neighborMajority overrides the S5.6 neighbor signer majority (3).
	neighborMajority int
	// finalForkDepth sets S5.7 SideBranchConfig.FinalForkDepth on every
	// member (0: the default 64 window only).
	finalForkDepth int
	balances       []uint64
	fees           []account.FeeTable
}

// treeNeighbors lists the neighbors of shard s in a tree of n shards.
func treeNeighbors(s, n int) []int {
	var out []int
	if s > 0 {
		out = append(out, (s-1)/2)
	}
	for _, c := range []int{2*s + 1, 2*s + 2} {
		if c < n {
			out = append(out, c)
		}
	}
	return out
}

// newNeighborNetWith builds two sharded account chains under the neighbor
// protocol: cross-shard transfers are credited K slots later from the
// neighbor input, without claims.
func newNeighborNetWith(t *testing.T, spec neighborSpec) *neighborNet {
	ctx := context.Background()
	platform := sha256.Sum256([]byte("neighbor test platform"))
	count := max(spec.shards, 2)
	net := &neighborNet{t: t, spec: spec, ctx: ctx, k: spec.k, user: xsUser(0, 'n'), s56: spec.s56,
		layouts: make([]*shardcap.Layout, count), shards: make([]*cluster, count), syncs: make([]*neighbor.Sync, count), vs: make([]*NeighborVerifier, count),
		dbs: make([]string, count), open_: make([]storagecap.Database, count), urls: make([]string, count)}
	for range count {
		net.down = append(net.down, new(atomic.Bool))
		net.from = append(net.from, new(atomic.Int32))
	}
	raws := make([][]byte, count)
	ids := make([]core.ID, count)
	for s := range uint32(count) {
		l := &shardcap.Layout{Platform: platform, Shard: s, Delay: spec.k, PairMessages: 8, Activation: make([]uint64, count)}
		for range count {
			l.Genesis = append(l.Genesis, core.ID(make([]byte, 32)))
		}
		c := newClusterSpec(t, cmp.Or(spec.members, 4), byte(s+1))
		c.claims = spec.claims && s != 0
		c.side.FinalForkDepth = spec.finalForkDepth
		if c.claims && spec.descent != "" {
			m := 0
			if spec.descent == "majority" {
				m = cmp.Or(spec.members, 4)/2 + 1
			}
			c.descent = &m
		}
		if spec.s5x {
			if s == 0 && spec.bs2p {
				c.bs2p, c.bs2pMajority = true, cmp.Or(spec.childMajority, 3)
				c.voterConfig = func(v *VoterConfig) { v.NoVotes = true }
			} else if s == 0 {
				c.voterConfig = func(v *VoterConfig) { v.Gating, v.Majority = "support", cmp.Or(spec.childMajority, 3) }
			} else {
				c.voterConfig = func(v *VoterConfig) { v.NoVotes = true }
			}
		}
		c.placeholders = spec.placeholders
		if spec.signGate > 0 && s > 0 {
			parent := (s - 1) / 2
			c.signGate, c.signParent = spec.signGate, &parent
		}
		if s == 0 {
			c.phCap = spec.rootCap
		}
		c.network = account.ShardNetwork(platform[:], s)
		var alloc []assetcap.Allocation
		if int(s) < len(spec.balances) && spec.balances[s] != 0 {
			alloc = []assetcap.Allocation{{Address: net.user.addr, Amount: spec.balances[s]}}
		}
		var fees account.FeeTable
		if int(s) < len(spec.fees) {
			fees = spec.fees[s]
		}
		self := s
		c.model = func() (cmodel.Engine, error) {
			return account.New(account.Config{Network: c.network, Signatures: suite.Verifier{}, Allocations: alloc, Fees: fees,
				Shard: &account.ShardConfig{Platform: platform[:], ID: self, Count: uint32(count)}})
		}
		c.layout = l
		engine, e := c.model()
		if e != nil {
			t.Fatal(e)
		}
		if int(s) == cmp.Or(spec.handoverShard, 1) && spec.handover != nil {
			spec.handover(c)
		}
		members, _ := NewMembers(c.memberConfig())
		rule, _ := New(Config{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, Placeholders: spec.placeholders, PlaceholderCap: c.phCap}, Deps{Members: members, Verifier: &suite.Verifier{}})
		var choice composed.Choice
		choice, _ = NewChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: &suite.Verifier{}})
		if c.claims {
			choice, _ = NewClaimChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: &suite.Verifier{}})
		}
		if spec.bs2p && s == 0 {
			choice, _ = NewBlockVotes(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: &suite.Verifier{}})
		}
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
	for s := range count {
		var shards []NeighborShard
		serving := map[uint32]neighbor.Serving{}
		for _, o := range treeNeighbors(s, count) {
			mc := net.shards[o].memberConfig()
			ns := NeighborShard{Layout: net.layouts[o], Members: mc.Members, Epochs: mc.Epochs, Genesis: raws[o]}
			if spec.bs2p && o == 0 {
				ns.Rule = "bs2p"
			}
			ns.Placeholders = spec.placeholders
			ns.Claims = net.shards[o].claims
			shards = append(shards, ns)
			serving[uint32(o)] = clusterServing{c: net.shards[o], down: net.down[o], from: net.from[o]}
		}
		v, e := NewNeighborVerifier(NeighborVerifierConfig{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, Shards: shards}, NeighborVerifierDeps{Verifier: &suite.Verifier{}})
		if e != nil {
			t.Fatal(e)
		}
		net.vs[s] = v
		net.served = append(net.served, &requestLog{})
		srv := httptest.NewServer(net.served[s].wrap(neighbor.Handler(neighbor.Static(serving), 2)))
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
	if n.s56 {
		for i := range cfg.Neighbors {
			cfg.Neighbors[i].Majority = cmp.Or(n.spec.neighborMajority, 3)
			switch n.spec.descent {
			case "majority":
				cfg.Neighbors[i].Descent = true
			case "final":
				cfg.Neighbors[i].Majority, cfg.Neighbors[i].Descent = 0, true
			}
		}
	}
	sync, e := neighbor.New(n.ctx, cfg, n.vs[s], store, providers...)
	if e != nil {
		n.t.Fatal(e)
	}
	if n.s56 {
		if e := sync.SetLocal(n.ctx, n.localChain(s)); e != nil {
			n.t.Fatal(e)
		}
		if s == 0 {
			if e := sync.SetAnchors(n.ctx, n.rootAnchors()); e != nil {
				n.t.Fatal(e)
			}
		} else if n.spec.descent != "" {
			if e := sync.SetAnchors(n.ctx, n.floorAnchors(s)); e != nil {
				n.t.Fatal(e)
			}
		}
	}
	return sync
}

// localChain is shard s's canonical chain on its first online member, the
// local evidence of its Sync (S5.6).
func (n *neighborNet) localChain(s int) neighbor.LocalChain {
	return func(ctx context.Context, h uint64) (core.ID, bool, error) {
		c := n.shards[s]
		for i, m := range c.nodes {
			if !m.online {
				continue
			}
			from := new(atomic.Int32)
			from.Store(int32(i))
			cand, e := clusterServing{c: c, from: from}.Height(ctx, h)
			if e != nil || len(cand.IDs) == 0 || h > cand.HeadHeight {
				return "", false, nil
			}
			return cand.IDs[0], true, nil
		}
		return "", false, nil
	}
}

// floorAnchors (S5.10) gives a non-root shard's view of its children the
// anchors of its persisted finality floor (SupportFinality): the child
// blocks the floor block references. Parent references are not anchors.
func (n *neighborNet) floorAnchors(s int) neighbor.LocalAnchors {
	return func(ctx context.Context) (map[uint32]core.ID, error) {
		c := n.shards[s]
		for _, m := range c.nodes {
			if !m.online {
				continue
			}
			floor, e := m.store.FinalityFloor(ctx)
			if e != nil || floor == "" {
				return nil, e
			}
			b := c.block(m, floor)
			slot, e := n.layouts[s].Slot(b.Header.Height)
			if e != nil {
				return nil, e
			}
			out := map[uint32]core.ID{}
			for d, link := range b.Header.Links {
				nb := n.layouts[s].Edge(slot, d).Neighbor
				if link != nil && len(link.Ref) != 0 && nb > uint32(s) && (int(nb)-1)/2 == s {
					out[nb] = core.ID(string(link.Ref))
				}
			}
			return out, nil
		}
		return nil, nil
	}
}

// rootAnchors returns the child blocks the root's newest finalized block
// references, on its first online member (S5.6: the direct parent's
// finalized reference anchors the child's branch).
func (n *neighborNet) rootAnchors() neighbor.LocalAnchors {
	return func(ctx context.Context) (map[uint32]core.ID, error) {
		c := n.shards[0]
		for _, m := range c.nodes {
			if !m.online {
				continue
			}
			f, e := c.finality(c.head(m))
			if e != nil || f.Finalized.Height == 0 {
				return nil, e
			}
			b := c.block(m, core.ID(string(f.Finalized.ID)))
			slot, e := n.layouts[0].Slot(b.Header.Height)
			if e != nil {
				return nil, e
			}
			out := map[uint32]core.ID{}
			for d, link := range b.Header.Links {
				if link != nil && len(link.Ref) != 0 {
					out[n.layouts[0].Edge(slot, d).Neighbor] = core.ID(string(link.Ref))
				}
			}
			return out, nil
		}
		return nil, nil
	}
}

// transfer submits one cross-shard transfer of 1 from the user on shard 0 to
// the same address on shard 1.
func (n *neighborNet) transfer() {
	n.user.nonce++
	n.submit(0, account.Transaction{Kind: account.KindXTransfer, Shard: account.ShardID(0), DstShard: account.ShardID(1), Nonce: n.user.nonce, To: n.user.addr, Amount: 1, Fee: 1})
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
	if f.Finalized.Height == 0 || !func() bool { ok, _ := n.syncs[1].Finalized(n.ctx, 0, core.ID(string(f.Finalized.ID))); return ok }() {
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
	parentRaw, e := clusterServing{c: n.shards[0]}.Block(ctx, parentID)
	if e != nil {
		t.Fatal(e)
	}
	g, _ := v.Genesis(0)
	parent := g
	for h := uint64(1); h <= 4; h++ {
		raw, _ := clusterServing{c: n.shards[0]}.Block(ctx, n.atHeight(0, h))
		if parent, e = v.Verify(ctx, 0, raw, parent); e != nil {
			t.Fatal(e)
		}
	}
	if string(parent.Raw) != string(parentRaw) {
		t.Fatal("verified chain mismatch")
	}
	raw, _ := clusterServing{c: n.shards[0]}.Block(ctx, n.atHeight(0, 5))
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
	items, e := clusterServing{c: n.shards[0]}.Outbox(ctx, h5.ID, 1)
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
	c, e := clusterServing{c: n.shards[s]}.Height(n.ctx, h)
	if e != nil || len(c.IDs) == 0 {
		n.t.Fatalf("shard %d height %d: %v", s, h, e)
	}
	return c.IDs[0]
}

// verified returns shard 0's verified neighbor header at h on shard 1's
// verifier, checking the chain from genesis.
func (n *neighborNet) verified(h uint64) (shardcap.NeighborHeader, []byte) {
	n.t.Helper()
	v := n.vs[1]
	head, e := v.Genesis(0)
	if e != nil {
		n.t.Fatal(e)
	}
	var raw []byte
	for i := uint64(1); i <= h; i++ {
		if raw, e = (clusterServing{c: n.shards[0]}).Block(n.ctx, n.atHeight(0, i)); e != nil {
			n.t.Fatal(e)
		}
		if head, e = v.Verify(n.ctx, 0, raw, head); e != nil {
			n.t.Fatalf("verify shard 0@%d: %v", i, e)
		}
	}
	return head, raw
}

// A shard-0 proposer goes offline: shard 0 fills its height under a timeout
// certificate in the next view, shard 1's neighbor verifier accepts the view
// change and rejects a missing or forged certificate, and shard 1 keeps
// referencing shard 0 at h−K across the fill. With shard 0 then stalled (no
// quorum), shard 1 waits at the first height whose reference is missing,
// signs no timeouts and never substitutes an empty list; once shard 0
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
	raw, _ := clusterServing{c: s0}.Block(ctx, fill.ID())
	fh, e := n.vs[1].Verify(ctx, 0, raw, parent)
	if e != nil || fh.Score.View != fill.Header.View {
		t.Fatalf("legal view change rejected: %v", e)
	}
	nextRaw, _ := clusterServing{c: s0}.Block(ctx, n.atHeight(0, hf+1))
	if _, e = n.vs[1].Verify(ctx, 0, nextRaw, fh); e != nil {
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
		if _, e := n.vs[1].Verify(ctx, 0, fr, parent); e == nil {
			t.Fatalf("%s accepted", name)
		}
	}
	regress, _ := composed.DecodeNeighbor(nextRaw)
	regress.Header.View = h0.Header.View
	if rr, _ := composed.EncodeNeighbor(regress); func() error { _, e := n.vs[1].Verify(ctx, 0, rr, fh); return e }() == nil {
		t.Fatal("view regression after the fill accepted")
	}
	// Shard 1 referenced the fill at hf+K.
	s1 := n.shards[1]
	if b := s1.block(s1.nodes[0], n.atHeight(1, hf+nbrK)); core.ID(string(b.Header.Links[shardcap.Parent].Ref)) != fill.ID() {
		t.Fatal("shard 1 did not reference the fill block")
	}
	// Shard 0 loses its quorum: it stops at an offline proposer's height.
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
		t.Fatalf("shard 0 advanced to %d without quorum (from %d)", stall, h0.Header.Height)
	}
	h1 := s1.head(s1.nodes[0]).Header.Height
	if h1 != stall+nbrK {
		t.Fatalf("shard 1 at %d, want to wait at %d (shard 0 stalled at %d)", h1, stall+nbrK, stall)
	}
	if s1.fills() != 0 {
		t.Fatal("shard 1 filled a height while waiting for neighbor data")
	}
	for _, m := range s1.nodes {
		m.voter.mu.Lock()
		waiting := len(m.voter.tvotes)
		m.voter.mu.Unlock()
		if waiting != 0 {
			t.Fatal("shard 1 member signed a timeout while waiting for neighbor data")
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
			t.Fatalf("shard 1@%d references a non-canonical shard 0 block", h)
		}
	}
}
