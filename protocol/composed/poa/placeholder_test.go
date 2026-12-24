package poa

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	cmodel "github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
)

// Deterministic placeholder blocks (2026-12-16-architecture.md §2, §4 故障恢复):
// a missed slot is filled by an unsigned block every node derives alike;
// it rejects user transactions, still consumes forced neighbor inputs,
// waits for missing data, yields to a normal block of its slot unless
// finalized, and keeps a shard whose members are all down processing its
// neighbors' transfers on non-member full nodes.

// placeholderCluster is a single shard of n members with placeholder blocks enabled.
func placeholderCluster(t *testing.T, n int) *cluster {
	c := newClusterSpec(t, n, 0)
	c.placeholderBlocks = true
	c.boot()
	t.Cleanup(c.close)
	return c
}

// placeholderAt builds, executes and finalizes the placeholder child of parent on n.
func (c *cluster) placeholderAt(n *clusterNode, parent core.ID) composed.Envelope {
	c.t.Helper()
	pb, e := n.store.Block(c.ctx, parent)
	if e != nil {
		c.t.Fatal(e)
	}
	d, e := n.p.Placeholder(c.ctx, pb)
	if e != nil {
		c.t.Fatal(e)
	}
	snap, e := n.store.Snapshot(c.ctx, parent)
	if e != nil {
		c.t.Fatal(e)
	}
	r, e := n.exec.Execute(c.ctx, snap, d)
	snap.Close()
	if e != nil {
		c.t.Fatal(e)
	}
	b, e := n.p.Finalize(c.ctx, d, r)
	if e != nil {
		c.t.Fatal(e)
	}
	v, _ := composed.Unwrap(b)
	return v
}

// canonical lists n's canonical chain from height 1 to its head.
func (c *cluster) canonical(n *clusterNode) []composed.Envelope {
	var out []composed.Envelope
	for v := c.head(n); v.Header.Height > 0; v = c.block(n, core.ID(string(v.Header.Parent))) {
		out = append(out, v)
	}
	slices.Reverse(out)
	return out
}

func TestPlaceholderBlockRules(t *testing.T) {
	c := placeholderCluster(t, 4)
	c.steps(3)
	n := c.nodes[0]
	head := c.head(n)
	c.now += clusterSlot // slot 4 is due …
	e := c.placeholderAt(n, head.ID())
	pb, _ := n.store.Block(c.ctx, head.ID())
	pe, _ := composed.Unwrap(pb)
	b, _ := composed.Wrap(e)
	if !composed.IsPlaceholder(e) || len(e.Header.Producer) != 0 || len(e.Proof) != 0 || len(e.Header.Timeout) != 0 {
		t.Fatalf("placeholder block shape: %+v", e.Header)
	}
	// … but not yet missed: before half a slot passed, it is not admitted.
	if err := c.deliver(n, b); err == nil || !bytes.Contains([]byte(err.Error()), []byte("before its slot")) {
		t.Fatalf("premature placeholder block: %v", err)
	}
	c.now += clusterSlot / 2
	// User transactions, a seal or a finality certificate are rejected.
	withTx := cloneEnv(e)
	withTx.Transactions = [][]byte{[]byte("tx")}
	if err := n.rule.ValidateCandidate(c.ctx, n.store, pe, withTx); err == nil {
		t.Fatal("placeholder block with a user transaction accepted")
	}
	sealed := cloneEnv(e)
	sealed.Proof = []byte("seal")
	if err := n.rule.Validate(c.ctx, n.store, pe, sealed, true); err == nil {
		t.Fatal("sealed placeholder block accepted")
	}
	certified := cloneEnv(e)
	f, _ := HeaderFinality(certified)
	f.Certificate = &Certificate{Vote: Vote{Source: f.Justified, Target: checkpointOf(pe)}}
	certified.Header.Finality, _ = wirecodec.Marshal(f)
	if err := n.choice.ValidateFinality(c.ctx, pe, certified); err == nil {
		t.Fatal("placeholder block with a certificate accepted")
	}
	// A rule without placeholder blocks rejects them; with them, timeout fill
	// blocks are rejected.
	members, _ := NewMembers(MembersConfig{Members: c.members})
	plain, _ := New(Config{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, Clock: c.clock}, Deps{Members: members, Verifier: &suite.Verifier{}})
	if err := plain.ValidateCandidate(c.ctx, n.store, pe, e); err == nil {
		t.Fatal("placeholder block accepted without the rule enabling it")
	}
	fill := cloneEnv(e)
	fill.Header.Timeout = []byte("tc")
	if _, _, err := n.rule.Expected(c.ctx, pe, fill.Header); err == nil {
		t.Fatal("timeout fill block accepted under placeholder blocks")
	}
	if err := c.deliver(n, b); err != nil {
		t.Fatalf("placeholder block rejected: %v", err)
	}
	// Every node derives the same block.
	for _, m := range c.nodes[1:] {
		if got := c.placeholderAt(m, head.ID()); got.ID() != e.ID() {
			t.Fatalf("node %d derives %x, node 0 %x", m.index, got.ID(), e.ID())
		}
	}
	// At equal justification, view and height, more signed blocks win: the
	// normal block of the slot beats its placeholder block.
	se, _ := n.choice.Score(c.ctx, nil, e, encodeScore(0, 0, 3, 3))
	normal := cloneEnv(e)
	normal.Header.Producer = []byte("m03")
	sn, _ := n.choice.Score(c.ctx, nil, normal, encodeScore(0, 0, 3, 3))
	if ok, _ := n.choice.Prefer(c.ctx, nil, e, normal, se, sn); !ok {
		t.Fatal("placeholder block preferred over a normal block of its slot")
	}
	if ok, _ := n.choice.Prefer(c.ctx, nil, normal, e, sn, se); ok {
		t.Fatal("normal block replaced by a placeholder block")
	}
}

