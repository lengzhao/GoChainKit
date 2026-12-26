package batchbft

import (
	"context"
	"crypto/sha256"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/common/asset"
	"github.com/lengzhao/GoChainKit/common/wirecodec"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed/poa"
	"github.com/lengzhao/GoChainKit/replication/neighbor"
	"github.com/lengzhao/GoChainKit/storage/backend"
)

func dynamicNode(t *testing.T, x *elections, anchor, authorization core.ID, delay uint64, timing ChoiceConfig) fullNode {
	table := map[uint64]shard.Chain{1: {}}
	count := 1
	if anchor != "" {
		count = 2
		table[2] = shard.Chain{Activation: 180, ParentBlock: anchor, Authorization: authorization}
	}
	node := make(fullNode, count)
	for id, c := range table {
		c.Genesis = core.ID(make([]byte, 32))
		table[id] = c
	}
	for i := range node {
		n := &network{t: t, ctx: t.Context(), fixture: setup(t), timing: timing, now: 3000}
		l := &shard.Layout{Platform: [32]byte{1}, Shard: uint64(i + 1), Delay: delay, PairMessages: 8, Chains: table}
		var allocations []assetcap.Allocation
		if i == 0 {
			n.management = &system.Management{BatchBFTHandoff: true, CheckpointSlots: timing.CheckpointSlots, CreateFee: assetcap.Units(1), PublicitySlots: 24, Members: 21, PairMessages: 8, MaxInbound: 4000, MaxShards: 100, Initial: map[uint64]uint64{1: 0}}
			for _, k := range x.rosters[1].keys {
				allocations = append(allocations, assetcap.Allocation{Address: asset.AddressOf(k[32:]), Amount: assetcap.Units(1000000)})
			}
		}
		db, err := backend.NewBolt(backend.BoltConfig{Path: filepath.Join(t.TempDir(), "chain.db")})
		must(t, err)
		n.chainDB = &faultBackend{Backend: db}
		f := &fullShard{network: n, layout: l, genesisSet: x.rosters[0]}
		f.setupChain = func(refs shard.ReferenceSource, hub *neighbor.Hub) {
			g, err := poa.NewGoverned(poa.GovernedConfig{Members: x.rosters[0].set.Members})
			must(t, err)
			n.governed = g
			n.configureMembers(l, refs, hub, g, &system.ElectionConfig{TermSlots: timing.TermSlots, Seats: 21, MinSelfStake: assetcap.Units(100)}, allocations)
		}
		hub, err := neighbor.NewHub(struct{}{}, struct{}{})
		must(t, err)
		f.setupChain(nil, hub)
		g, _, err := n.protocols[0].Genesis(n.ctx)
		must(t, err)
		n.genesis = g.ID()
		f.raw, _, err = n.protocols[0].NeighborHeader(g)
		must(t, err)
		c := table[l.Shard]
		c.Genesis = n.genesis
		table[l.Shard] = c
		node[i] = f
	}
	if count == 1 {
		n := node[0]
		n.deps = BatchDeps{Protocol: n.protocols[0], Signer: n.keys[20], Clock: n.clock, Skew: time.Second}
		n.start()
		must(t, n.governed.Bind(n.ledger))
		n.create()

		return node
	}
	return node
}
func reopenDynamic(t *testing.T, node fullNode) fullNode {
	must(t, node.open())
	t.Cleanup(node.close)
	return node
}
func rootThrough167(t *testing.T, n *fullShard, x *elections) core.ID {
	root := &elections{network: n.network, rosters: x.rosters}
	id := n.genesis
	for h := 1; h <= 167; h++ {
		switch h {
		case 1:
			id = n.add(id, false, root.register(1)...)
		case 23:
			raw := account.Transaction{MaxFee: assetcap.Units(8), Shard: account.ShardID(1), Nonce: 1, Call: system.ShardManager.MustCall("CreateShard", system.CreatePayload{ID: 2, Activation: 180, Burn: assetcap.Units(1)})}
			v, _ := raw.Native()
			raw.Allowance = v.Principal()
			binding := n.protocols[0].ExecutionModel().(*account.Engine).Chain()
			must(t, raw.Sign(n.ctx, n.users[0], binding))
			tx, err := account.Wrap(raw, binding)
			must(t, err)
			id = n.add(id, false, tx)
		default:
			id = n.add(id, true)
		}
		if uint64(h) == n.point.H {
			n.confirm(id)
			n.create()
		}
	}
	anchor, err := n.ledger.AncestorAt(n.ctx, id, 180-n.layout.Delay)
	must(t, err)
	return anchor
}
func TestDynamicStartup(t *testing.T) {
	x := newElections(t)
	var anchor core.ID
	var ids [121]core.ID
	var roots [121]core.Commitment
	var receipts [121][]core.Receipt
	for run := range 3 {
		node, got := dynamicPair(t, x, 60, ChoiceConfig{CheckpointSlots: 24, TermSlots: 240})
		if run == 0 {
			anchor = got
		} else if anchor != got {
			t.Fatal("anchor mismatch")
		}
		p, c := node[0], node[1]
		if run == 2 {
			checkChildHost(t, node, x)
			continue
		}
		if p.point.F != 167 {
			t.Fatal("root diverged")
		}
		c.create()
		advance := func(n *fullShard, to uint64) {
			for n.point.F < to {
				h := n.point.H
				id := n.tip()
				for i := n.point.F + 1; i <= h; i++ {
					id = n.add(id, true)
					if n == c && i == 121 && run == 1 {
						node.close()
						must(t, node.open())
						n.check(id, ids[120], false)
					}
					if n == c && i <= 120 {
						snap, err := n.ledger.Snapshot(n.ctx, id)
						must(t, err)
						root := snap.Root()
						must(t, snap.Close())
						_, rs, err := n.ledger.ReceiptBlock(n.ctx, id)
						must(t, err)
						if run == 0 {
							roots[i], receipts[i] = root, rs
							ids[i] = id
						} else if ids[i] != id || !reflect.DeepEqual(root, roots[i]) || !reflect.DeepEqual(rs, receipts[i]) {
							t.Fatalf("divergent child h%d", i)
						}
					}
				}
				if n == c && h == 120 {
					if err := c.protocols[0].NextReady(c.ctx, c.block(id)); err == nil {
						t.Fatal("E120 opened production")
					}
					proof := n.proof(t, Position{0, Precommit}, id)
					reject(t, n.batch.Accept(n.ctx, proof[:14]))
					n.check(id, n.point.Anchor, false)
				}
				if n == c && (h == 120 || h == 143) {
					must(t, n.batch.Refresh(n.ctx))
					must(t, n.batch.Receive(n.ctx, n.vote(t, n.Proposer(0), Position{0, Proposal}, id)))
					vote, err := n.batch.Sign(n.ctx, Position{0, Prevote})
					must(t, err)
					if vote.Value != id {
						t.Fatalf("nil vote H%d", h)
					}
					must(t, n.batch.Accept(n.ctx, n.proof(t, Position{0, Prevote}, id)))
					vote, err = n.batch.Sign(n.ctx, Position{0, Precommit})
					must(t, err)
					if vote.Value != id {
						t.Fatalf("nil precommit H%d", h)
					}
				}
				if n == c && h == 120 && run == 1 {
					// Deliver the final old-round vote only after a round jump.
					// Member 20 already precommitted locally. Add 13 peers before the jump.
					proof := n.proof(t, Position{0, Precommit}, id)
					for _, v := range proof[:Quorum-2] {
						must(t, n.batch.Receive(n.ctx, v))
					}
					reject(t, n.batch.Publish(n.ctx))
					n.check(id, n.point.Anchor, false)
					must(t, n.batch.Accept(n.ctx, n.proof(t, Position{4, Prevote}, "")))
					must(t, n.batch.Receive(n.ctx, proof[Quorum-2]))
					st := status(t, n.batch.journal)
					if st.Floor.Round != 4 || st.Decision != (Evidence{0, id}) {
						t.Fatal(st)
					}
					n.chainDB.db.at, n.chainDB.db.committed = 1, true
					if err := n.batch.Publish(n.ctx); !errors.Is(err, core.ErrCommitUnknown) {
						t.Fatal(err)
					}
					// The sole legal H120 block already is the head, so publication
					// has no pool delta. Read the durable cursor before re-entering.
					n.check(id, id, false)
					_, err := n.batch.Sign(n.ctx, Position{1, Prevote})
					reject(t, err)
					node.close()
					must(t, node.open())
					must(t, n.batch.Publish(n.ctx))
					n.check(id, id, false)
				} else {
					n.confirm(id)
				}
				if n == p && h == 239 || n == c && h == 120 {
					next := *x.rosters[1]
					n.fixture = &next
					n.deps.Signer = n.keys[20]
				}
				n.create()
			}
		}
		advance(p, 239)
		advance(c, 119)
		node.close()
		must(t, node.open())
		advance(p, 263)
		oldJournal, oldAnchor := c.journalDB, c.point.Anchor
		advance(c, 120)
		stale := c.deps
		var err error
		stale.DB, err = oldJournal.Open(c.ctx)
		must(t, err)
		_, err = RecoverBatch(c.ctx, stale, oldAnchor)
		reject(t, err)
		must(t, stale.DB.Close())
		node.close()
		must(t, node.open())
		if c.point.F != 120 || c.point.H != 143 {
			t.Fatal(c.point)
		}

		advance(c, 143)
		node.close()
		must(t, node.open())
		if c.point.H != 167 {
			t.Fatal(c.point)
		}
		advance(p, 383)
		must(t, p.ledger.Prune(p.ctx, 1))
		for _, f := range []uint64{167, 239, 263} {
			advance(c, f)
			node.close()
			must(t, node.open())
			if c.point.F != f {
				t.Fatal(c.point)
			}
		}
	}
}

