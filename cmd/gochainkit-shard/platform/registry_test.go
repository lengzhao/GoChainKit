package platform

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	gcked "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/shard/accountpoa"
	"github.com/lengzhao/GoChainKit/tests/modeltest"
)

// shardEnv is the execution context of one block of a sharded chain.
type shardEnv struct{ b *shardcap.Block }

func (shardEnv) Parent() core.Block            { return nil }
func (shardEnv) Candidate() core.Block         { return nil }
func (shardEnv) History() model.BlockHistory   { return nil }
func (e shardEnv) ShardBlock() *shardcap.Block { return e.b }

// growFixture is a three-shard platform (one member each) whose root funds
// one requester, with every shard's model engine bound as a node binds it.
type growFixture struct {
	t     *testing.T
	mf    *shard.Manifest
	key   ed25519.PrivateKey
	root  *account.Engine
	state map[string][]byte
	nonce uint64
}

func newGrowFixture(t *testing.T, governed bool) *growFixture {
	mf := layoutManifest(3)
	if governed {
		mf.Election = &shard.Election{TermSlots: 2 * (mf.Delay() + 1), Seats: 4, MinSelfStake: assetcap.Units(10), RootMinSelfStake: assetcap.Units(100)}
	}
	key := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
	addr := account.Transaction{PublicKey: key.Public().(ed25519.PublicKey)}.Sender()
	mf.Shards[0].Allocations = []shard.Allocation{{Address: shard.HexAddress(addr), Amount: assetcap.Units(1 << 40)}}
	mf.Management.PublicitySlots = 100
	if e := mf.Validate(); e != nil {
		t.Fatal(e)
	}
	f := &growFixture{t: t, mf: mf, key: key}
	f.root = f.engine(mf, 1)
	g, e := f.root.Genesis(context.Background())
	if e != nil {
		t.Fatal(e)
	}
	f.state = g
	return f
}

// engine builds shard id's model as the node graph does and binds it to the
// chain derived from mf.
func (f *growFixture) engine(mf *shard.Manifest, id uint64) *account.Engine {
	f.t.Helper()
	s, e := mf.Shard(id)
	if e != nil {
		f.t.Fatal(e)
	}
	en, e := account.New(account.Config{Network: mf.Network(id), Allocations: s.AssetAllocations(), Signatures: gcked.Verifier{}, Shard: accountpoa.ChainConfig(mf, id), Fees: accountpoa.ModelFees(s)})
	if e != nil {
		f.t.Fatal(e)
	}
	if e = en.BindChain(binding(f.t, mf, id)); e != nil {
		f.t.Fatal(e)
	}
	return en
}

func binding(t *testing.T, mf *shard.Manifest, id uint64) core.ID {
	t.Helper()
	b, e := shard.Bindings(mf)
	if e != nil {
		t.Fatal(e)
	}
	for _, s := range b {
		if s.Shard == id {
			return core.ID(s.Binding)
		}
	}
	t.Fatalf("no binding for shard %d", id)
	return ""
}

// create executes a creation request on the root at slot.
func (f *growFixture) create(slot, parent uint64, right bool, activation uint64) (uint64, error) {
	f.t.Helper()
	req := system.CreateShard{Parent: parent, Right: right, Activation: activation}
	id, e := req.Child()
	if e != nil {
		return 0, e
	}
	req.Members = []shardcap.ShardMember{{ID: fmt.Sprint("n", id), Key: bytes.Repeat([]byte{byte(id) + 100}, 32)}}
	raw := account.Transaction{MaxFee: assetcap.Units(uint64(4 + len(req.Members))), Shard: account.ShardID(1), Nonce: f.nonce + 1, Call: system.ShardManager.MustCall("CreateShard", system.CreatePayload{ID: id, Activation: activation, Members: req.Members, Burn: f.mf.Management.CreateFee})}
	if v, ok := raw.Native(); ok {
		raw.Allowance = v.Principal()
	}
	if e = raw.Sign(context.Background(), gcked.Key(f.key), f.root.Chain()); e != nil {
		return 0, e
	}
	tx, e := account.Wrap(raw, f.root.Chain())
	if e != nil {
		return 0, e
	}
	layouts, e := shard.Layouts(f.mf)
	if e != nil {
		f.t.Fatal(e)
	}
	tr, e := f.root.ExecuteInContext(context.Background(), modeltest.Reader(f.state), []core.Transaction{tx}, shardEnv{&shardcap.Block{Layout: layouts[1], Slot: slot}})
	if e != nil {
		return 0, e
	}
	maps.Copy(f.state, tr.Writes)
	f.nonce++
	got, _ := system.CreatedShard(tr.Receipts[0].Data)
	return got, nil
}

func (f *growFixture) adopt() *shard.Manifest {
	f.t.Helper()
	regs, e := system.ReadRegistrations(context.Background(), modeltest.Reader(f.state))
	if e != nil {
		f.t.Fatal(e)
	}
	grown, e := shard.Adopt(f.mf, regs)
	if e != nil {
		f.t.Fatal(e)
	}
	return grown
}

