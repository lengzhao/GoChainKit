package poa

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/cap/message"
	cmodel "github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	custody "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
)

// The cluster is a deterministic, slot-stepped simulation of an n-member PoA
// shard with finality voting. Every node runs the real protocol, storage
// (bolt), executor, sealer and voter; only the transport is simulated so that
// partitions, crashes, duplicate delivery and equivocation are reproducible.

const (
	clusterGenesis = int64(1_000_000_000)
	clusterSlot    = int64(2)
)

type nopRouter struct{}

func (nopRouter) Register(string, message.Handler) (message.Registration, error) {
	return nopRegistration{}, nil
}
func (nopRouter) Request(context.Context, string, string, []byte) ([]byte, error) {
	return nil, nil
}
func (nopRouter) Broadcast(context.Context, string, []byte) (message.BroadcastResult, error) {
	return message.BroadcastResult{}, nil
}

type nopRegistration struct{}

func (nopRegistration) Close() error { return nil }

type clusterNode struct {
	linked chaincap.BranchGroup
	index  int
	dir    string
	p      *composed.Protocol
	choice *Choice
	rule   *Rules
	store  *storage.KVStore
	exec   *composed.Executor
	sealer *Sealer
	voter  *Voter
	signer signcap.Signer
	online bool
	group  int
	// observer marks a non-member full node: it never signs or votes but
	// builds placeholder blocks when the rule enables them.
	observer bool
	// id and priv override an observer's producer identity and key, for a
	// node a member change may name later.
	id          []byte
	priv        ed25519.PrivateKey
	placeholder *PlaceholderWorker
	// finalized is the last finalized checkpoint observed, to check monotonicity.
	finalized Checkpoint
}

type cluster struct {
	linked  chaincap.BranchGroup
	t       *testing.T
	ctx     context.Context
	now     int64
	keys    []ed25519.PrivateKey
	members []valcap.Member
	nodes   []*clusterNode
	// finalizedAt is the global record of every finalized height ever observed
	// by any node: a second ID at the same height is a safety violation.
	finalizedAt map[uint64]string
	// duplicate re-delivers every block and vote a second time.
	duplicate bool
	// network and model select the chain; defaults are an unsharded account
	// chain named "finality".
	network string
	model   func() (cmodel.Engine, error)
	// pool holds transactions gossiped to every member; leaders include
	// those that execute and drop permanently rejected ones.
	pool []core.Transaction
	// genesis is the genesis block ID shared by all members.
	genesis core.ID
	// layout and refs enable the neighbor-reference protocol.
	layout *shardcap.Layout
	refs   shardcap.ReferenceSource
	// placeholderBlocks enables deterministic placeholder blocks instead of timeout
	// certificates; every node then runs an PlaceholderWorker.
	placeholderBlocks bool
	// governed reads the member set from chain state (Governed) instead of
	// the static genesis set.
	governed bool
}

// clusterImporter imports through the simulated replication path.
type clusterImporter struct {
	c *cluster
	n *clusterNode
}

func (i clusterImporter) Protocol() core.ProtocolDescriptor { return i.n.p.Protocol() }
func (i clusterImporter) LedgerID() *core.LedgerIdentity    { return i.n.store.LedgerID() }
func (i clusterImporter) Import(_ context.Context, b core.Block, _ *core.ExecutionResult) error {
	return i.c.deliver(i.n, b)
}

// observe adds a started non-member full node.
func (c *cluster) observe() *clusterNode {
	n := &clusterNode{index: len(c.nodes), dir: c.t.TempDir(), observer: true}
	c.nodes = append(c.nodes, n)
	c.start(n)
	return n
}

// join adds a started full node with its own producer identity and key,
// outside the current member set.
func (c *cluster) join(id string, key ed25519.PrivateKey) *clusterNode {
	n := &clusterNode{index: len(c.nodes), dir: c.t.TempDir(), observer: true, id: []byte(id), priv: key}
	c.nodes = append(c.nodes, n)
	c.start(n)
	return n
}

