package batchbft

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/network/router"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

// Three disjoint rosters. Register equal bonds in two waves, lower addresses
// in the second wave so the actual election replaces all 21 seats twice.
type elections struct {
	*network
	rosters [3]*fixture
	slots   string
}

func newElections(t *testing.T) *elections {
	return timedElections(t, ChoiceConfig{CheckpointSlots: 24, TermSlots: 240})
}

func timedElections(t *testing.T, cfg ChoiceConfig) *elections {
	n := &network{t: t, ctx: t.Context(), fixture: setup(t), now: 3000, timing: cfg}
	x := &elections{network: n, slots: t.TempDir()}
	x.rosters[0] = n.fixture
	keys := make([]suite.Key, 2*Members)
	for i := range keys {
		keys[i] = suite.Key(ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(i + 30)}, 32)))
	}
	slices.SortFunc(keys, func(a, b suite.Key) int {
		av, bv := asset.AddressOf(a[32:]), asset.AddressOf(b[32:])
		return bytes.Compare(av[:], bv[:])
	})
	for term := 1; term <= 2; term++ {
		f := &fixture{}
		for i := range f.keys {
			k := keys[(2-term)*Members+i]
			pub, err := k.PublicKey(n.ctx)
			must(t, err)
			f.keys[i] = k
			f.set.Members = append(f.set.Members, validator.Member{ID: core.ID(fmt.Sprintf("term%d-%d", term, i)), Key: pub})
		}
		x.rosters[term] = f
	}
	db, err := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "chain.db")})
	must(t, err)
	n.chainDB = &faultBackend{Backend: db}
	n.deps = BatchDeps{Clock: n.clock, Skew: time.Second, Signer: n.keys[20]}
	g := x.configure(0)
	n.start()
	must(t, g.Bind(n.ledger))
	n.genesis, err = n.ledger.Head(n.ctx)
	must(t, err)
	n.create()
	t.Cleanup(func() { must(t, n.ledger.Stop(context.Background())); must(t, n.deps.DB.Close()) })
	return x
}

func (x *elections) configure(term int) *poa.Governed {
	n, t := x.network, x.t
	g, err := poa.NewGoverned(poa.GovernedConfig{Members: x.rosters[0].set.Members})
	must(t, err)
	l := &shard.Layout{Platform: [32]byte{1}, Shard: 1, Delay: 60, PairMessages: 8, Chains: map[uint64]shard.Chain{1: {}}}
	var alloc []assetcap.Allocation
	for _, f := range x.rosters[1:] {
		for _, k := range f.keys {
			alloc = append(alloc, assetcap.Allocation{Address: asset.AddressOf(k[32:]), Amount: assetcap.Units(1000000)})
		}
	}
	n.fixture = x.rosters[term]
	n.configureMembers(l, nil, nil, g, &system.ElectionConfig{TermSlots: n.timing.TermSlots, Seats: Members, MinSelfStake: assetcap.Units(100)}, alloc)
	n.deps.Protocol = n.protocols[0]
	for i, k := range n.keys {
		cfg := poa.SealerConfig{Clock: n.clock, SlotFile: filepath.Join(x.slots, fmt.Sprintf("%d-%d", term, i))}
		n.sealers[i], err = poa.NewSealer(cfg, poa.SealerDeps{Rule: n.schedule.(poa.SealingRule), Signer: k})
		must(t, err)
	}
	return g
}

func (x *elections) register(term int) []core.Transaction {
	f := x.rosters[term]
	chainID := x.protocols[0].ExecutionModel().(*account.Engine).Chain()
	var txs []core.Transaction
	for i, k := range f.keys {
		raw := account.Transaction{Shard: account.ShardID(1), PublicKey: k[32:], Nonce: 1, Call: system.Election.MustCall("Register", system.CandidatePayload{Candidate: &system.Candidate{Member: f.set.Members[i]}, Stake: assetcap.Units(100)})}
		raw.MaxFee = assetcap.Units(raw.GasLimit)
		call, ok := raw.Native()
		if !ok {
			x.t.Fatal("missing registration")
		}
		raw.Allowance = call.Principal()
		must(x.t, call.SignCandidate(x.ctx, k, chainID, suite.Verifier{}))
		var err error
		raw.Call, err = call.Encode()
		must(x.t, err)
		must(x.t, raw.Sign(x.ctx, k, chainID))
		tx, err := account.Wrap(raw, chainID)
		must(x.t, err)
		txs = append(txs, tx)
	}
	return txs
}

