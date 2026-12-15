package poa

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"github.com/lengzhao/GoChainKit/cap/message"
	cmodel "github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
	"github.com/lengzhao/GoChainKit/keystore"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	custody "github.com/lengzhao/GoChainKit/keystore/signer"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/storage"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	index  int
	dir    string
	p      *composed.Protocol
	choice *Choice
	claims *ClaimChoice
	rule   *Rules
	store  *storage.KVStore
	exec   *composed.Executor
	sealer *Sealer
	voter  *Voter
	bvotes *BlockVotes
	bvoter *BlockVoter
	ph     *PlaceholderWorker
	signer signcap.Signer
	online bool
	group  int
	// finalized is the last finalized checkpoint observed, to check monotonicity.
	finalized Checkpoint
}

type cluster struct {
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
	// layout and refs enable the neighbor-reference protocol; members then
	// also run the linked rollback check every round.
	layout *shardcap.Layout
	refs   shardcap.ReferenceSource
	// bs2p runs the S5x phase 2 rule: BlockVotes finality decided by
	// BlockVoter (votes ride in block signatures); bs2pMajority gates them
	// on neighbor signer support (0: no gating).
	bs2p         bool
	bs2pMajority int
	// claims runs S5.9 ClaimChoice: signed blocks declare the persisted
	// finality floor.
	claims bool
	// descent (S5.10) wraps the ClaimChoice in a DescentChoice with this
	// signer majority (0: score only); nil keeps the pairwise choice.
	descent *int
	// depthRejects, when set, counts side branches refused for fork depth
	// during sync (by from→to) instead of failing.
	depthRejects map[string]int
	// side bounds each member's stored side branches (S5.7 FinalForkDepth).
	side storage.SideBranchConfig
	// voterConfig adjusts each member's voter configuration (S5x).
	voterConfig func(*VoterConfig)
	// placeholders runs the S5x placeholder mode: rules accept unsigned
	// deterministic placeholders (at most phCap consecutive when non-zero),
	// voters send no timeouts and every member builds missed slots itself.
	placeholders bool
	phCap        uint64
	// mute suppresses every vote (a shard that keeps producing but cannot
	// finalize, so its recent blocks stay replaceable).
	mute bool
	// rewinds counts linked rollbacks per member index and the deepest one.
	rewinds map[int]int
	deepest int
	// conflicts, when non-nil, records a member's ErrFinalityConflict
	// instead of failing (gap reproductions); the ledger stays untouched.
	conflicts map[int]error
	// signGate > 0 makes members sign only blocks whose child references
	// (all neighbors but signParent) have signGate distinct signers (S5.5).
	signGate   int
	signParent *uint32
	// regressions, when non-nil, records a member whose head's finality
	// fell below its recorded checkpoint instead of failing (S5.5 gaps).
	regressions map[int]string
	// sets overrides the member configuration (S5x pre-authorized handover:
	// nodes are all of members, the schedule picks who produces); serve is
	// the node whose ledger the shard's neighbor API serves.
	sets  *MembersConfig
	serve int
	// headLag (S5.6) accepts a head whose own header records an older
	// checkpoint than the member already saw, as after a linked rollback to
	// exactly the finalized block, provided that block is still the head's
	// ancestor at its height: the checkpoint itself never moves.
	headLag bool
	// lockHeld records a member's ErrLockConflict (S5.6: a rollback that
	// would delete its lock target is refused); the ledger stays untouched.
	lockHeld map[int]error
}