// provider is the membership every node of the cluster uses.
func (c *cluster) provider() valcap.Provider {
	if c.governed {
		g, e := NewGoverned(GovernedConfig{Members: c.members})
		if e != nil {
			c.t.Fatal(e)
		}
		return g
	}
	m, e := NewMembers(MembersConfig{Members: c.members})
	if e != nil {
		c.t.Fatal(e)
	}
	return m
}

// key is the signing key of n: a member's, or a fresh non-member key.
func (c *cluster) key(n *clusterNode) ed25519.PrivateKey {
	if n.priv != nil {
		return n.priv
	}
	if n.observer {
		return ed25519.NewKeyFromSeed(bytes.Repeat([]byte{0xee, byte(n.index)}, 16))
	}
	return c.keys[n.index]
}

// producer is n's producer identity.
func (c *cluster) producer(n *clusterNode) []byte {
	if n.id != nil {
		return n.id
	}
	if n.observer {
		return []byte(fmt.Sprintf("observer-%02d", n.index))
	}
	return []byte(c.members[n.index].ID)
}

func newCluster(t *testing.T, n int) *cluster {
	c := newClusterSpec(t, n, 0)
	c.boot()
	return c
}

// newClusterSpec prepares members (keys derived from seed so shards differ)
// without starting nodes; set network/model, then boot.
func newClusterSpec(t *testing.T, n int, seed byte) *cluster {
	c := &cluster{t: t, ctx: context.Background(), now: clusterGenesis, finalizedAt: map[uint64]string{}, duplicate: true, network: "finality"}
	c.model = func() (cmodel.Engine, error) {
		return account.New(account.Config{Network: c.network, Signatures: suite.Verifier{}})
	}
	for i := range n {
		key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(i + 1), seed}, 16))
		if seed == 0 {
			key = ed25519.NewKeyFromSeed(bytes.Repeat([]byte{byte(i + 1)}, 32))
		}
		c.keys = append(c.keys, key)
		c.members = append(c.members, valcap.Member{ID: core.ID(fmt.Sprintf("s%d-m%02d", seed, i)), Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: key[32:]}})
	}
	if seed == 0 {
		for i := range c.members {
			c.members[i].ID = core.ID(fmt.Sprintf("m%02d", i))
		}
	}
	return c
}

func (c *cluster) boot() {
	t, n := c.t, len(c.members)
	root := t.TempDir()
	for i := range n {
		node := &clusterNode{index: i, dir: filepath.Join(root, fmt.Sprintf("node%02d", i))}
		c.nodes = append(c.nodes, node)
		if i == 0 {
			node.linked = c.linked
		}
		c.start(node)
	}
	g, _, e := c.nodes[0].p.Genesis(c.ctx)
	if e != nil {
		t.Fatal(e)
	}
	c.genesis = g.ID()
}

func (c *cluster) clock() time.Time { return time.Unix(c.now, 0) }