func dynamicPair(t *testing.T, x *elections, delay uint64, timing ChoiceConfig) (fullNode, core.ID) {
	t.Helper()
	initial := dynamicNode(t, x, "", "", delay, timing)[0]
	got := rootThrough167(t, initial, x)
	head := initial.tip()
	snap, err := initial.ledger.Snapshot(initial.ctx, head)
	must(t, err)
	regs, err := system.ReadRegistrations(initial.ctx, snap)
	must(t, err)
	must(t, snap.Close())
	if len(regs) != 1 || regs[0].Sequence != 1 || regs[0].Slot != 23 || regs[0].Activation != 180 {
		t.Fatal(regs)
	}
	id, ms, err := initial.group.FinalizedRoster(initial.ctx, 1, 180-delay)
	must(t, err)
	regs[0].ParentBlock = []byte(id)
	regs[0].AnchorRoster = ms
	data, err := wirecodec.Marshal(regs[0])
	must(t, err)
	digest := sha256.Sum256(append([]byte("batchbft/r2/registration/"), data...))
	must(t, initial.ledger.Stop(context.Background()))
	must(t, initial.deps.DB.Close())
	node := dynamicNode(t, x, got, core.ID(digest[:]), delay, timing)
	node[0].chainDB = initial.chainDB
	node[0].journalDB = initial.journalDB
	node[0].Committee = initial.Committee
	reopenDynamic(t, node)

	return node, got
}