func (x *elections) advance(to uint64) core.ID {
	n := x.network
	for {
		p := n.batch.Checkpoint()
		if p.F == to {
			return p.Anchor
		}
		if p.H > to || p.Term != (p.F+1)/n.timing.TermSlots {
			x.t.Fatal(p)
		}
		head := p.Anchor
		for h := p.F + 1; h <= p.H; h++ {
			if h == 1 || h == n.timing.TermSlots+n.timing.CheckpointSlots {
				head = n.add(head, false, x.register(int(h/n.timing.TermSlots)+1)...)
			} else {
				head = n.add(head, true)
			}
		}
		n.decide(head)
		must(n.t, n.batch.Publish(n.ctx))
		if (p.H+1)%n.timing.TermSlots == 0 {
			g := x.configure(int(p.Term) + 1)
			must(n.t, g.Bind(n.ledger))
			n.deps.Signer = n.keys[20]
		}
		n.create()
	}
}

func TestHandoffFork(t *testing.T) {
	x := newElections(t)
	n, ctx := x.network, x.ctx
	f := x.advance(215)
	common := n.extend(f, 23, true)
	losing := n.add(common, false)
	target := n.add(common, true)
	old := n.fixture
	oldBatch := n.batch
	g := x.configure(1)
	must(t, g.Bind(n.ledger))
	snap, err := n.ledger.Snapshot(ctx, target)
	must(t, err)
	locked, ok, err := system.ReadTerm(ctx, snap, 1)
	must(t, err)
	must(t, snap.Close())
	if !ok || locked.Status != system.TermElected || locked.Start != 240 || locked.LockedAt != 120 || len(locked.Members) != Members {
		t.Fatalf("term %+v", locked)
	}
	for i, m := range locked.Members {
		if m.Member.ID != n.set.Members[i].ID {
			t.Fatalf("roster %d: got %s expected %s", i, m.Member.ID, n.set.Members[i].ID)
		}
	}
	tx := n.tx(0)
	suffix := n.extend(n.add(losing, false, tx), 6, false)
	n.check(suffix, f, false)
	x.checkAnnouncement(suffix)
	must(t, oldBatch.Refresh(ctx))
	if status(t, oldBatch.journal).Best != losing {
		t.Fatal("missing higher score")
	}
	// A new key cannot open a voting journal on E246, even with a pinned set.
	d := n.deps
	d.Signer = n.keys[20]
	db, err := backend.NewMemory().Open(ctx)
	must(t, err)
	defer db.Close()
	d.DB = db
	_, err = CreateBatch(poa.WithSet(ctx, n.set.Members), d)
	reject(t, err)
	proof := old.proof(t, Position{0, Precommit}, target)
	for _, v := range proof[:Quorum-1] {
		must(t, oldBatch.Receive(ctx, v))
	}
	reject(t, oldBatch.Publish(ctx))
	n.check(suffix, f, false)
	must(t, oldBatch.Accept(ctx, old.proof(t, Position{4, Prevote}, "")))
	if status(t, oldBatch.journal).Floor.Round != 4 {
		t.Fatal("did not advance")
	}
	must(t, oldBatch.Receive(ctx, proof[Quorum-1]))
	st := status(t, oldBatch.journal)
	if st.Decision != (Evidence{0, target}) || st.Floor.Round != 4 {
		t.Fatal(st)
	}
	_, err = CreateBatch(ctx, d)
	reject(t, err)
	n.chainDB.db.at, n.chainDB.db.committed = 1, true
	if err = oldBatch.Publish(ctx); !errors.Is(err, core.ErrCommitUnknown) {
		t.Fatal(err)
	}
	n.check(target, target, true)
	_, err = CreateBatch(ctx, d)
	if !errors.Is(err, core.ErrConflict) {
		t.Fatal(err)
	}
	// Cold open with a new provider, no remembered roster, and old journal.
	n.fixture = old
	g = x.configure(0)
	n.restart()
	must(t, g.Bind(n.ledger))
	must(t, n.batch.Publish(ctx))
	n.check(target, target, false)
	if _, err = n.ledger.Receipt(ctx, tx.ID()); !errors.Is(err, core.ErrNotFound) {
		t.Fatal("detached receipt", err)
	}
	pending, err := n.pool.Candidates(ctx)
	must(t, err)
	if len(pending) != 1 || pending[0].ID() != tx.ID() {
		t.Fatal("detached transaction not requeued")
	}
	_, err = CreateBatch(ctx, BatchDeps{Protocol: n.deps.Protocol, Ledger: n.ledger, Importer: n.deps.Importer, Signer: old.keys[20], DB: db})
	reject(t, err)
	g = x.configure(1)
	must(t, g.Bind(n.ledger))
	n.deps.Signer = n.keys[20]
	n.create()
	p := n.batch.Checkpoint()
	if p.F != 239 || p.H != 263 || p.Term != 1 || p.Anchor != target || status(t, n.batch.journal).Best != "" {
		t.Fatal(p)
	}
	reject(t, n.batch.Accept(ctx, proof))
	// Rebuild all seven drafts at their original slot times on a fresh sealer.
	head := target
	for h := uint64(240); h <= 246; h++ {
		parent, b, i, _ := n.unsigned(head, false)
		n.now = 1000 + int64(2*h)
		if _, signed := n.sealers[i].Signed(); signed != h {
			t.Fatal("lost production slot", h, signed)
		}
		if _, err = n.sealers[i].Seal(ctx, parent, b); !errors.Is(err, core.ErrNoProposal) {
			t.Fatal("reused slot", h, err)
		}
		n.now = 3000
		head = n.add(head, true)
	}
	head = n.extend(head, 17, true)
	must(t, n.batch.Refresh(ctx))
	if st := status(t, n.batch.journal); st.Best != head || n.batch.journal.state.histories[head].score != 0 {
		t.Fatal(st)
	}
	must(t, n.batch.Receive(ctx, n.vote(t, n.Proposer(0), Position{0, Proposal}, head)))
	v, err := n.batch.Sign(ctx, Position{0, Prevote})
	must(t, err)
	if v.Value != head {
		t.Fatal("old score carried over")
	}
	mixed := n.proof(t, Position{0, Precommit}, head)
	mixed[0] = old.vote(t, 1, Position{0, Precommit}, head)
	reject(t, n.batch.Accept(ctx, mixed))
	n.decide(head)
	must(t, n.batch.Publish(ctx))
	stale, err := n.ledger.DecisionAt(ctx, 239)
	must(t, err)
	if _, err = n.ledger.PublishDecision(ctx, stale); !errors.Is(err, core.ErrConflict) {
		t.Fatal(err)
	}
	if err = n.group.ledger.CheckRewind(ctx, chain.Rewind{Shard: 1, Old: head, Target: losing}); err == nil {
		t.Fatal("rewound finality")
	}
	n.check(head, head, false)
}