// start (re)opens a node from its directory: chain database, slot record and
// voting lock all persist across restarts.
func (c *cluster) start(n *clusterNode) {
	t := c.t
	members := c.provider()
	var e error
	n.rule, e = New(Config{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, Clock: c.clock, PlaceholderBlocks: c.placeholderBlocks}, Deps{Members: members, Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	n.choice, e = NewChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: &suite.Verifier{}})
	if e != nil {
		t.Fatal(e)
	}
	model, e := c.model()
	if e != nil {
		t.Fatal(e)
	}
	n.p, e = composed.New(composed.Config{Network: c.network, GenesisTime: clusterGenesis, Producer: c.producer(n), StateCommitment: "state-tree/v1", Clock: c.clock, Shard: c.layout, References: c.refs}, model, n.rule, n.choice)
	if e != nil {
		t.Fatal(e)
	}
	n.store, e = storage.NewKV(storage.KVConfig{}, storage.KVDeps{Group: n.linked, Backend: testbackend.Bolt(t, filepath.Join(n.dir, "chain.db")), Protocol: n.p})
	if e != nil {
		t.Fatal(e)
	}
	if g, ok := members.(*Governed); ok {
		if e = g.Bind(n.store); e != nil {
			t.Fatal(e)
		}
	}
	if e = n.store.Start(c.ctx); e != nil {
		t.Fatal(e)
	}
	if n.exec, e = composed.NewExecutor(n.p, n.store); e != nil {
		t.Fatal(e)
	}
	keys := keystore.NewMemory()
	if e = keys.Create(c.ctx, "consensus", c.key(n)); e != nil {
		t.Fatal(e)
	}
	n.signer, e = custody.New(custody.Config{KeyID: "consensus"}, custody.Deps{Store: keys})
	if e != nil {
		t.Fatal(e)
	}
	n.sealer, e = NewSealer(SealerConfig{SlotFile: filepath.Join(n.dir, "slot.json"), Clock: c.clock}, SealerDeps{Rule: n.rule, Signer: n.signer})
	if e != nil {
		t.Fatal(e)
	}
	n.voter, e = NewVoter(VoterConfig{LockFile: filepath.Join(n.dir, "vote-lock.json"), Clock: c.clock}, VoterDeps{Choice: n.choice, Ledger: n.store, Router: nopRouter{}, Signer: n.signer, Rules: n.rule, Inputs: n.p})
	if e != nil {
		t.Fatal(e)
	}
	if c.placeholderBlocks {
		n.placeholder, e = NewPlaceholderWorker(PlaceholderConfig{Clock: c.clock}, PlaceholderDeps{Protocol: n.p, Ledger: n.store, Executor: n.exec, Importer: clusterImporter{c, n}, Rule: n.rule})
		if e != nil {
			t.Fatal(e)
		}
	}
	n.online = true
}

// crash stops a node abruptly (the store is closed; in-memory pools are lost).
func (c *cluster) crash(n *clusterNode) {
	if e := n.store.Stop(c.ctx); e != nil {
		c.t.Fatal(e)
	}
	n.online = false
}

func (c *cluster) connected(a, b *clusterNode) bool {
	return a.online && b.online && a.group == b.group
}

// online returns the first online node.
func (c *cluster) online() *clusterNode {
	for _, n := range c.nodes {
		if n.online {
			return n
		}
	}
	c.t.Fatal("no node online")
	return nil
}

func (c *cluster) head(n *clusterNode) composed.Envelope {
	id, e := n.store.Head(c.ctx)
	if e != nil {
		c.t.Fatal(e)
	}
	return c.block(n, id)
}
func (c *cluster) block(n *clusterNode, id core.ID) composed.Envelope {
	b, e := n.store.Block(c.ctx, id)
	if e != nil {
		c.t.Fatal(e)
	}
	v, e := composed.Unwrap(b)
	if e != nil {
		c.t.Fatal(e)
	}
	return v
}

// produce builds, seals and locally imports the next block of n.
func (c *cluster) produce(n *clusterNode) (core.Block, error) {
	ctx := c.ctx
	parent, e := n.store.Head(ctx)
	if e != nil {
		return nil, e
	}
	pb, e := n.store.Block(ctx, parent)
	if e != nil {
		return nil, e
	}
	if e = n.sealer.Ready(ctx, pb); e != nil {
		return nil, e
	}
	txs, e := c.selectTxs(n, pb)
	if e != nil {
		return nil, e
	}
	draft, e := n.p.Draft(ctx, pb, txs)
	if e != nil {
		return nil, e
	}
	snap, e := n.store.Snapshot(ctx, parent)
	if e != nil {
		return nil, e
	}
	r, e := n.exec.Execute(ctx, snap, draft)
	snap.Close()
	if e != nil {
		return nil, e
	}
	b, e := n.p.Finalize(ctx, draft, r)
	if e != nil {
		return nil, e
	}
	r.BlockID = b.ID()
	if e = n.p.ValidateProposal(ctx, n.store, pb, b, r); e != nil {
		return nil, e
	}
	if b, e = n.sealer.Seal(ctx, pb, b); e != nil {
		return nil, e
	}
	return b, c.deliver(n, b)
}