// TestRootCreatesShardWithoutChangingIdentities: the root registers shard 6
// (child of 3) and later 13 (child of 6). Adopting them leaves the platform
// ID, every existing chain's network, genesis binding and layout binding
// unchanged, so transactions signed before the growth still verify and keep
// their IDs. IDs are sparse (4, 5, 7–12 absent), the new chains start at
// their activation slots and neighbors see the edge appear there.
func TestRootCreatesShardWithoutChangingIdentities(t *testing.T) {
	t.Run("static", func(t *testing.T) { checkGrowth(t, false) })
	t.Run("governed", func(t *testing.T) { checkGrowth(t, true) })
}

func checkGrowth(t *testing.T, governed bool) {
	f := newGrowFixture(t, governed)
	rootCfg := accountpoa.ChainConfig(f.mf, 1)
	if rootCfg.Management == nil || (rootCfg.Election != nil) != governed {
		t.Fatal("root lost management or election configuration")
	}
	ctx := context.Background()
	before, e := shard.Bindings(f.mf)
	if e != nil {
		t.Fatal(e)
	}
	beforeLayouts, _ := shard.Layouts(f.mf)
	// A transfer signed on shard 2 before the topology grows.
	shard2 := f.engine(f.mf, 2)
	old := account.Transaction{MaxFee: assetcap.Units(1), Shard: account.ShardID(2), Nonce: 1, Call: account.TransferCall(assetcap.Address{9}, assetcap.Units(1))}
	if e = old.Sign(ctx, gcked.Key(f.key), shard2.Chain()); e != nil {
		t.Fatal(e)
	}
	oldTx, _ := account.Wrap(old, shard2.Chain())

	const a6 = 200
	if id, e := f.create(100, 3, false, a6); e != nil || id != 6 {
		t.Fatalf("create 6: %d %v", id, e)
	}
	// 13 is the right child of 6: allowed once 6 is active.
	if _, e = f.create(a6-1, 6, true, 400); e == nil || !strings.Contains(e.Error(), "not active") {
		t.Fatalf("child of an inactive parent: %v", e)
	}
	if id, e := f.create(a6, 6, true, a6+100); e != nil || id != 13 {
		t.Fatalf("create 13: %d %v", id, e)
	}
	grown := f.adopt()
	if got := grown.IDs(); !slices.Equal(got, []uint64{1, 2, 3, 6, 13}) {
		t.Fatalf("sparse IDs %v", got)
	}
	if grown.PlatformID() != f.mf.PlatformID() {
		t.Fatal("growth changed the platform ID")
	}
	after, e := shard.Bindings(grown)
	if e != nil {
		t.Fatal(e)
	}
	afterLayouts, _ := shard.Layouts(grown)
	for i, b := range before {
		if after[i].Shard != b.Shard || !bytes.Equal(after[i].Binding, b.Binding) || grown.Network(b.Shard) != f.mf.Network(b.Shard) ||
			!bytes.Equal(afterLayouts[b.Shard].Binding(), beforeLayouts[b.Shard].Binding()) || afterLayouts[b.Shard].Genesis(b.Shard) != beforeLayouts[b.Shard].Genesis(b.Shard) {
			t.Fatalf("shard %d identity changed", b.Shard)
		}
	}
	// The pre-growth signature verifies on shard 2 rebuilt from the grown
	// manifest (a restarted node) and keeps its transaction ID.
	restarted := f.engine(grown, 2)
	if e = restarted.ValidateTransaction(ctx, oldTx); e != nil {
		t.Fatal("old signature after growth:", e)
	}
	if again, _ := account.Wrap(old, restarted.Chain()); again.ID() != oldTx.ID() {
		t.Fatal("transaction ID changed")
	}
	// The root restarted from the grown manifest has the same genesis and
	// reads the same registry.
	if f.engine(grown, 1).Protocol() != f.root.Protocol() {
		t.Fatal("root model binding changed")
	}
	// New chains: genesis at their activation slot, edges from there.
	l3, l6, l13 := afterLayouts[3], afterLayouts[6], afterLayouts[13]
	if s, _ := l6.Slot(0); s != a6 {
		t.Fatalf("shard 6 height 0 at slot %d", s)
	}
	if gt, _ := grown.ChainGenesisTime(mustShard(t, grown, 6)); gt != grown.GenesisTime+a6*grown.SlotSeconds {
		t.Fatal("shard 6 genesis time")
	}
	k := grown.Delay()
	for slot, want := range map[uint64]shardcap.LinkState{a6 - 1: shardcap.Absent, a6: shardcap.Early, a6 + k - 1: shardcap.Early, a6 + k: shardcap.Referencing} {
		if e := l3.Edge(slot, shardcap.Left); e.State != want || want != shardcap.Absent && e.Neighbor != 6 {
			t.Fatalf("3→6 at slot %d: %+v", slot, e)
		}
	}
	if e := l3.Edge(a6+k, shardcap.Left); e.Target != a6 || l3.Genesis(6) != l6.Genesis(6) || l3.Genesis(6) == "" {
		t.Fatal("first reference of 3 must be 6's genesis")
	}
	if e := l13.Edge(a6+100, shardcap.Parent); e.State != shardcap.Early || e.Neighbor != 6 {
		t.Fatalf("13→6 %+v", e)
	}
	// Node graphs build for the new chains and the parent's graph gains the
	// new neighbor: local verification with neighbor endpoints, and full
	// verification (the default) executing every shard, the new ones
	// included, each under its own prefix.
	for _, id := range []uint64{3, 6, 13} {
		nb, follow := map[uint64][]string{}, map[uint64]shard.Endpoint{}
		for _, n := range grown.Neighbors(id) {
			nb[n] = []string{fmt.Sprintf("http://127.0.0.1:%d", 9000+n)}
		}
		for _, j := range grown.IDs() {
			if j != id {
				follow[j] = shard.Endpoint{P2P: fmt.Sprintf("/ip4/127.0.0.1/tcp/%d", 7000+j), API: fmt.Sprintf("127.0.0.1:%d", 8000+j)}
			}
		}
		s := mustShard(t, grown, id)
		g, e := shard.GraphYAML(grown, id, s.Members[0].ID, shard.Node{Directory: t.TempDir(), P2P: "/ip4/127.0.0.1/tcp/1", API: "127.0.0.1:2", Verify: shard.VerifyLocal, Neighbors: nb, Trusted: nb})
		if e != nil {
			t.Fatalf("local graph %d: %v", id, e)
		}
		if id == 3 && !strings.Contains(string(g), "127.0.0.1:9006") {
			t.Fatal("parent graph lacks the new neighbor")
		}
		if _, e = shard.GraphYAML(grown, id, s.Members[0].ID, shard.Node{Directory: t.TempDir(), P2P: "/ip4/127.0.0.1/tcp/1", API: "127.0.0.1:2", Neighbors: nb}); e == nil {
			t.Fatalf("full graph %d without follow endpoints", id)
		}
		g, e = shard.GraphYAML(grown, id, s.Members[0].ID, shard.Node{Directory: t.TempDir(), P2P: "/ip4/127.0.0.1/tcp/1", API: "127.0.0.1:2", Follow: follow})
		if e != nil {
			t.Fatalf("full graph %d: %v", id, e)
		}
		for _, j := range grown.IDs() {
			if !strings.Contains(string(g), shard.ShardPrefix(j)+"protocol:") {
				t.Fatalf("full graph %d does not execute shard %d", id, j)
			}
		}
	}
	// The new chain's genesis is the one its neighbors expect.
	cfg, _, e := shard.Identities(grown)
	if e != nil {
		t.Fatal(e)
	}
	g6, e := shard.BuildGenesis(grown, mustShard(t, grown, 6), cfg[6])
	if e != nil {
		t.Fatal(e)
	}
	if env, err := composed.DecodeNeighbor(g6.Neighbor); err != nil || env.ID() != l3.Genesis(6) || g6.Timestamp != grown.GenesisTime+a6*grown.SlotSeconds {
		t.Fatal("shard 6 genesis")
	}
}

