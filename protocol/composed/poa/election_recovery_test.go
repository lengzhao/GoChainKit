package poa

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	signcap "github.com/lengzhao/GoChainKit/cap/signer"
	valcap "github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	suite "github.com/lengzhao/GoChainKit/keystore/ed25519"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/model/system"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

type electionNet struct {
	*treeNet
	stakers map[string]*user
	nonces  map[string]uint64
}

func newElectionNet(t *testing.T, ids []uint64, k uint64, cfg system.ElectionConfig) *electionNet {
	g := &electionNet{stakers: map[string]*user{}, nonces: map[string]uint64{}}
	var funded []assetcap.Allocation
	for _, name := range []string{"a", "b", "c", "d"} {
		u := xsUser(0, name[0])
		g.stakers[name] = u
		funded = append(funded, assetcap.Allocation{Address: u.addr, Amount: assetcap.Units(1_000)})
	}
	g.treeNet = newTreeNetWith(t, treeSpec{ids: ids, k: k, balance: 1_000, observers: 1, election: &cfg, funded: funded})
	return g
}

// submit pools an election transaction of staker name on shard.
func (g *electionNet) submit(shard uint64, name string, raw account.Transaction) core.Transaction {
	g.t.Helper()
	u := g.stakers[name]
	k := fmt.Sprint(shard, name)
	g.nonces[k]++
	raw.Shard, raw.Nonce, raw.MaxFee = account.ShardID(shard), g.nonces[k], assetcap.Units(raw.GasLimit)
	chain := g.node(shard).p.ExecutionModel().(*account.Engine).Chain()
	if v, ok := raw.Native(); ok {
		raw.Allowance = v.Principal()
	}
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

// state reads shard id's state at its head with fn.
func (g *electionNet) state(id uint64, fn func(core.StateReader)) {
	g.t.Helper()
	x := g.node(id)
	snap, e := x.store.Snapshot(g.ctx, g.shards[id].head(x).ID())
	if e != nil {
		g.t.Fatal(e)
	}
	defer snap.Close()
	fn(snap)
}

func (g *electionNet) governed(id uint64) shardcap.Governed {
	var out shardcap.Governed
	g.state(id, func(s core.StateReader) {
		var e error
		if out, e = system.ReadGoverned(g.ctx, s); e != nil {
			g.t.Fatal(e)
		}
	})
	return out
}

func (g *electionNet) now() uint64 {
	return uint64((g.shards[g.ids[0]].now - clusterGenesis) / clusterSlot)
}

// replacement derives a new member set for shard id: fresh IDs, or the old
// IDs with fresh keys (a key switch), and joins one full node per member.
func (g *electionNet) replacement(id uint64, keepIDs bool) ([]valcap.Member, []*clusterNode) {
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

func recovery(t *testing.T, ids []uint64, down uint64, keepIDs bool) {
	const k = 3
	const activation = 24
	g := newElectionNet(t, ids, k, system.ElectionConfig{TermSlots: activation, Seats: 4, MinSelfStake: assetcap.Units(100)})
	parent := down >> 1
	c := g.shards[down]
	g.steps(2)
	set, joined := g.replacement(down, keepIDs)
	originals := c.nodes[:len(c.members)]
	for _, x := range originals {
		c.crash(x)
	}
	stop := g.now()
	// All old signers are offline before any registration. The parent
	// submits four independent registrations, then a delegation.
	for i, m := range set {
		name := string(rune('a' + i))
		raw := account.Transaction{Shard: account.ShardID(parent), Nonce: 1, PublicKey: g.stakers[name].key[32:], Call: system.Election.MustCall("Register", system.CandidatePayload{ToShard: account.ShardID(down), Stake: assetcap.Units(100), Candidate: &system.Candidate{Member: m}})}
		call, _ := raw.Native()
		if err := call.SignCandidate(g.ctx, suite.Key(joined[i].priv), g.node(parent).p.ExecutionModel().(*account.Engine).Chain(), suite.Verifier{}); err != nil {
			t.Fatal(err)
		}
		payload, err := call.Encode()
		if err != nil {
			t.Fatal(err)
		}
		raw.Call = payload
		g.submit(parent, name, raw)
	}
	g.step()
	g.submit(parent, "a", account.Transaction{Call: system.Election.MustCall("Delegate", system.DelegatePayload{ToShard: account.ShardID(down), Candidate: g.stakers["a"].addr, Amount: assetcap.Units(25)})})
	g.steps(11)
	gv := g.governed(down)
	if gv.PendingEpoch != 1 || gv.PendingHeight != activation || len(gv.Pending) != 4 || gv.Pending[0].ID != set[0].ID {
		t.Fatalf("shard %d pending %+v", down, gv)
	}
	for _, m := range set {
		if !slices.ContainsFunc(gv.Pending, func(v valcap.Member) bool { return m.ID == v.ID && bytes.Equal(m.Key.Bytes, v.Key.Bytes) }) {
			t.Fatalf("missing candidate %s", m.ID)
		}
	}
	set = gv.Pending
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
		if composed.IsPlaceholder(v) {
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
	if gv := g.governed(down); gv.Epoch != 1 || shardcap.SetID(gv.Members) != shardcap.SetID(set) {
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
		if !composed.IsPlaceholder(v) && !validProducer(v.Header) {
			t.Fatalf("old member signed %d", v.Header.Height)
		}
		if keepIDs && !composed.IsPlaceholder(v) {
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

// Leaf shard 2 loses all members; new members register through the root.
func TestGovernedLeafRecovery(t *testing.T) {
	recovery(t, []uint64{1, 2}, 2, false)
}

// Middle shard 2 loses all members; the same members return with new keys.
// Its child 4 follows the announced keys.
func TestGovernedMiddleKeySwitch(t *testing.T) {
	recovery(t, []uint64{1, 2, 4}, 2, true)
}
