package poa

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// govNet is a treeNet with stake governance and three stakers funded on
// every shard: a 400, b 300 and c 300 once staked.
type govNet struct {
	*treeNet
	gov     system.GovernanceConfig
	stakers map[string]*user
	nonces  map[string]uint64
}

func newGovNet(t *testing.T, ids []uint64, k uint64, gov system.GovernanceConfig) *govNet {
	g := &govNet{gov: gov, stakers: map[string]*user{}, nonces: map[string]uint64{}}
	var funded []assetcap.Allocation
	for _, name := range []string{"a", "b", "c"} {
		u := xsUser(0, name[0])
		g.stakers[name] = u
		funded = append(funded, assetcap.Allocation{Address: u.addr, Amount: assetcap.Units(1_000)})
	}
	g.treeNet = newTreeNetWith(t, treeSpec{ids: ids, k: k, balance: 1_000, observers: 1, governance: &gov, funded: funded})
	return g
}

// submit pools a governance transaction of staker name on shard.
func (g *govNet) submit(shard uint64, name string, raw account.Transaction) core.Transaction {
	g.t.Helper()
	u := g.stakers[name]
	k := fmt.Sprint(shard, name)
	g.nonces[k]++
	raw.Shard, raw.Nonce, raw.Fee = account.ShardID(shard), g.nonces[k], assetcap.Units(1)
	chain := g.node(shard).p.ExecutionModel().(*account.Engine).Chain()
	if e := raw.Sign(g.ctx, suite.Key(u.key), chain); e != nil {
		g.t.Fatal(e)
	}
	tx, e := account.Wrap(raw, chain)
	if e != nil {
		g.t.Fatal(e)
	}
	g.shards[shard].pool = append(g.shards[shard].pool, tx)
	return tx
}

// rejected re-syncs the nonce of a transaction the pool dropped.
func (g *govNet) rejected(shard uint64, name string, tx core.Transaction) {
	g.t.Helper()
	if h := g.includedAt(shard, tx); h != 0 {
		g.t.Fatalf("%s's transaction included at %d, want rejected", name, h)
	}
	if slices.ContainsFunc(g.shards[shard].pool, func(x core.Transaction) bool { return x.ID() == tx.ID() }) {
		g.t.Fatalf("%s's transaction still pooled", name)
	}
	g.nonces[fmt.Sprint(shard, name)]--
}

func (g *govNet) vote(parent, child, epoch uint64, name string, set []valcap.Member) core.Transaction {
	return g.submit(parent, name, account.Transaction{Kind: account.KindCall, Payload: system.Election.MustCall("Vote", system.VoteArgs{Child: account.ShardID(child), Vote: &system.Vote{Epoch: epoch, Members: set}})})
}

// state reads shard id's state at its head with fn.
func (g *govNet) state(id uint64, fn func(core.StateReader)) {
	g.t.Helper()
	x := g.node(id)
	snap, e := x.store.Snapshot(g.ctx, g.shards[id].head(x).ID())
	if e != nil {
		g.t.Fatal(e)
	}
	defer snap.Close()
	fn(snap)
}

func (g *govNet) issued(parent, child uint64) uint64 {
	var out uint64
	g.state(parent, func(s core.StateReader) {
		var e error
		if out, e = system.IssuedEpoch(g.ctx, s, child); e != nil {
			g.t.Fatal(e)
		}
	})
	return out
}

func (g *govNet) governed(id uint64) shardcap.Governed {
	var out shardcap.Governed
	g.state(id, func(s core.StateReader) {
		var e error
		if out, e = system.ReadGoverned(g.ctx, s); e != nil {
			g.t.Fatal(e)
		}
	})
	return out
}

func (g *govNet) now() uint64 {
	return uint64((g.shards[g.ids[0]].now - clusterGenesis) / clusterSlot)
}

