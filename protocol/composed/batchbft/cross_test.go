package batchbft

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/api/height"
	"github.com/lengzhao/GoChainKit/cap/chain"
	querycap "github.com/lengzhao/GoChainKit/cap/query"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

type fullShard struct {
	genesisSet *fixture
	setupChain func(shard.ReferenceSource, *neighbor.Hub)
	*network
	layout  *shard.Layout
	raw     []byte
	service *neighbor.Service
	server  *neighbor.Server
}

type fullNode []*fullShard

func newFullNode(t *testing.T, count int) fullNode {
	node := make(fullNode, count)
	table := map[uint64]shard.Chain{}
	for i := range node {
		table[uint64(i+1)] = shard.Chain{Genesis: core.ID(make([]byte, 32))}
	}
	for i := range node {
		n := &network{t: t, ctx: t.Context(), fixture: setup(t), now: 2000}
		l := &shard.Layout{Platform: [32]byte{1}, Shard: uint64(i + 1), Delay: 60, PairMessages: 8, Chains: table}
		// Compute all genesis IDs first, then bind the actual neighbor table.
		hub, err := neighbor.NewHub(struct{}{}, struct{}{})
		must(t, err)
		n.configure(l, nil, hub)
		g, _, err := n.protocols[0].Genesis(n.ctx)
		must(t, err)
		n.genesis = g.ID()
		raw, _, err := n.protocols[0].NeighborHeader(g)
		must(t, err)
		db, err := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "chain.db")})
		must(t, err)
		n.chainDB = &faultBackend{Backend: db}
		node[i] = &fullShard{network: n, layout: l, raw: raw}
	}
	for _, n := range node {
		table[n.layout.Shard] = shard.Chain{Genesis: n.genesis}
	}
	must(t, node.open())
	t.Cleanup(node.close)
	return node
}

func (node fullNode) open() error { return node.openGroup(false) }