// selectTxs trial-executes pool entries on top of parent in order, keeping
// those that execute, leaving deferred ones in the pool and dropping rejected
// ones, as the block builder does.
func (c *cluster) selectTxs(n *clusterNode, parent core.Block) ([]core.Transaction, error) {
	if len(c.pool) == 0 {
		return nil, nil
	}
	snap, e := n.store.Snapshot(c.ctx, parent.ID())
	if e != nil {
		return nil, e
	}
	defer snap.Close()
	// Trial blocks carry the full execution context, neighbor credits
	// included, as builder/basic drafts and executes them.
	trial := func(txs []core.Transaction) error {
		d, e := n.p.Draft(c.ctx, parent, txs)
		if e != nil {
			return e
		}
		_, e = n.exec.Execute(c.ctx, snap, d)
		return e
	}
	var chosen, keep []core.Transaction
	seen := map[core.ID]bool{}
	for _, t := range c.pool {
		if seen[t.ID()] {
			continue
		}
		seen[t.ID()] = true
		e := trial(append(append([]core.Transaction(nil), chosen...), t))
		var te *core.TransactionError
		switch {
		case e == nil:
			chosen = append(chosen, t)
		case errors.As(e, &te) && te.Disposition == core.TransactionDeferred:
			keep = append(keep, t)
		case errors.As(e, &te) || errors.Is(e, core.ErrInvalidTransaction):
			// permanently rejected: dropped
		default:
			return nil, e
		}
	}
	c.pool = append(keep, chosen...) // chosen leave the pool once imported
	return chosen, nil
}

// prune removes pool entries committed on n's canonical chain.
func (c *cluster) prune(n *clusterNode) {
	var keep []core.Transaction
	for _, t := range c.pool {
		if _, e := n.store.Receipt(c.ctx, t.ID()); e != nil {
			keep = append(keep, t)
		}
	}
	c.pool = keep
}

// deliver validates, executes and imports b on n like the replication
// importer does; already stored blocks are a no-op.
func (c *cluster) deliver(n *clusterNode, b core.Block) error {
	ctx := c.ctx
	if _, e := n.store.Block(ctx, b.ID()); e == nil {
		return nil
	}
	parent, e := n.p.Parent(b)
	if e != nil {
		return e
	}
	pb, e := n.store.Block(ctx, parent)
	if e != nil {
		return e
	}
	if e = n.p.ValidateCandidate(ctx, n.store, pb, b); e != nil {
		return e
	}
	snap, e := n.store.Snapshot(ctx, parent)
	if e != nil {
		return e
	}
	r, e := n.exec.Execute(ctx, snap, b)
	snap.Close()
	if e != nil {
		return e
	}
	r.BlockID = b.ID()
	if e = n.p.ValidateBlock(ctx, n.store, pb, b, r); e != nil {
		return e
	}
	if _, e = n.store.Import(ctx, parent, b, r); e != nil && !errors.Is(e, core.ErrAlreadyCommitted) {
		return e
	}
	return nil
}

// sync copies every block on from's canonical chain that to lacks, ancestors
// first (the replication sync loop in one step).
func (c *cluster) sync(from, to *clusterNode) {
	var missing []core.Block
	id, _ := from.store.Head(c.ctx)
	for id != "" {
		if _, e := to.store.Block(c.ctx, id); e == nil {
			break
		}
		b, e := from.store.Block(c.ctx, id)
		if e != nil {
			c.t.Fatal(e)
		}
		missing = append(missing, b)
		id, _ = from.p.Parent(b)
	}
	for i := len(missing) - 1; i >= 0; i-- {
		if e := c.deliver(to, missing[i]); e != nil {
			c.t.Fatalf("sync m%02d→m%02d: %v", from.index, to.index, e)
		}
	}
}