func (c *cluster) memberConfig() MembersConfig {
	if c.sets != nil {
		return *c.sets
	}
	return MembersConfig{Members: c.members}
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
	members, e := NewMembers(c.memberConfig())
	if e != nil {
		t.Fatal(e)
	}
	n.rule, e = New(Config{GenesisTime: clusterGenesis, SlotSeconds: clusterSlot, Clock: c.clock, Placeholders: c.placeholders, PlaceholderCap: c.phCap}, Deps{Members: members, Verifier: &suite.Verifier{}})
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
	var fc composed.Choice = n.choice
	if c.claims && !c.bs2p {
		if n.claims, e = NewClaimChoice(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: &suite.Verifier{}}); e != nil {
			t.Fatal(e)
		}
		n.choice, fc = n.claims.Choice, n.claims
		if c.descent != nil {
			fc = NewDescentChoice(n.claims, *c.descent)
		}
	}
	if c.bs2p {
		if n.bvotes, e = NewBlockVotes(ChoiceConfig{}, ChoiceDeps{Members: members, Verifier: &suite.Verifier{}}); e != nil {
			t.Fatal(e)
		}
		fc = n.bvotes
	}
	n.p, e = composed.New(composed.Config{Network: c.network, GenesisTime: clusterGenesis, Producer: []byte(c.members[n.index].ID), StateCommitment: "state-tree/v1", Clock: c.clock, Shard: c.layout, References: c.refs}, model, n.rule, fc)
	if e != nil {
		t.Fatal(e)
	}
	n.store, e = storage.NewKV(storage.KVConfig{SideBranches: c.side}, storage.KVDeps{Backend: testbackend.Bolt(t, filepath.Join(n.dir, "chain.db")), Protocol: n.p})
	if e != nil {
		t.Fatal(e)
	}
	if e = n.store.Start(c.ctx); e != nil {
		t.Fatal(e)
	}
	if n.claims != nil {
		n.claims.Bind(n.store)
	}
	if n.exec, e = composed.NewExecutor(n.p, n.store); e != nil {
		t.Fatal(e)
	}
	keys := keystore.NewMemory()
	if e = keys.Create(c.ctx, "consensus", c.keys[n.index]); e != nil {
		t.Fatal(e)
	}
	n.signer, e = custody.New(custody.Config{KeyID: "consensus"}, custody.Deps{Store: keys})
	if e != nil {
		t.Fatal(e)
	}
	n.sealer, e = NewSealer(SealerConfig{SlotFile: filepath.Join(n.dir, "slot.json"), Clock: c.clock, SupportMajority: c.signGate, SupportParent: c.signParent}, SealerDeps{Rule: n.rule, Signer: n.signer, Support: n.p})
	if e != nil {
		t.Fatal(e)
	}
	if c.bs2p {
		if n.bvoter, e = NewBlockVoter(BlockVoterConfig{LockFile: filepath.Join(n.dir, "block-lock.json"), Majority: c.bs2pMajority}, BlockVoterDeps{Choice: n.bvotes, Ledger: n.store, Signer: n.signer, Inputs: n.p}); e != nil {
			t.Fatal(e)
		}
	}
	vc := VoterConfig{LockFile: filepath.Join(n.dir, "vote-lock.json"), Clock: c.clock}
	if c.voterConfig != nil {
		c.voterConfig(&vc)
	}
	if c.placeholders {
		vc.NoTimeouts = true
		if n.ph, e = NewPlaceholderWorker(PlaceholderConfig{Clock: c.clock}, PlaceholderDeps{Protocol: n.p, Ledger: n.store, Executor: n.exec, Importer: clusterImporter{c, n}, Rule: n.rule}); e != nil {
			t.Fatal(e)
		}
	}
	n.voter, e = NewVoter(vc, VoterDeps{Choice: n.choice, Ledger: n.store, Router: nopRouter{}, Signer: n.signer, Rules: n.rule, Inputs: n.p})
	if e != nil {
		t.Fatal(e)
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
	parent, e := n.store.Head(c.ctx)
	if e != nil {
		return nil, e
	}
	return c.produceOn(n, parent)
}