func TestConfiguredDynamicHandoff(t *testing.T) {
	// G=180, K=75. The startup roster comes from parent height 105.
	// Child batch 144..151 splits at 150, then resumes at 151.
	node, _ := dynamicPair(t, newElections(t), 75, ChoiceConfig{CheckpointSlots: 8, TermSlots: 320})
	parent, child := node[0], node[1]
	child.create()
	advanceDynamic(t, parent, 247)
	advanceDynamic(t, child, 135)
	advanceDynamic(t, parent, 279)
	advanceDynamic(t, child, 143)
	if child.point.H != 150 {
		t.Fatal(child.point)
	}
	advanceDynamic(t, child, 150)
	node.close()
	must(t, node.open())
	if child.point.F != 150 || child.point.H != 151 || child.Proposer(0) != 18 {
		t.Fatal(child.point)
	}
	advanceDynamic(t, child, 167)
}

func advanceDynamic(t *testing.T, n *fullShard, to uint64) {
	t.Helper()
	for n.point.F < to {
		if n.point.H > to {
			t.Fatalf("skipped checkpoint %d: %+v", to, n.point)
		}
		id := n.tip()
		for i := n.point.F + 1; i <= n.point.H; i++ {
			id = n.add(id, true)
		}
		n.confirm(id)
		n.create()
	}
}

func TestDefaultDynamicHandoff(t *testing.T) {
	node, _ := dynamicPair(t, newElections(t), 150, ChoiceConfig{CheckpointSlots: 24, TermSlots: 480})
	parent, child := node[0], node[1]
	child.create()
	advanceDynamic(t, parent, 311)
	advanceDynamic(t, child, 263)
	advanceDynamic(t, parent, 359)
	advanceDynamic(t, child, 287)
	if child.point.H != 300 {
		t.Fatal(child.point)
	}
	advanceDynamic(t, child, 300)
	node.close()
	must(t, node.open())
	if child.point.F != 300 || child.point.H != 311 {
		t.Fatal(child.point)
	}
	advanceDynamic(t, child, 311)
}