func (node fullNode) openGroup(wrapped bool) error {
	t := node[0].t
	hub, err := neighbor.NewHub(struct{}{}, struct{}{})
	must(t, err)
	for _, n := range node {
		var peers []poa.NeighborShard
		for d := range shard.Directions {
			id, ok := shard.Neighbor(n.layout.Shard, d)
			if !ok || id > uint64(len(node)) {
				continue
			}
			other := node[id-1]
			members := other.set.Members
			if other.genesisSet != nil {
				members = other.genesisSet.set.Members
			}
			peers = append(peers, poa.NeighborShard{Layout: other.layout, Members: members, Genesis: other.raw, PlaceholderBlocks: true, FixedMembers: other.setupChain == nil})
		}
		v, err := poa.NewNeighborVerifier(poa.NeighborVerifierConfig{GenesisTime: 1000, SlotSeconds: 2, Shards: peers}, poa.NeighborVerifierDeps{Verifier: suite.Verifier{}})
		must(t, err)
		n.service, err = neighbor.NewService(neighbor.ServiceConfig{Layout: n.layout}, neighbor.ServiceDeps{Verifier: v, Backend: backend.NewMemory(), Hub: hub})
		must(t, err)
		must(t, n.service.Start(n.ctx))
		if n.setupChain != nil {
			n.setupChain(n.service, hub)
		} else {
			n.configure(n.layout, n.service, hub)
		}
		p := n.protocols[0]
		n.group = &testGroup{Hub: hub}
		var group chain.BranchGroup = n.group
		if wrapped {
			// A forwarding wrapper exposes only the public coordination contract.
			group = struct{ chain.BranchGroup }{group}
		}
		n.ledger, err = storage.NewKV(storage.KVConfig{FullBranchCheck: true}, storage.KVDeps{Backend: n.chainDB, Protocol: p, Group: group})
		must(t, err)
		idx, err := height.New(height.Config{}, height.Deps{Protocol: p, Ledger: n.ledger})
		must(t, err)
		deps := neighbor.ServerDeps{Protocol: p, Ledger: n.ledger, Heights: idx, Hub: hub}
		if wrapped {
			deps.Protocol = struct{ neighbor.ServingProtocol }{p}
			deps.Hub = struct{ shard.NeighborHub }{hub}
			// Keep the branch receipt reader but omit the optional ancestor index.
			deps.Ledger = struct {
				neighbor.Ledger
				querycap.BlockReceipts
			}{n.ledger, n.ledger}
		}
		n.server, err = neighbor.NewServer(neighbor.ServerConfig{Shard: n.layout.Shard}, deps)
		must(t, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	done := make(chan error, len(node))
	for _, n := range node {
		go func() { done <- n.ledger.Start(ctx) }()
	}
	for range node {
		if e := <-done; e != nil {
			cancel()
			err = errors.Join(err, e)
		}
	}
	if err != nil {
		return err
	}
	for _, n := range node {
		n.deps = BatchDeps{Protocol: n.protocols[0], Signer: n.keys[20], Clock: n.clock, Skew: time.Second}
		n.attach()
		if n.governed != nil {
			must(t, n.governed.Bind(n.ledger))
		}
		if n.layout.Start(n.layout.Shard) > 0 && n.journalDB == nil {
			continue
		}
		if n.journalDB == nil {
			n.create()
			continue
		}
		n.deps.DB, err = n.journalDB.Open(n.ctx)
		must(t, err)
		n.batch, err = RecoverBatch(n.ctx, n.deps, n.point.Anchor)
		must(t, err)
		n.Committee = n.batch.journal.committee
	}
	return nil
}
func (node fullNode) close() {
	ctx := context.Background()
	for _, n := range node {
		if n.deps.DB != nil {
			must(n.t, n.deps.DB.Close())
			n.deps.DB = nil
		}
		must(n.t, n.ledger.Stop(ctx))
		must(n.t, n.server.Close(ctx))
		must(n.t, n.service.Stop(ctx))
	}
}

func (n *fullShard) tip() core.ID {
	id, err := n.ledger.Head(n.ctx)
	must(n.t, err)
	return id
}
func (n *fullShard) block(id core.ID) core.Block {
	b, err := n.ledger.Block(n.ctx, id)
	must(n.t, err)
	return b
}
func (n *fullShard) confirm(id core.ID) {
	n.t.Helper()
	n.decide(id)
	must(n.t, n.batch.Publish(n.ctx))
	n.check(id, id, false)
}

func TestCrossProof(t *testing.T) {
	ctx := t.Context()
	// A second, fully verified view produces valid imports for the lagging node.
	remote := newFullNode(t, 3)
	local := newFullNode(t, 3)
	for _, node := range []fullNode{remote, local} {
		a := node[0]
		a.extend(a.genesis, 60, true)
		for _, b := range node[1:] {
			b.extend(b.genesis, 23, false)
			if node[0] == remote[0] {
				b.confirm(b.tip())
			}
		}
	}
	a, b, c := local[0], local[1], local[2]
	parent := a.block(a.tip())
	p := a.protocols[poa.Proposer(61, 0, Members)]
	normal := remote[0].build(parent.ID(), false)
	empty := remote[0].build(parent.ID(), true)
	blocks := []core.Block{normal, empty}
	wait := func() {
		t.Helper()
		if err := p.NextReady(ctx, parent); !errors.Is(err, shard.ErrUnavailable) {
			t.Fatalf("ready: %v", err)
		}
		_, err := p.Draft(ctx, parent, nil)
		if !errors.Is(err, core.ErrNoProposal) {
			t.Fatalf("draft: %v", err)
		}
		if _, err = p.Placeholder(ctx, parent); !errors.Is(err, core.ErrNoProposal) {
			t.Fatalf("empty: %v", err)
		}
		for _, block := range blocks {
			if err := a.importer.Import(ctx, block, nil); !errors.Is(err, chain.ErrDependency) {
				t.Fatalf("import: %v", err)
			}
			if err := p.ValidateSeal(ctx, a.ledger, parent, block); !errors.Is(err, chain.ErrDependency) {
				t.Fatalf("seal: %v", err)
			}
			if _, err := a.ledger.Block(ctx, block.ID()); !errors.Is(err, core.ErrNotFound) {
				t.Fatalf("stored: %v", err)
			}
		}
		a.check(parent.ID(), a.genesis, false)
	}
	wait()
	c.confirm(c.tip())
	wait()
	for _, block := range blocks {
		v, err := composed.Unwrap(block)
		must(t, err)
		v.Header.NeighborRefs[shard.Right][0] ^= 1
		wrong, err := composed.Wrap(v)
		must(t, err)
		release, err := a.group.BeginSeal(ctx, a.ledger.LedgerID(), parent.ID(), wrong)
		if release != nil {
			release()
		}
		if !errors.Is(err, core.ErrConflict) || errors.Is(err, chain.ErrDependency) {
			t.Fatalf("guard missed conflict behind missing proof: %v", err)
		}
		if err = a.importer.Import(ctx, wrong, nil); !errors.Is(err, core.ErrConflict) || errors.Is(err, chain.ErrDependency) {
			t.Fatalf("wrong ID behind missing left proof: %v", err)
		}
	}
	b.decide(b.tip())
	wait() // a journal decision without publication is not the ledger's F
	must(t, b.batch.Publish(ctx))
	must(t, p.NextReady(ctx, parent))
	// Even a warm input cache must not bypass local finality read failures.
	db := b.chainDB.db
	inj := &candidateDB{Database: db.Database, ns: "meta", key: "finalityCursor", fail: errors.Join(core.ErrNotFound, interrupted)}
	inj.enabled.Store(true)
	db.Database = inj
	_, err := p.Placeholder(ctx, parent)
	db.Database = inj.Database
	if !deliveryFailure(err) || !errors.Is(err, interrupted) || errors.Is(err, core.ErrNoProposal) {
		t.Fatalf("hidden local fault: %v", err)
	}

	for i, block := range blocks {
		if a.build(parent.ID(), i == 1).ID() != block.ID() {
			t.Fatal("draft changed after proof")
		}
		must(t, a.importer.Import(ctx, block, nil))
	}
	a.check(normal.ID(), a.genesis, false)
}

// Participate with the local journal after the slot guard. Supply authenticated
// peer votes explicitly so the test controls exactly when quorum is reached.
func (n *fullShard) precommits() Proof {
	t, ctx, id := n.t, n.ctx, n.tip()
	t.Helper()
	must(t, n.batch.Receive(ctx, n.vote(t, n.Proposer(0), Position{0, Proposal}, id)))
	v, err := n.batch.Sign(ctx, Position{0, Prevote})
	must(t, err)
	if v.Value != id {
		t.Fatal("missing local prevote")
	}
	must(t, n.batch.Accept(ctx, n.proof(t, Position{0, Prevote}, id)))
	v, err = n.batch.Sign(ctx, Position{0, Precommit})
	must(t, err)
	if v.Value != id {
		t.Fatal("missing local precommit")
	}
	votes := n.proof(t, Position{0, Precommit}, id)
	votes[0] = v
	return votes
}

func (n *fullShard) catchUp(h uint64) {
	n.t.Helper()
	n.create()
	if n.point.H != h {
		n.t.Fatalf("skipped checkpoint %d, got %d", h, n.point.H)
	}
	top, err := n.ledger.LedgerHeight(n.ctx, n.tip())
	must(n.t, err)
	id := n.extend(n.tip(), int(h-top), true)
	must(n.t, n.batch.Accept(n.ctx, n.precommits()))
	must(n.t, n.batch.Publish(n.ctx))
	n.check(id, id, false)
}

func TestCrossRestart(t *testing.T) {
	t.Run("direct", func(t *testing.T) { testCrossRestart(t, false) })
	t.Run("wrapped", func(t *testing.T) { testCrossRestart(t, true) })
}

func testCrossRestart(t *testing.T, wrapped bool) {
	ctx := t.Context()
	node := newFullNode(t, 2)
	a, b := node[0], node[1]
	for _, h := range []uint64{23, 47, 71, 95} {
		for _, n := range node {
			n.now = 1000 + 2*int64(h+1) + 1
			if h != 23 {
				n.create()
			}
			n.extend(n.tip(), int(h-n.point.F), false)
			must(t, n.batch.Accept(ctx, n.precommits()))
			must(t, n.batch.Publish(ctx))
			n.check(n.tip(), n.tip(), false)
		}
	}
	oldA, oldB := a.tip(), b.tip()
	node.close()
	for _, n := range node {
		n.now += 84 * 2
	}
	must(t, node.openGroup(wrapped))
	a.check(oldA, oldA, false)
	b.check(oldB, oldB, false)
	a.create()
	h119 := a.extend(oldA, 24, true)
	votes := a.precommits()
	for _, v := range votes[1 : Quorum-1] {
		must(t, a.batch.Receive(ctx, v))
	}
	if len(a.batch.Proof(Position{0, Precommit}, h119)) != 0 {
		t.Fatal("14 votes produced a certificate")
	}
	if got := len(a.batch.Votes(Position{0, Precommit})); got != 14 {
		t.Fatalf("have %d votes", got)
	}
	reject(t, a.batch.Publish(ctx))
	a.check(h119, oldA, false)
	b.catchUp(119)
	b.catchUp(143)
	b.extend(b.tip(), 12, true)
	// At 156, A96 has executed but is not covered by A95. Even 84 slots
	// after A96, no timeout or empty block can replace the missing proof.
	before := b.tip()
	if _, err := b.protocols[0].Placeholder(ctx, b.block(before)); !errors.Is(err, core.ErrNoProposal) {
		t.Fatalf("expired dependency bypassed: %v", err)
	}
	must(t, a.batch.Receive(ctx, votes[Quorum-1]))
	must(t, a.batch.Publish(ctx))
	a.check(h119, h119, false)
	must(t, b.protocols[0].NextReady(ctx, b.block(before)))
	// The finalized empty A119 is usable even without a successor.
	if id, err := b.service.Reference(ctx, 1, 119); err != nil || id != h119 {
		t.Fatalf("final empty tip: %x %v", id, err)
	}
	a.catchUp(143)
	for _, n := range node {
		n.catchUp(167)
	}
	for i, n := range node {
		other := node[1-i]
		for h := uint64(96); h <= 167; h++ {
			id, err := n.ledger.AncestorAt(ctx, n.tip(), h)
			must(t, err)
			block := n.block(id)
			env, err := composed.Unwrap(block)
			must(t, err)
			refs, err := n.protocols[0].BranchReferences(block)
			must(t, err)
			want, err := other.ledger.AncestorAt(ctx, other.tip(), h-60)
			must(t, err)
			if !composed.IsPlaceholder(env) || len(refs) != 1 || refs[0] != (chain.BranchReference{Shard: other.layout.Shard, Height: h - 60, ID: want}) {
				t.Fatalf("bad catch-up at %d", h)
			}
		}
	}
	node.close()
	must(t, node.openGroup(wrapped))
	for _, n := range node {
		f, _, err := n.ledger.Finality(ctx)
		must(t, err)
		if f.To.Height != 167 || f.To.ID != n.tip() {
			t.Fatal("lost installed checkpoint")
		}
	}
}

func TestCrossLatency(t *testing.T) {
	ctx := t.Context()
	source := newFullNode(t, 2)[0]
	observer := newFullNode(t, 2)
	replica, dest := observer[0], observer[1]
	paced := os.Getenv("BATCHBFT_REAL_SLOTS") == "1"
	start := time.Now()
	advance := func(second int64) {
		if paced {
			time.Sleep(time.Until(start.Add(time.Duration(second-1002) * time.Second)))
		}
		source.now = second
		replica.now = second
		dest.now = second
	}
	var first core.ID
	for h := int64(1); h <= 23; h++ {
		advance(1000 + 2*h)
		block := source.build(source.tip(), false)
		if h == 1 {
			first = block.ID()
		}
		must(t, source.importer.Import(ctx, block, nil))
		must(t, replica.importer.Import(ctx, block, nil))
	}
	ref := chain.BranchReference{Shard: 1, Height: 1, ID: first}
	if err := dest.group.CheckReference(ctx, ref); !errors.Is(err, chain.ErrDependency) {
		t.Fatalf("execution substituted for F: %v", err)
	}
	advance(1000 + 2*24 + 1)
	votes := source.precommits()
	must(t, source.batch.Accept(ctx, votes))
	must(t, source.batch.Publish(ctx))
	source.check(source.tip(), source.tip(), false)
	confirmed := time.Since(start)
	if err := dest.group.CheckReference(ctx, ref); !errors.Is(err, chain.ErrDependency) {
		t.Fatalf("undelivered proof: %v", err)
	}
	must(t, replica.batch.Accept(ctx, votes))
	must(t, replica.batch.Publish(ctx))
	must(t, dest.group.CheckReference(ctx, ref))
	must(t, dest.service.VerifyReference(ctx, 1, 1, first, replica.genesis))
	_, err := dest.service.List(ctx, 1, first)
	must(t, err)
	verified := time.Since(start)
	t.Logf("paced=%t slot 1 start -> H23 published -> peer exact ID and list verified, slot guard %ds, wall confirmed=%v (%.6f slots) verified=%v (%.6f slots) delta=%v", paced, source.now-1002, confirmed, confirmed.Seconds()/2, verified, verified.Seconds()/2, verified-confirmed)
}

func TestCrossRestartWithoutCoverage(t *testing.T) {
	node := newFullNode(t, 2)
	lagging := newFullNode(t, 2)
	a, b := node[0], node[1]
	for _, peer := range []*fullShard{b, lagging[1]} {
		peer.extend(peer.genesis, 23, false)
	}
	if lagging[1].tip() != b.tip() {
		t.Fatal("different executed heads")
	}
	b.confirm(b.tip())
	saved := a.extend(a.genesis, 61, true)
	node.close()
	lagging.close()
	// Same E23 and history, but the independent replica is still at F0.
	current := b.chainDB
	b.chainDB = lagging[1].chainDB
	err := node.openGroup(true)
	if !errors.Is(err, chain.ErrDependency) || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("restored without coverage or stalled: %v", err)
	}
	for _, n := range node {
		if _, err := n.ledger.Head(t.Context()); !errors.Is(err, core.ErrClosed) {
			t.Fatalf("published incomplete view: %v", err)
		}
	}
	node.close()
	b.chainDB = current
	must(t, node.openGroup(true))
	a.check(saved, a.genesis, false)
}