func (x *elections) peer(peers map[string]*link, name string) (*link, HostDeps) {
	n := x.network
	l := &link{ProtocolBound: n.protocols[0], peers: peers, name: name, missing: make(chan struct{}, 1)}
	peers[name] = l
	rt, err := router.New(router.Config{}, router.Deps{Network: l})
	must(x.t, err)
	must(x.t, rt.Start(n.ctx))
	x.t.Cleanup(func() { must(x.t, rt.Stop(context.Background())) })
	return l, HostDeps{Protocol: n.deps.Protocol, Ledger: n.ledger, Importer: n.importer.(BlockInstaller), Router: rt, Peers: l}
}

func TestHandoffOffline(t *testing.T) {
	ctx := t.Context()
	dst := newElections(t)
	must(t, dst.ledger.Stop(ctx))
	src := newElections(t)
	final := src.advance(503)
	must(t, src.ledger.Prune(ctx, 1))
	g := src.configure(2)
	src.restart()
	must(t, g.Bind(src.ledger))
	src.check(final, final, false)
	// Reopen the offline ledger and catch up from genesis without access
	// to any voting key. Only the advanced peer at H527 serves requests.
	restarted := dst.configure(0)
	dst.start()
	must(t, restarted.Bind(dst.ledger))
	peers := map[string]*link{}
	server, sd := src.peer(peers, "source")
	sd.Signer = src.keys[0]
	sd.Journal = backend.NewMemory()
	r, err := testBatch(sd, "", 0)
	must(t, err)
	must(t, r.Start(ctx))
	defer r.Stop(ctx)
	_, d := dst.peer(peers, "offline")
	at := dst.genesis
	for h := uint64(23); h <= 503; h += src.timing.CheckpointSlots {
		db, err := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "observe.db")})
		must(t, err)
		d.Journal = db
		obs, err := testBatch(d, "", 0)
		must(t, err)
		must(t, obs.Start(ctx))
		p := obs.batch.Checkpoint()
		if p.Anchor != at || p.H != h || p.Term != h/240 {
			t.Fatal(p)
		}
		_, err = obs.batch.Sign(ctx, Position{0, Prevote})
		reject(t, err)
		if h == 239 {
			// A stale instance or an ID outside the certified segment must
			// not return archived data or stop the serving peer.
			_, err = obs.request(ctx, server.name, query{H: 215})
			reject(t, err)
			_, err = obs.request(ctx, server.name, query{H: h, Height: h, Block: at})
			reject(t, err)
			must(t, r.PreReady())
			server.hideBlocks.Store(true)
		}
		_, err = obs.syncPeer(ctx, server.name, pageSize)
		must(t, err)
		dec, err := src.ledger.DecisionAt(ctx, h)
		must(t, err)
		if status(t, obs.batch.journal).Decision.Value != dec.To.ID {
			t.Fatalf("missing archive proof for H%d", h)
		}
		if h == 239 {
			must(t, obs.tick(ctx, time.Now()))
			dst.check(at, at, false)
			must(t, obs.Stop(ctx))
			server.hideBlocks.Store(false)

			obs, err = testBatch(d, at, time.Millisecond)
			must(t, err)
			recovery, cancel := context.WithTimeout(ctx, 15*time.Second)
			err = obs.Start(recovery)
			cancel()
			must(t, err)
		}
		must(t, obs.tick(ctx, time.Now()))
		if len(obs.batch.Signed()) != 0 {
			t.Fatal("observer signed")
		}
		must(t, obs.Stop(ctx))
		at = dec.To.ID
		dst.check(at, at, false)
		if h == 239 || h == 479 || h == 503 {
			t.Logf("installed F%d from term %d", h, p.Term)
		}
	}
	if at != final {
		t.Fatal("different installed history")
	}
	// New term can now sign on exactly this chain. The genesis key cannot.
	d.Journal = backend.NewMemory()
	d.Signer = dst.keys[0]
	old, err := testBatch(d, "", 0)
	must(t, err)
	reject(t, old.Start(ctx))
	d.Signer = dst.rosters[2].keys[0]
	signer, err := testBatch(d, "", 0)
	must(t, err)
	must(t, signer.Start(ctx))
	defer signer.Stop(ctx)
	v, err := signer.batch.Sign(ctx, Position{0, Prevote})
	must(t, err)
	must(t, r.batch.journal.committee.Verify(ctx, v))
}