// produceOn builds, seals and locally imports a child of parent by n.
func (c *cluster) produceOn(n *clusterNode, parent core.ID) (core.Block, error) {
	ctx := c.ctx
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
			// S5.10 records branches a store refuses for depth (data
			// availability) instead of failing the run.
			if c.depthRejects != nil && strings.Contains(e.Error(), "fork_depth") {
				c.depthRejects[fmt.Sprintf("m%02d→m%02d", from.index, to.index)]++
				return
			}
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
	if c.mute {
		return
	}
	if c.bs2p {
		for _, n := range c.nodes {
			if !n.online {
				continue
			}
			head, _ := n.store.Head(c.ctx)
			// The vote-message voter still sees every head (as Voter.Run
			// does): it must read BlockVotes headers to keep pacing timeouts.
			if e := n.voter.onHead(c.ctx, head); e != nil {
				c.t.Fatal(e)
			}
			if _, e := n.bvoter.Decide(c.ctx, head); e != nil {
				c.t.Fatal(e)
			}
		}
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
		progressed := c.rollback()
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
		for _, n := range c.nodes {
			if n.online && n.ph != nil {
				built, e := n.ph.Step(c.ctx)
				if e != nil {
					c.t.Fatalf("m%02d placeholder: %v", n.index, e)
				}
				progressed = progressed || built
			}
		}
		c.syncAll()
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

// rollback runs the linked rollback check (replication/neighbor Rollback)
// on every online member of a sharded cluster and returns the displaced
// user transactions to the gossiped pool. It reports whether any rewound.
func (c *cluster) rollback() bool {
	if c.layout == nil || c.refs == nil {
		return false
	}
	rewound := false
	for _, n := range c.nodes {
		if !n.online {
			continue
		}
		var keep []core.ID
		if n.bvoter != nil {
			keep, _ = n.bvoter.LockTargets(c.ctx)
		}
		change, e := neighbor.Rewind(c.ctx, n.p, n.store, keep...)
		if errors.Is(e, shardcap.ErrUnavailable) {
			continue
		}
		if errors.Is(e, neighbor.ErrLockConflict) {
			if c.lockHeld == nil {
				c.lockHeld = map[int]error{}
			}
			c.lockHeld[n.index] = e
			continue
		}
		if errors.Is(e, neighbor.ErrFinalityConflict) && c.conflicts != nil {
			c.conflicts[n.index] = e
			continue
		}
		if e != nil {
			c.t.Fatalf("shard %d m%02d rollback: %v", c.shardID(), n.index, e)
		}
		if len(change.Detached) == 0 {
			continue
		}
		rewound = true
		if c.rewinds == nil {
			c.rewinds = map[int]int{}
		}
		c.rewinds[n.index]++
		c.deepest = max(c.deepest, len(change.Detached))
		txs, e := neighbor.Displaced(n.p, change)
		if e != nil {
			c.t.Fatal(e)
		}
		c.pool = append(c.pool, txs...)
	}
	return rewound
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
	fresh := false
	for _, n := range c.nodes {
		if !n.online {
			continue
		}
		head, _ := n.store.Head(c.ctx)
		if e := n.voter.pace(c.ctx, head); e != nil {
			c.t.Fatal(e)
		}
		for len(n.voter.toutbox) > 0 {
			out, fresh = append(out, msg{n, <-n.voter.toutbox}), true
		}
		// Voter.Run rebroadcasts the latest own timeout periodically, so
		// members that were offline when it was first sent still get it.
		if own := n.voter.ownTimeout(); own != nil {
			out = append(out, msg{n, *own})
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
	return fresh || pooled() != before
}

func (c *cluster) steps(k int) {
	for range k {
		c.step()
	}
}

// check enforces safety on every online node: finalized checkpoints never move
// backwards or off their chain, and no two nodes ever finalize different
// blocks at the same height.
func (c *cluster) check() {
	for _, n := range c.nodes {
		if !n.online {
			continue
		}
		f, e := c.finality(c.head(n))
		if e != nil {
			c.t.Fatal(e)
		}
		if f.Finalized.Height < n.finalized.Height && c.regressions != nil {
			// Gap reproduction: the head no longer carries the proof of
			// the recorded checkpoint (a rewind below its proving blocks).
			c.regressions[n.index] = fmt.Sprintf("%d→%d", n.finalized.Height, f.Finalized.Height)
			continue
		}
		if f.Finalized.Height < n.finalized.Height {
			if !c.headLag {
				c.t.Fatalf("m%02d finality regressed %d→%d", n.index, n.finalized.Height, f.Finalized.Height)
			}
			h := c.head(n)
			id := h.ID()
			for v := h; v.Header.Height > n.finalized.Height; v = c.block(n, id) {
				id = core.ID(string(v.Header.Parent))
			}
			if !bytes.Equal([]byte(id), n.finalized.ID) {
				c.t.Fatalf("m%02d head %d left its finalized %d", n.index, h.Header.Height, n.finalized.Height)
			}
			continue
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
		f, _ := c.finality(h)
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

// finality reads a header's finality state under the cluster's rule.
func (c *cluster) finality(e composed.Envelope) (Finality, error) {
	if !c.bs2p {
		return HeaderFinality(e)
	}
	b, err := BlockVotesState(e)
	return Finality{Justified: b.Justified, Finalized: b.Finalized}, err
}

// clusterImporter imports a node's own placeholder through deliver (full
// candidate and block validation, then the ledger import).
type clusterImporter struct {
	c *cluster
	n *clusterNode
}

func (i clusterImporter) Protocol() core.ProtocolDescriptor { return i.n.p.Protocol() }
func (i clusterImporter) LedgerID() *core.LedgerIdentity    { return i.n.store.LedgerID() }
func (i clusterImporter) Import(_ context.Context, b core.Block, _ *core.ExecutionResult) error {
	return i.c.deliver(i.n, b)
}