// replacement derives a new member set for shard id: fresh IDs, or the old
// IDs with fresh keys (a key switch), and joins one full node per member.
func (g *govNet) replacement(id uint64, keepIDs bool) ([]valcap.Member, []*clusterNode) {
	c := g.shards[id]
	var set []valcap.Member
	var nodes []*clusterNode
	for i, old := range c.members {
		seed := sha256.Sum256([]byte(fmt.Sprintf("replacement/%d/%d", id, i)))
		key := ed25519.NewKeyFromSeed(seed[:])
		mid := fmt.Sprintf("s%d-new-%d", id, i)
		if keepIDs {
			mid = string(old.ID)
		}
		set = append(set, valcap.Member{ID: core.ID(mid), Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: key[32:]}})
		nodes = append(nodes, c.join(mid, key))
	}
	return set, nodes
}

// recovery stops every member of shard down, lets its parent's stakers vote
// a replacement set once the fault streak is long enough, and checks that
// the empty blocks execute the change, the new members (or keys) sign from
// the activation height on, finality resumes and the neighbors follow.
func recovery(t *testing.T, ids []uint64, down uint64, keepIDs bool) {
	const k = 3
	gov := system.GovernanceConfig{MinStake: assetcap.Units(100), FaultSlots: 6, ActivationDelay: 2*k + 1}
	g := newGovNet(t, ids, k, gov)
	parent := down >> 1
	c := g.shards[down]
	g.steps(2)
	for name, amount := range map[string]uint64{"a": 400, "b": 300, "c": 300} {
		g.submit(parent, name, account.Transaction{Kind: account.KindCall, Payload: system.Election.MustCall("Stake", system.StakeArgs{Amount: assetcap.Units(amount)})})
	}
	g.step()
	g.state(parent, func(s core.StateReader) {
		if _, total, _ := system.ReadStake(g.ctx, s, g.stakers["a"].addr); total != assetcap.Units(1_000) {
			t.Fatalf("total stake %d", total)
		}
	})
	set, joined := g.replacement(down, keepIDs)
	// While the child produces, no vote is accepted.
	early := g.vote(parent, down, 1, "a", set)
	g.step()
	g.rejected(parent, "a", early)

	originals := c.nodes[:len(c.members)]
	for _, x := range originals {
		c.crash(x)
	}
	stop := g.now()
	g.steps(k + int(gov.FaultSlots) + 1)
	g.vote(parent, down, 1, "a", set)
	g.step()
	if e := g.issued(parent, down); e != 0 {
		t.Fatalf("400 of 1,000 issued epoch %d", e)
	}
	dup := g.vote(parent, down, 1, "a", newSetFor(down))
	g.step()
	g.rejected(parent, "a", dup)
	decide := g.vote(parent, down, 1, "b", set)
	g.step()
	if e := g.issued(parent, down); e != 1 {
		t.Fatalf("700 of 1,000 issued epoch %d", e)
	}
	emit := g.includedAt(parent, decide)
	activation := emit + gov.ActivationDelay
	late := g.vote(parent, down, 1, "c", set)
	g.step()
	g.rejected(parent, "c", late)
	g.steps(k)
	if gv := g.governed(down); gv.PendingEpoch != 1 || gv.PendingHeight != activation || shardcap.SetID(gv.Pending) != shardcap.SetID(set) {
		t.Fatalf("shard %d pending %+v, want epoch 1 at %d", down, gv, activation)
	}
	// A transfer from the parent after the switch must still arrive.
	for g.now() < activation+2 {
		g.step()
	}
	tx := g.send(parent, down, 25)
	g.steps(14)

	now := g.now()
	for _, id := range ids {
		want := now
		if id == down {
			want = now - 1
		}
		if h := g.height(id); h+1 < want {
			t.Fatalf("shard %d at %d, slot %d", id, h, now)
		}
	}
	x := joined[0]
	chain := c.canonical(x)
	var signed int
	validProducer := func(h composed.Header) bool {
		return len(h.Producer) == 2 && int(binary.BigEndian.Uint16(h.Producer)) == Proposer(h.Height, 0, len(set))
	}
	for _, v := range chain[stop:] {
		h := v.Header.Height
		if composed.IsEmpty(v) {
			continue
		}
		if h < activation {
			t.Fatalf("shard %d@%d signed during the outage", down, h)
		}
		if !validProducer(v.Header) {
			t.Fatalf("shard %d@%d signed by %s", down, h, v.Header.Producer)
		}
		signed++
	}
	if signed < 8 {
		t.Fatalf("shard %d: %d signed blocks after the switch at %d", down, signed, activation)
	}
	// canonical starts at height 1.
	cv, e := HeaderCommittee(chain[activation-1].Header)
	if e != nil || shardcap.SetID(cv.Announce) != shardcap.SetID(set) {
		t.Fatalf("activation block announces %v (%v)", cv.Announce, e)
	}
	if v, _ := HeaderCommittee(chain[activation].Header); v.Announce != nil {
		t.Fatal("announcement repeated")
	}
	if gv := g.governed(down); gv.Pending != nil || gv.Epoch != 1 || shardcap.SetID(gv.Members) != shardcap.SetID(set) {
		t.Fatalf("shard %d governed %+v", down, gv)
	}
	f, _ := c.checkpoint(x)
	if f.Finalized.Height <= activation {
		t.Fatalf("shard %d finalized %d, switch at %d", down, f.Finalized.Height, activation)
	}
	for _, id := range ids {
		if id == down {
			continue
		}
		hf, _ := g.shards[id].checkpoint(g.node(id))
		if hf.Finalized.Height <= activation {
			t.Fatalf("shard %d finalized %d after shard %d recovered at %d", id, hf.Finalized.Height, down, activation)
		}
	}
	src := g.includedAt(parent, tx)
	if cr := g.credits(down); src == 0 || cr[src+k].amount != 25 {
		t.Fatalf("transfer from %d@%d after the switch: credits %v", parent, src, cr)
	}
	// The old members come back: they follow the chain, never sign again.
	for _, o := range originals {
		c.start(o)
	}
	g.steps(6)
	for _, v := range c.canonical(originals[0])[activation-1:] {
		if !composed.IsEmpty(v) && !validProducer(v.Header) {
			t.Fatalf("old member signed %d", v.Header.Height)
		}
		if keepIDs && !composed.IsEmpty(v) {
			idx := int(binary.BigEndian.Uint16(v.Header.Producer))
			if bytes.Equal(set[idx].Key.Bytes, c.members[idx].Key.Bytes) {
				t.Fatal("key not switched")
			}
		}
	}
	if len(c.heads()) != 1 {
		t.Fatalf("shard %d heads diverge: %v", down, c.heads())
	}
}