// The local observer and local voter must never share a signing identity.
// A syntactically present cursor without its old proof is not a handoff.
func TestHandoffGuards(t *testing.T) {
	n := newNetwork(t)
	ctx := n.ctx
	head := n.extend(n.genesis, 23, true)
	n.decide(head)
	must(t, n.batch.Publish(ctx))
	d, _, err := n.ledger.Finality(ctx)
	must(t, err)
	ledger := &deliveryLedger{BatchLedger: n.ledger, DecisionPreparer: n.ledger, decision: d}
	deps := n.deps
	deps.Ledger = ledger
	deps.DB, err = backend.NewMemory().Open(ctx)
	must(t, err)
	defer deps.DB.Close()
	for _, proof := range [][]byte{nil, d.Proof[:len(d.Proof)-1], bytes.Repeat([]byte{1}, len(d.Proof))} {
		ledger.decision.Proof = proof
		_, err = CreateBatch(ctx, deps)
		reject(t, err)
	}
	ledger.decision = d
	deps.Observer = true
	_, err = CreateBatch(ctx, deps)
	reject(t, err)
	deps.Signer = nil
	b, err := CreateBatch(ctx, deps)
	must(t, err)
	_, err = b.Sign(ctx, Position{0, Prevote})
	reject(t, err)
	deps.Observer = false
	deps.Signer = n.keys[20]
	_, err = RecoverBatch(ctx, deps, head)
	reject(t, err)
	deps.DB = n.deps.DB
	deps.Observer = true
	deps.Signer = nil
	_, err = RecoverBatch(ctx, deps, n.genesis)
	reject(t, err)
}