// An offline member's slots are filled by placeholder blocks: no slot is skipped,
// no timeout vote is signed and finality keeps advancing.
func TestPlaceholderBlocksFillOfflineMember(t *testing.T) {
	c := placeholderCluster(t, 4)
	c.steps(4)
	c.crash(c.nodes[1])
	c.steps(16)
	if c.timeouts() {
		t.Fatal("timeout votes under placeholder blocks")
	}
	n := c.nodes[0]
	chain := c.canonical(n)
	if len(chain) != 20 {
		t.Fatalf("height %d after 20 slots", len(chain))
	}
	empties := 0
	for _, v := range chain {
		if len(v.Header.Timeout) != 0 || v.Header.View != 0 {
			t.Fatalf("view change at %d", v.Header.Height)
		}
		missed := v.Header.Height > 4 && Proposer(v.Header.Height, 0, 4) == 1
		if composed.IsPlaceholder(v) != missed {
			t.Fatalf("height %d: placeholder=%v, offline member's slot=%v", v.Header.Height, composed.IsPlaceholder(v), missed)
		}
		if missed {
			empties++
		}
	}
	if _, _, minFinal, _ := c.progress(); empties < 3 || minFinal < 14 {
		t.Fatalf("empties %d, finalized %d", empties, minFinal)
	}
}

// A member partitioned alone signs its slot while the others fill it with
// a placeholder block that becomes finalized; after the partition heals the
// late normal block never replaces the finalized placeholder block.
func TestFinalizedPlaceholderBlockNotReplaced(t *testing.T) {
	c := placeholderCluster(t, 4)
	c.steps(4)
	p := c.nodes[Proposer(6, 0, 4)]
	p.group = 1
	c.steps(8)
	h6 := c.ancestorAt(c.nodes[(p.index+1)%4], 6)
	if v := c.block(c.nodes[(p.index+1)%4], h6); !composed.IsPlaceholder(v) {
		t.Fatal("majority did not fill the isolated member's slot")
	}
	late := c.ancestorAt(p, 6)
	if v := c.block(p, late); composed.IsPlaceholder(v) {
		t.Fatal("isolated member did not sign its slot")
	}
	if f, _ := HeaderFinality(c.head(p)); f.Finalized.Height >= 6 { // alone it finalizes nothing new
		t.Fatalf("isolated member finalized %d", f.Finalized.Height)
	}
	for _, m := range c.nodes {
		if m != p {
			if f, _ := HeaderFinality(c.head(m)); f.Finalized.Height < 6 {
				t.Fatalf("majority finalized only %d", f.Finalized.Height)
			}
		}
	}
	p.group = 0
	// The late block reaches every majority node: stored or refused, it
	// never becomes canonical.
	lb, _ := p.store.Block(c.ctx, late)
	for _, m := range c.nodes {
		if m != p {
			_ = c.deliver(m, lb)
		}
	}
	c.steps(4)
	for _, m := range c.nodes {
		if got := c.ancestorAt(m, 6); got != h6 {
			t.Fatalf("node %d replaced the finalized placeholder block 6", m.index)
		}
	}
	if len(c.heads()) != 1 {
		t.Fatalf("heads diverge: %v", c.heads())
	}
}