// TestAdoptRules: adoption is idempotent, refuses conflicting or unknown
// registrations and never changes the platform.
func TestAdoptRules(t *testing.T) {
	f := newGrowFixture(t, false)
	if _, e := f.create(100, 1, false, 300); e == nil {
		t.Fatal("shard 2 created twice")
	}
	if _, e := f.create(100, 2, true, 300); e != nil {
		t.Fatal(e)
	}
	regs, _ := system.ReadRegistrations(context.Background(), modeltest.Reader(f.state))
	grown, e := shard.Adopt(f.mf, regs)
	if e != nil {
		t.Fatal(e)
	}
	again, e := shard.Adopt(grown, regs)
	if e != nil || !slices.Equal(again.IDs(), grown.IDs()) {
		t.Fatal("adoption not idempotent", e)
	}
	conflict := slices.Clone(regs)
	conflict[0].Activation++
	if _, e = shard.Adopt(grown, conflict); e == nil {
		t.Fatal("conflicting registration adopted")
	}
	if _, e = shard.Adopt(grown, nil); e == nil || !strings.Contains(e.Error(), "not registered") {
		t.Fatal("manifest shard unknown to the root accepted", e)
	}
	bad := slices.Clone(regs)
	bad[0].ID, bad[0].Activation = 8, 300 // parent 4 does not exist
	if _, e = shard.Adopt(f.mf, bad); e == nil {
		t.Fatal("orphan registration adopted")
	}
	// Created shards start empty with the management fees.
	s5 := mustShard(t, grown, 5)
	if len(s5.Allocations) != 0 || s5.Fees != grown.Management.Fees || s5.Initial() {
		t.Fatalf("created shard %+v", s5)
	}
}

func mustShard(t *testing.T, mf *shard.Manifest, id uint64) *shard.Shard {
	t.Helper()
	s, e := mf.Shard(id)
	if e != nil {
		t.Fatal(e)
	}
	return s
}