// Verify the first shard header carrying the new roster and a successor
// while the caller supplies a full execution view.
func (x *elections) checkAnnouncement(tip core.ID) {
	t := x.t
	ctx := composed.WithHistory(x.ctx, x.ledger)
	header := func(height uint64) []byte {
		id, err := x.ledger.AncestorAt(ctx, tip, height)
		must(t, err)
		b, err := x.ledger.Block(ctx, id)
		must(t, err)
		raw, _, err := x.protocols[0].NeighborHeader(b)
		must(t, err)
		return raw
	}
	l := &shard.Layout{Platform: [32]byte{1}, Shard: 1, Delay: 60, PairMessages: 8, Chains: map[uint64]shard.Chain{1: {Genesis: x.genesis}}}
	peer := poa.NeighborShard{Layout: l, Members: x.rosters[0].set.Members, Genesis: header(0), PlaceholderBlocks: true}
	v, err := poa.NewNeighborVerifier(poa.NeighborVerifierConfig{GenesisTime: 1000, SlotSeconds: 2, Shards: []poa.NeighborShard{peer}}, poa.NeighborVerifierDeps{Verifier: suite.Verifier{}})
	must(t, err)
	defer v.Close(ctx)
	prev, err := v.Genesis(1)
	must(t, err)
	for h := uint64(1); h <= 241; h++ {
		prev, err = v.Verify(ctx, 1, header(h), prev)
		must(t, err)
	}
	if !bytes.Equal(prev.Members, shard.AppendMembers(nil, x.rosters[1].set.Members)) {
		t.Fatal("neighbor lost announced roster")
	}
}

// G=180 uses the predecessor of parent 120 for A and of parent 240 for B.
func TestInstalledParentRosters(t *testing.T) {
	x := newElections(t)
	x.advance(239)
	_, _, err := x.group.FinalizedRoster(x.ctx, 1, 240)
	if !errors.Is(err, chain.ErrDependency) {
		t.Fatalf("premature B: %v", err)
	}
	head := x.advance(263)
	for _, h := range []uint64{120, 239, 240, 241} {
		id, ms, err := x.group.FinalizedRoster(x.ctx, 1, h)
		must(t, err)
		ancestor, err := x.ledger.AncestorAt(x.ctx, head, h)
		must(t, err)
		if id != ancestor || !bytes.Equal(ms, shard.AppendMembers(nil, x.rosters[h/240].set.Members)) {
			t.Fatalf("wrong authority at %d", h)
		}
	}
}

func TestConfiguredElection(t *testing.T) {
	x := timedElections(t, ChoiceConfig{CheckpointSlots: 16, TermSlots: 128})
	x.advance(143)
	if x.point.F != 143 || x.point.H != 159 || x.point.Term != 1 || x.fixture != x.rosters[1] {
		t.Fatal(x.point)
	}
}