func (c *cluster) syncAll() {
	for _, a := range c.nodes {
		for _, b := range c.nodes {
			if a != b && c.connected(a, b) {
				c.sync(a, b)
			}
		}
	}
}

// vote lets every online node vote for its head and delivers all votes to
// connected nodes (twice when duplicate delivery is on).
func (c *cluster) vote() {
	if c.layout != nil {
		return
	}
	var out []struct {
		from *clusterNode
		sv   SignedVote
	}
	for _, n := range c.nodes {
		if !n.online {
			continue
		}
		head, _ := n.store.Head(c.ctx)
		if e := n.voter.onHead(c.ctx, head); e != nil {
			c.t.Fatal(e)
		}
		for len(n.voter.outbox) > 0 {
			out = append(out, struct {
				from *clusterNode
				sv   SignedVote
			}{n, <-n.voter.outbox})
		}
	}
	c.broadcast(out)
}

func (c *cluster) broadcast(out []struct {
	from *clusterNode
	sv   SignedVote
}) {
	rounds := 1
	if c.duplicate {
		rounds = 2
	}
	for round := range rounds {
		for _, m := range out {
			for _, n := range c.nodes {
				if n == m.from || !c.connected(n, m.from) {
					continue
				}
				fresh, e := n.voter.Receive(c.ctx, m.sv)
				if e != nil {
					c.t.Fatal(e)
				}
				if round > 0 && fresh {
					c.t.Fatal("duplicate vote counted as new")
				}
			}
		}
	}
	for _, n := range c.nodes {
		for len(n.voter.outbox) > 0 { // relays: transport is full mesh already
			<-n.voter.outbox
		}
	}
}

// step advances the clock by one slot and runs rounds until quiet: every
// online node produces when Ready says it is its position (catching up
// consecutive heights at once), blocks and votes are gossiped, and members
// time out the next height when its deadline passed, forming timeout
// certificates that authorize fill blocks. Invariants are checked after.
func (c *cluster) step() {
	c.now += clusterSlot
	c.settle()
	c.check()
	for _, n := range c.nodes {
		if n.online {
			c.prune(n)
			break
		}
	}
}

// settle runs production, voting and timeouts until nothing changes.
func (c *cluster) settle() {
	for range 256 {
		progressed := false
		for _, n := range c.nodes {
			if !n.online {
				continue
			}
			b, e := c.produce(n)
			if e != nil && !errors.Is(e, core.ErrNoProposal) {
				c.t.Fatalf("m%02d produce: %v", n.index, e)
			}
			if b == nil {
				continue
			}
			progressed = true
			for _, m := range c.nodes {
				if m != n && c.connected(m, n) {
					c.sync(n, m)
					if c.duplicate {
						if e := c.deliver(m, b); e != nil {
							c.t.Fatal("duplicate block:", e)
						}
					}
				}
			}
		}
		c.syncAll()
		if c.fillPlaceholder() {
			progressed = true
			c.syncAll()
		}
		c.vote()
		if c.timeouts() {
			progressed = true
		}
		if !progressed {
			return
		}
	}
	c.t.Fatal("cluster did not settle")
}

// fillPlaceholder lets every online node build the placeholder block of a missed slot
// on its head; it reports whether any was imported.
func (c *cluster) fillPlaceholder() bool {
	built := false
	for _, n := range c.nodes {
		if !n.online || n.placeholder == nil {
			continue
		}
		ok, e := n.placeholder.Step(c.ctx)
		if e != nil {
			c.t.Fatalf("node %02d placeholder block: %v", n.index, e)
		}
		built = built || ok
	}
	return built
}