func newSetFor(id uint64) []valcap.Member {
	var out []valcap.Member
	for i := range 4 {
		seed := sha256.Sum256([]byte(fmt.Sprintf("other/%d/%d", id, i)))
		key := ed25519.NewKeyFromSeed(seed[:])
		out = append(out, valcap.Member{ID: core.ID(fmt.Sprintf("s%d-other-%d", id, i)), Key: signcap.PublicKey{Algorithm: suite.Algorithm, Bytes: key[32:]}})
	}
	return out
}

// Leaf shard 2 loses all members; root stakers replace them with new ones.
func TestGovernedLeafRecovery(t *testing.T) {
	recovery(t, []uint64{1, 2}, 2, false)
}

// Middle shard 2 loses all members; the same members return with new keys.
// Its child 4 follows the announced keys.
func TestGovernedMiddleKeySwitch(t *testing.T) {
	recovery(t, []uint64{1, 2, 4}, 2, true)
}

// The parent block carrying the deciding votes is orphaned: one root member
// signs it alone while the other three build a branch with more signed
// blocks. After the partition heals the votes execute again on the winning
// branch, and the child takes the change from the canonical parent block
// only, activating relative to it. (The reorg settles within K slots; a
// later one would need linked rollback across shards.)
func TestGovernanceVoteBlockOrphaned(t *testing.T) {
	const k = 8
	gov := system.GovernanceConfig{MinStake: assetcap.Units(100), FaultSlots: 2, ActivationDelay: 12}
	g := newGovNet(t, []uint64{1, 2}, k, gov)
	g.steps(2)
	for name, amount := range map[string]uint64{"a": 400, "b": 300, "c": 300} {
		g.submit(1, name, account.Transaction{Kind: account.KindCall, Payload: system.Election.MustCall("Stake", system.StakeArgs{Amount: assetcap.Units(amount)})})
	}
	g.step()
	set, joined := g.replacement(2, false)
	child := g.shards[2]
	for _, x := range child.nodes[:len(child.members)] {
		child.crash(x)
	}
	g.steps(k + 3)
	root := g.shards[1]
	v := g.now() + 1
	lone := root.nodes[Proposer(v, 0, len(root.members))]
	lone.group = 1
	va := g.vote(1, 2, 1, "a", set)
	vb := g.vote(1, 2, 1, "b", set)
	g.steps(3)
	var majority *clusterNode
	for _, x := range root.nodes {
		if x.group == 0 && x.online {
			majority = x
			break
		}
	}
	read := func(x *clusterNode) uint64 {
		snap, e := x.store.Snapshot(g.ctx, root.head(x).ID())
		if e != nil {
			t.Fatal(e)
		}
		defer snap.Close()
		ep, _ := system.IssuedEpoch(g.ctx, snap, 2)
		return ep
	}
	loneBlock := root.block(lone, root.ancestorAt(lone, v))
	if composed.IsEmpty(loneBlock) || read(lone) != 1 {
		t.Fatalf("the lone member did not decide at %d (issued %d)", v, read(lone))
	}
	if !composed.IsEmpty(root.block(majority, root.ancestorAt(majority, v))) {
		t.Fatal("majority signed the lone member's slot")
	}
	lone.group = 0
	g.steps(2)
	if len(root.heads()) != 1 {
		t.Fatalf("root heads diverge: %v", root.heads())
	}
	if root.ancestorAt(lone, v) == loneBlock.ID() {
		t.Fatal("the lone member's branch won against more signed blocks")
	}
	// Pools may have dropped the votes with the orphaned block: resubmit.
	for _, tx := range []core.Transaction{va, vb} {
		if g.includedAt(1, tx) == 0 && !slices.ContainsFunc(root.pool, func(x core.Transaction) bool { return x.ID() == tx.ID() }) {
			root.pool = append(root.pool, tx)
		}
	}
	g.steps(2)
	w := g.includedAt(1, vb)
	if w == 0 || w == v || g.issued(1, 2) != 1 {
		t.Fatalf("deciding vote at %d (orphaned at %d), issued %d", w, v, g.issued(1, 2))
	}
	activation := w + gov.ActivationDelay
	for g.now() < activation+8 {
		g.step()
	}
	gv := g.governed(2)
	if gv.Epoch != 1 || shardcap.SetID(gv.Members) != shardcap.SetID(set) {
		t.Fatalf("child governed %+v", gv)
	}
	chain := child.canonical(joined[0])
	if cv, _ := HeaderCommittee(chain[activation-1].Header); cv.Announce == nil {
		t.Fatalf("no switch at %d (canonical decision %d, orphaned %d)", activation, w, v)
	}
	if v+gov.ActivationDelay != activation {
		if cv, _ := HeaderCommittee(chain[v+gov.ActivationDelay-1].Header); cv.Announce != nil {
			t.Fatal("the orphaned decision switched the child")
		}
	}
	var signed int
	for _, b := range chain[activation-1:] {
		if !composed.IsEmpty(b) {
			signed++
		}
	}
	if signed < 4 || len(child.heads()) != 1 {
		t.Fatalf("child after the switch: %d signed, heads %v", signed, child.heads())
	}
}