// treeNet is a set of sharded account chains of 4 members each, with placeholder
// blocks, neighbor sync over HTTP and optional non-member full nodes.
type treeNet struct {
	t        *testing.T
	ctx      context.Context
	k        uint64
	ids      []uint64
	platform [32]byte
	layouts  map[uint64]*shardcap.Layout
	shards   map[uint64]*cluster
	syncs    map[uint64]*neighbor.Sync
	vs       map[uint64]*NeighborVerifier
	user     *user
	nonces   map[uint64]uint64
}

// newTreeNet starts shards ids of a binary tree (others inactive) with K=k;
// the user holds balance on every shard; each shard gets observers
// non-member full nodes.
func newTreeNet(t *testing.T, ids []uint64, k, balance uint64, observers int) *treeNet {
	return newTreeNetWith(t, treeSpec{ids: ids, k: k, balance: balance, observers: observers})
}

// treeSpec configures a treeNet. With election every shard's members
// follow its state (Governed) and the model runs term elections; funded
// accounts get balance on every shard besides the user.
type treeSpec struct {
	ids        []uint64
	k, balance uint64
	observers  int
	election   *system.ElectionConfig
	funded     []assetcap.Allocation
}

func newTreeNetWith(t *testing.T, spec treeSpec) *treeNet {
	ids, k, balance, observers := spec.ids, spec.k, spec.balance, spec.observers
	ctx := context.Background()
	n := &treeNet{t: t, ctx: ctx, k: k, ids: ids, platform: sha256.Sum256([]byte("placeholder block platform")), layouts: map[uint64]*shardcap.Layout{},
		shards: map[uint64]*cluster{}, syncs: map[uint64]*neighbor.Sync{}, vs: map[uint64]*NeighborVerifier{}, user: xsUser(0, 'e'), nonces: map[uint64]uint64{}}
	top := slices.Max(ids)
	activation := make([]uint64, top)
	for i := range activation {
		if !slices.Contains(ids, uint64(i+1)) {
			activation[i] = 1 << 40 // not a shard of this test
		}
	}
	genesis := map[uint64]core.ID{}
	raws := map[uint64][]byte{}
	for _, id := range ids {
		placeholder := make([]core.ID, top)
		for i := range placeholder {
			placeholder[i] = core.ID(bytes.Repeat([]byte{0xff}, 32))
		}
		l := &shardcap.Layout{Platform: n.platform, Shard: id, Delay: k, PairMessages: 8, Chains: shardcap.Table(activation, placeholder)}
		c := newClusterSpec(t, 4, byte(id))
		c.placeholderBlocks = true
		c.governed = spec.election != nil
		c.network = account.ShardNetwork(n.platform[:], id)
		alloc := append([]assetcap.Allocation{{Address: n.user.addr, Amount: assetcap.Units(balance)}}, spec.funded...)
		self := id
		c.model = func() (cmodel.Engine, error) {
			return account.New(account.Config{Network: c.network, Signatures: suite.Verifier{}, Allocations: alloc,
				Shard: &account.ShardConfig{Platform: n.platform[:], ID: self, Election: spec.election}})
		}
		c.layout = l
		engine, e := c.model()
		if e != nil {
			t.Fatal(e)
		}
		members := c.provider()
		rule, _ := New(Config{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, PlaceholderBlocks: true}, Deps{Members: members, Verifier: &suite.Verifier{}})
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
		if raws[id], e = composed.EncodeNeighbor(gv); e != nil {
			t.Fatal(e)
		}
		genesis[id], n.layouts[id], n.shards[id] = g.ID(), l, c
	}
	for _, l := range n.layouts {
		for id, g := range genesis {
			c := l.Chains[id]
			c.Genesis = g
			l.Chains[id] = c
		}
	}
	for _, id := range ids {
		var verify []NeighborShard
		serve := map[uint64]neighbor.Serving{}
		cfg, e := neighbor.ConfigFor(n.layouts[id])
		if e != nil {
			t.Fatal(e)
		}
		cfg.Neighbors = slices.DeleteFunc(cfg.Neighbors, func(p neighbor.Peer) bool { return !slices.Contains(ids, p.Shard) })
		for _, p := range cfg.Neighbors {
			verify = append(verify, NeighborShard{Layout: n.layouts[p.Shard], Members: n.shards[p.Shard].members, Genesis: raws[p.Shard], PlaceholderBlocks: true})
			serve[p.Shard] = clusterServing{n.shards[p.Shard]}
		}
		v, e := NewNeighborVerifier(NeighborVerifierConfig{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, Shards: verify}, NeighborVerifierDeps{Verifier: &suite.Verifier{}})
		if e != nil {
			t.Fatal(e)
		}
		n.vs[id] = v
		srv := httptest.NewServer(neighbor.Handler(neighbor.Static(serve), 2))
		t.Cleanup(srv.Close)
		db, e := testbackend.Bolt(t, filepath.Join(t.TempDir(), "neighbor.db")).Open(ctx)
		if e != nil {
			t.Fatal(e)
		}
		t.Cleanup(func() { db.Close() })
		store, e := neighbor.NewStore(ctx, db)
		if e != nil {
			t.Fatal(e)
		}
		client, e := neighbor.NewClient(srv.URL, nil)
		if e != nil {
			t.Fatal(e)
		}
		cfg.Trust.Nodes = []neighbor.Provider{client}
		if n.syncs[id], e = neighbor.New(ctx, cfg, v, store, client); e != nil {
			t.Fatal(e)
		}
		n.shards[id].refs = n.syncs[id]
	}
	for _, id := range ids {
		c := n.shards[id]
		c.boot()
		for range observers {
			c.observe()
		}
		t.Cleanup(c.close)
	}
	return n
}