// timeouts lets every online member pace its timeout for the next height
// and delivers the timeout votes to connected nodes. It reports whether any
// node pooled a new timeout certificate.
func (c *cluster) timeouts() bool {
	pooled := func() string {
		out := ""
		for _, n := range c.nodes {
			n.rule.mu.Lock()
			out += fmt.Sprint(n.rule.tcs, ";")
			n.rule.mu.Unlock()
		}
		return out
	}
	before := pooled()
	type msg struct {
		from *clusterNode
		st   SignedTimeout
	}
	var out []msg
	for _, n := range c.nodes {
		if !n.online {
			continue
		}
		head, _ := n.store.Head(c.ctx)
		if e := n.voter.pace(c.ctx, head); e != nil {
			c.t.Fatal(e)
		}
		for len(n.voter.toutbox) > 0 {
			out = append(out, msg{n, <-n.voter.toutbox})
		}
	}
	for _, m := range out {
		for _, n := range c.nodes {
			if n != m.from && c.connected(n, m.from) {
				if _, e := n.voter.ReceiveTimeout(c.ctx, m.st); e != nil {
					c.t.Fatal(e)
				}
			}
		}
	}
	for _, n := range c.nodes {
		for len(n.voter.toutbox) > 0 {
			<-n.voter.toutbox
		}
	}
	return len(out) > 0 || pooled() != before
}

func (c *cluster) steps(k int) {
	for range k {
		c.step()
	}
}

// check enforces safety on every online node: finalized checkpoints never move
// backwards or off their chain, and no two nodes ever finalize different
// blocks at the same height.
func (c *cluster) checkpoint(n *clusterNode) (Finality, error) {
	head := c.head(n)
	if c.layout == nil {
		return HeaderFinality(head)
	}
	cp, err := Confirmed(c.ctx, head, func(id core.ID) (composed.Envelope, error) { return c.block(n, id), nil })
	return Finality{Finalized: cp}, err
}
func (c *cluster) check() {
	for _, n := range c.nodes {
		if !n.online {
			continue
		}
		f, e := c.checkpoint(n)
		if e != nil {
			c.t.Fatal(e)
		}
		if c.layout != nil {
			continue
		} // Signed depth can change on a new branch.
		if f.Finalized.Height < n.finalized.Height {
			c.t.Fatalf("m%02d finality regressed %d→%d", n.index, n.finalized.Height, f.Finalized.Height)
		}
		// Walk the finalized chain down to the previous finalized checkpoint,
		// recording every height globally.
		id := core.ID(string(f.Finalized.ID))
		for {
			v := c.block(n, id)
			h := v.Header.Height
			if prior, ok := c.finalizedAt[h]; ok && prior != string(id) {
				c.t.Fatalf("CONFLICTING FINALITY at height %d (m%02d)", h, n.index)
			}
			c.finalizedAt[h] = string(id)
			if h <= n.finalized.Height || h == 0 {
				if h == n.finalized.Height && n.finalized.ID != nil && !bytes.Equal(n.finalized.ID, []byte(id)) {
					c.t.Fatalf("m%02d finalized chain switched at height %d", n.index, h)
				}
				break
			}
			id = core.ID(string(v.Header.Parent))
		}
		n.finalized = f.Finalized
	}
}

// progress returns min/max head and finalized heights over online nodes.
func (c *cluster) progress() (minHead, maxHead, minFinal, maxFinal uint64) {
	minHead, minFinal = ^uint64(0), ^uint64(0)
	for _, n := range c.nodes {
		if !n.online {
			continue
		}
		h := c.head(n)
		f, _ := c.checkpoint(n)
		minHead, maxHead = min(minHead, h.Header.Height), max(maxHead, h.Header.Height)
		minFinal, maxFinal = min(minFinal, f.Finalized.Height), max(maxFinal, f.Finalized.Height)
	}
	return
}

func (c *cluster) heads() map[string]int {
	out := map[string]int{}
	for _, n := range c.nodes {
		if n.online {
			id, _ := n.store.Head(c.ctx)
			out[string(id)]++
		}
	}
	return out
}

func (c *cluster) close() {
	for _, n := range c.nodes {
		if n.online {
			_ = n.store.Stop(c.ctx)
		}
	}
}