// step advances every shard one slot, each first prefetching its neighbors.
func (n *treeNet) step() {
	for _, id := range n.ids {
		if e := n.syncs[id].Prefetch(n.ctx); e != nil && !errors.Is(e, shardcap.ErrUnavailable) {
			n.t.Fatal(e)
		}
	}
	for _, id := range n.ids {
		c := n.shards[id]
		c.now += clusterSlot
		c.settle()
		c.check()
		for _, x := range c.nodes {
			if x.online {
				c.prune(x)
				break
			}
		}
	}
}

func (n *treeNet) steps(k int) {
	for range k {
		n.step()
	}
}

// send pools a transfer of amount from the user on src to the same address
// on dst.
func (n *treeNet) send(src, dst, amount uint64) core.Transaction {
	n.t.Helper()
	n.nonces[src]++
	c := n.shards[src]
	raw := account.Transaction{Shard: account.ShardID(src), Nonce: n.nonces[src], MaxFee: assetcap.Units(1), Call: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: dst, To: n.user.addr, Amount: assetcap.Units(amount)})}
	var node *clusterNode
	for _, x := range c.nodes {
		if x.online {
			node = x
			break
		}
	}
	chain := node.p.ExecutionModel().(*account.Engine).Chain()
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
	c.pool = append(c.pool, tx)
	return tx
}

// node is the first online node of shard id.
func (n *treeNet) node(id uint64) *clusterNode {
	for _, x := range n.shards[id].nodes {
		if x.online {
			return x
		}
	}
	n.t.Fatalf("shard %d offline", id)
	return nil
}

// balance is the user's balance on shard id at block b.
func (n *treeNet) balance(id uint64, b core.ID) uint64 {
	n.t.Helper()
	return n.balanceAt(n.node(id), b)
}

// balanceAt is the user's balance at block b of node x.
func (n *treeNet) balanceAt(x *clusterNode, b core.ID) uint64 {
	n.t.Helper()
	snap, e := x.store.Snapshot(n.ctx, b)
	if e != nil {
		n.t.Fatal(e)
	}
	defer snap.Close()
	a, e := account.ReadAccount(n.ctx, snap, n.user.addr)
	if e != nil {
		n.t.Fatal(e)
	}
	return u64(a.Balance)
}

// inflow is shard id's cumulative inbound credit at block b.
func (n *treeNet) inflow(id uint64, b core.ID) uint64 {
	n.t.Helper()
	x := n.node(id)
	snap, e := x.store.Snapshot(n.ctx, b)
	if e != nil {
		n.t.Fatal(e)
	}
	defer snap.Close()
	f, e := account.ReadSupply(n.ctx, snap)
	if e != nil {
		n.t.Fatal(e)
	}
	return u64(f.In)
}

// credits maps each canonical height of shard id whose balance rose to the
// amount credited there and whether that block is placeholder.
type credit struct {
	amount      uint64
	placeholder bool
}

func (n *treeNet) credits(id uint64) map[uint64]credit {
	c, x := n.shards[id], n.node(id)
	out := map[uint64]credit{}
	prev := n.balance(id, c.genesis)
	for _, v := range c.canonical(x) {
		b := n.balance(id, v.ID())
		if b > prev {
			out[v.Header.Height] = credit{b - prev, composed.IsPlaceholder(v)}
		}
		prev = b
	}
	return out
}

func (n *treeNet) height(id uint64) uint64 {
	return n.shards[id].head(n.node(id)).Header.Height
}

// includedAt is the canonical height of shard id carrying tx, 0 if none.
func (n *treeNet) includedAt(id uint64, tx core.Transaction) uint64 {
	c, x := n.shards[id], n.node(id)
	for _, v := range c.canonical(x) {
		b, _ := composed.Wrap(v)
		txs, _ := x.p.Transactions(b)
		if slices.ContainsFunc(txs, func(t core.Transaction) bool { return t.ID() == tx.ID() }) {
			return v.Header.Height
		}
	}
	return 0
}

// A shard-2 member is down: the transfer from shard 1 whose credit slot is
// the member's lands in shard 2's placeholder block, exactly once and exactly K
// slots after its source block.
func TestPlaceholderBlockCreditsForcedInput(t *testing.T) {
	const k = 3
	n := newTreeNet(t, []uint64{1, 2}, k, 1_000, 0)
	n.steps(2)
	down := 1
	n.shards[2].crash(n.shards[2].nodes[down])
	var txs []core.Transaction
	for slot := 3; slot <= 14; slot++ {
		txs = append(txs, n.send(1, 2, uint64(slot)))
		n.step()
	}
	n.steps(k + 1)
	got := n.credits(2)
	var inPlaceholder int
	for _, tx := range txs {
		src := n.includedAt(1, tx)
		if src == 0 {
			t.Fatalf("transfer %x not included", tx.ID())
		}
		cr, ok := got[src+k]
		if !ok {
			t.Fatalf("transfer from shard 1@%d not credited at 2@%d: %v", src, src+k, got)
		}
		if cr.placeholder != (Proposer(src+k, 0, 4) == down) {
			t.Fatalf("credit at 2@%d: placeholder=%v", src+k, cr.placeholder)
		}
		if cr.placeholder {
			inPlaceholder++
		}
	}
	var sum uint64
	for _, cr := range got {
		sum += cr.amount
	}
	if want := uint64((3 + 14) * 12 / 2); sum != want || n.inflow(2, n.shards[2].head(n.node(2)).ID()) != want {
		t.Fatalf("credited %d, want %d", sum, want)
	}
	if inPlaceholder == 0 {
		t.Fatal("no credit landed in a placeholder block")
	}
	// Shard 1 verifies shard 2's unsigned placeholder headers: no seal, exact
	// position, empty out lists; they add no signed weight.
	v := n.vs[1]
	head, _ := v.Genesis(2)
	var forged composed.Envelope
	var forgedParent shardcap.NeighborHeader
	for _, b := range n.shards[2].canonical(n.node(2)) {
		raw, _ := composed.EncodeNeighbor(b)
		next, e := v.Verify(n.ctx, 2, raw, head)
		if e != nil {
			t.Fatalf("verify 2@%d: %v", b.Header.Height, e)
		}
		want := head.Score.Signed
		if !composed.IsPlaceholder(b) {
			want++
		}
		if next.Placeholder != composed.IsPlaceholder(b) || next.Score.Signed != want {
			t.Fatalf("2@%d: placeholder=%v signed=%d", b.Header.Height, next.Placeholder, next.Score.Signed)
		}
		if next.Placeholder && forged.Header.Height == 0 {
			forged, forgedParent = b, head
		}
		head = next
	}
	bad := cloneEnv(forged)
	bad.Header.NeighborRefs[shardcap.Parent] = [32]byte{}
	raw, _ := composed.EncodeNeighbor(bad)
	if _, e := v.Verify(n.ctx, 2, raw, forgedParent); e == nil {
		t.Fatal("placeholder neighbor header committing messages accepted")
	}
	bad = cloneEnv(forged)
	bad.Proof = []byte("seal")
	raw, _ = composed.EncodeNeighbor(bad)
	if _, e := v.Verify(n.ctx, 2, raw, forgedParent); e == nil {
		t.Fatal("sealed placeholder neighbor header accepted")
	}
}

// Shard 2 splits 2/2 while a transfer from shard 1 is credited: one side
// signs the credit slot, the other fills it with a placeholder block that also
// credits. After the partition heals every node follows the branch with
// more signed blocks, replaying the credit exactly once.
func TestLateNormalBlockReplacesPlaceholderOnce(t *testing.T) {
	const k = 8 // the reorg settles before shard 1 references it (linked rollback is S5)
	n := newTreeNet(t, []uint64{1, 2}, k, 1_000, 0)
	n.steps(3)
	tx := n.send(1, 2, 50)
	n.step() // shard 1@4 carries it; shard 2 credits at 4+K
	src := n.includedAt(1, tx)
	if src != 4 {
		t.Fatalf("transfer included at %d", src)
	}
	n.steps(k - 1)
	c := n.shards[2]
	// The credit slot's member and the next one form the minority side
	// that signs; the other two fill both slots with placeholder blocks.
	a, b := Proposer(src+k, 0, 4), Proposer(src+k+1, 0, 4)
	c.nodes[a].group, c.nodes[b].group = 1, 1
	n.steps(3) // slots src+K (the credit) and the two after
	var minority, majority *clusterNode = c.nodes[a], nil
	for _, x := range c.nodes {
		if x.group == 0 {
			majority = x
		}
	}
	mid := c.ancestorAt(majority, src+k)
	if !composed.IsPlaceholder(c.block(majority, mid)) || composed.IsPlaceholder(c.block(minority, c.ancestorAt(minority, src+k))) {
		for _, x := range c.nodes {
			for _, v := range c.canonical(x) {
				t.Logf("node %d g%d h%d placeholder=%v producer=%s", x.index, x.group, v.Header.Height, composed.IsPlaceholder(v), v.Header.Producer)
			}
		}
		t.Fatalf("sides did not split into placeholder and normal credit blocks (a=%d b=%d)", a, b)
	}
	for _, x := range []*clusterNode{majority, minority} {
		id := c.ancestorAt(x, src+k)
		if got := n.balanceAt(x, id) - n.balanceAt(x, c.ancestorAt(x, src+k-1)); got != 50 {
			t.Fatalf("node %d credits %d at %d", x.index, got, src+k)
		}
	}
	for _, x := range c.nodes {
		x.group = 0
	}
	c.syncAll() // Reconnect before the next slot can tie the two signed counts.
	n.steps(4)
	if len(c.heads()) != 1 {
		t.Fatalf("heads diverge: %v", c.heads())
	}
	h := c.ancestorAt(majority, src+k)
	if composed.IsPlaceholder(c.block(majority, h)) {
		t.Fatal("placeholder block kept against the branch with more signed blocks")
	}
	head := c.head(majority).ID()
	if got := n.balance(2, head); got != 1_000+50 {
		t.Fatalf("balance after reorg %d, want %d", got, 1_050)
	}
	if in := n.inflow(2, head); in != 50 {
		t.Fatalf("inbound after reorg %d, want 50", in)
	}
}

// fullOutage stops every member of shard down; with observers its
// non-member full nodes keep producing placeholder blocks that credit the
// neighbors' transfers, the neighbors never stall, and the members resume
// signing after restarting from their own data.
func fullOutage(t *testing.T, ids []uint64, down uint64, senders []uint64) {
	const k = 3
	n := newTreeNet(t, ids, k, 1_000, 1)
	n.steps(4)
	c := n.shards[down]
	members := c.nodes[:len(c.members)]
	for _, x := range members {
		c.crash(x)
	}
	start := n.height(down)
	var sent uint64
	for slot := 0; slot < 12; slot++ {
		for _, s := range senders {
			n.send(s, down, 10)
			sent += 10
		}
		n.step()
	}
	n.steps(k + 1)
	now := uint64((c.now - clusterGenesis) / clusterSlot)
	for _, id := range ids {
		want := now
		if id == down {
			want = now - 1 // the slot in progress is not missed yet
		}
		if got := n.height(id); got != want {
			t.Fatalf("shard %d at %d during the outage of shard %d, slot %d", id, got, down, now)
		}
	}
	for _, v := range c.canonical(n.node(down))[start:] {
		if !composed.IsPlaceholder(v) {
			t.Fatalf("shard %d@%d signed during a full outage", down, v.Header.Height)
		}
	}
	head := c.head(n.node(down)).ID()
	if got := n.inflow(down, head); got != sent {
		t.Fatalf("shard %d credited %d during the outage, want %d", down, got, sent)
	}
	// The members return on their own data, catch up from the observer
	// and sign again; finality resumes.
	for _, x := range members {
		c.start(x)
	}
	n.steps(12)
	var signed int
	for _, v := range c.canonical(members[0])[now:] {
		if !composed.IsPlaceholder(v) {
			signed++
		}
	}
	f, _ := c.checkpoint(members[0])
	if signed < 8 || f.Finalized.Height <= now {
		t.Fatalf("shard %d after recovery: %d signed blocks, finalized %d (outage ended at %d)", down, signed, f.Finalized.Height, now)
	}
	if got := n.inflow(down, c.head(members[0]).ID()); got != sent {
		t.Fatalf("shard %d credited %d after recovery, want %d", down, got, sent)
	}
	if len(c.heads()) != 1 {
		t.Fatalf("shard %d heads diverge: %v", down, c.heads())
	}
}

func TestLeafFullOutageKeepsCrediting(t *testing.T) {
	fullOutage(t, []uint64{1, 2}, 2, []uint64{1})
}

func TestMiddleFullOutageKeepsCrediting(t *testing.T) {
	fullOutage(t, []uint64{1, 2, 4}, 2, []uint64{1, 4})
}

// Without any node of the middle shard online nobody can derive its
// blocks: the parent and the child wait at the first slot whose reference
// is missing instead of taking it for an empty list, and catch up once the
// members return.
func TestMiddleOutageWithoutNodesWaits(t *testing.T) {
	const k = 3
	n := newTreeNet(t, []uint64{1, 2, 4}, k, 1_000, 0)
	n.steps(4)
	c := n.shards[2]
	last := n.height(2)
	for _, x := range c.nodes {
		c.crash(x)
	}
	tx := n.send(4, 2, 10)
	n.steps(3)
	stuck := map[uint64]uint64{1: n.height(1), 4: n.height(4)}
	n.steps(7)
	now := uint64((c.now - clusterGenesis) / clusterSlot)
	for id, h := range stuck {
		// The neighbors wait at the first slot referencing a block of
		// shard 2 they never fetched: at most last+K.
		if got := n.height(id); got != h || h > last+k || h+1 < last+k || h >= now {
			t.Fatalf("shard %d at %d (was %d), last shard-2 block %d, slot %d", id, got, h, last, now)
		}
	}
	for _, x := range c.nodes {
		c.start(x)
	}
	n.steps(8)
	now = uint64((c.now - clusterGenesis) / clusterSlot)
	for _, id := range n.ids {
		if got := n.height(id); got != now {
			t.Fatalf("shard %d at %d after recovery, slot %d", id, got, now)
		}
	}
	src := n.includedAt(4, tx)
	if src == 0 {
		t.Fatal("transfer not included")
	}
	if cr := n.credits(2); len(cr) != 1 || cr[src+k].amount != 10 {
		t.Fatalf("credits %v, want 10 at %d", cr, src+k)
	}
}

func TestStartupRejectsOtherwiseValidNormalBlock(t *testing.T) {
	c := placeholderCluster(t, 4)
	c.steps(2)
	n := c.nodes[0]
	blocks := c.canonical(n)
	parent, b := blocks[0], blocks[1]
	if composed.IsPlaceholder(b) {
		t.Fatal("expected signed fixture")
	}
	if err := n.rule.Validate(c.ctx, n.store, parent, b, true); err != nil {
		t.Fatal(err)
	}
	cfg := n.rule.cfg
	cfg.Startup = b.Header.Height
	rule, err := New(cfg, n.rule.deps)
	if err != nil {
		t.Fatal(err)
	}
	if rule.ID() == n.rule.ID() {
		t.Fatal("startup not bound")
	}
	if rule.ValidateCandidate(c.ctx, n.store, parent, b) == nil || rule.Validate(c.ctx, n.store, parent, b, true) == nil {
		t.Fatal("signed startup block accepted")
	}
}
