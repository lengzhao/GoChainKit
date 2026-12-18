package account

import (
	"context"
	"strings"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// xRegister sends name's registration from src to shard dst and returns the
// envelope the source block emitted.
func xRegister(t *testing.T, src *govChain, name, member string, bond uint64, dst uint64) shardcap.Envelope {
	t.Helper()
	raw := registerTx(member, bond)
	raw.DstShard = ShardID(dst)
	ms, err := src.e.OutboundEnvelopes(src.ok(src.tx(name, raw)))
	if err != nil || len(ms) != 1 || ms[0].Kind != shardcap.KindCandidate || ms[0].Dst != dst {
		t.Fatalf("registration envelopes %+v %v", ms, err)
	}
	return ms[0]
}

// emptyAt runs the empty block of local slot h carrying credits.
func (c *govChain) emptyAt(h uint64, credits ...shardcap.Envelope) {
	c.t.Helper()
	c.env = c.env.with(credits...)
	c.at(h, nil)
	c.env = c.env.with()
}

func (c *govChain) result(m shardcap.Envelope) StakeResult {
	c.t.Helper()
	r, ok, err := ReadStakeResult(context.Background(), c.state, m.ID())
	if err != nil || !ok {
		c.t.Fatalf("no result for %x: %v", m.ID(), err)
	}
	return r
}

// A new shard whose genesis members never sign produces only empty blocks.
// Accounts of its parent register and vote across the edge; the empty
// blocks execute those messages, lock the first term at the midpoint (after
// one insufficient term) and switch to the elected set at the term boundary.
// Failed registrations return the bond to the sender's balance on the new
// shard; replays invalidate the block.
func TestCrossShardRegistrationBootstrapsEmptyShard(t *testing.T) {
	ctx := context.Background()
	cfg := ElectionConfig{TermSlots: 10, Seats: 2, MinSelfStake: u(100), Reward: u(1), AbsencePPM: 100_000}
	parent := electEngine(t, 1, &cfg, "a", "b", "c", "d")
	child := electEngine(t, 2, &cfg) // no genesis allocation

	// Term 1 (locked at h=5): one registration only → insufficient.
	ra := xRegister(t, parent, "a", "a", 100, 2)
	eq(t, "a on parent", parent.balance("a"), u(fund-101))
	child.emptyAt(1, ra)
	if r := child.result(ra); r.Status != StakeRegistered || r.Candidate != parent.addr("a") {
		t.Fatalf("registration result %+v", r)
	}
	for h := uint64(2); h <= 5; h++ {
		child.emptyAt(h)
	}
	if s, ok := child.term(1); !ok || s.Status != TermInsufficient {
		t.Fatalf("term 1 = %+v %v", s, ok)
	}

	// Failures credit the bond: wrong amount, duplicate member ID, a second
	// registration of the same account. Good registration b and a vote.
	wrong := xRegister(t, parent, "c", "c", 99, 2)
	dupID := xRegister(t, parent, "d", "a", 100, 2)
	again := xRegister(t, parent, "a", "a2", 100, 2)
	rb := xRegister(t, parent, "b", "b", 100, 2)
	vote := delegateTx(parent.addr("b"), 50)
	vote.DstShard = ShardID(2)
	vb, _ := parent.e.OutboundEnvelopes(parent.ok(parent.tx("c", vote)))
	child.emptyAt(6, wrong, dupID)
	child.emptyAt(7, again, rb, vb[0])
	for _, m := range []shardcap.Envelope{wrong, dupID, again} {
		if r := child.result(m); r.Status != StakeCredited || r.Reason == "" {
			t.Fatalf("failed registration %+v", r)
		}
	}
	eq(t, "c credited", child.balanceOf(parent.addr("c")), u(99))
	eq(t, "d credited", child.balanceOf(parent.addr("d")), u(100))
	eq(t, "a credited", child.balanceOf(parent.addr("a")), u(100))
	if r := child.result(rb); r.Status != StakeRegistered {
		t.Fatalf("b %+v", r)
	}
	cands, _ := ReadCandidates(ctx, child.state)
	if len(cands) != 2 {
		t.Fatalf("candidates %d", len(cands))
	}

	// Replaying a consumed registration invalidates the block.
	child.env = child.env.with(rb)
	child.env.block.Slot, child.env.height, child.env.block.Empty = 8, 8, true
	if _, err := child.run(0); err == nil || !strings.Contains(err.Error(), "already consumed") {
		t.Fatalf("replay: %v", err)
	}
	child.env = child.env.with()

	for h := uint64(8); h <= 14; h++ {
		child.emptyAt(h)
	}
	if g := child.governed(); len(g.Members) != 0 || g.Pending != nil {
		t.Fatalf("term 1 changed the genesis set: %+v", g)
	}
	// Term 2 locked at h=15 from both candidates; b ranks first (vote).
	child.emptyAt(15)
	s, ok := child.term(2)
	if !ok || s.Status != TermElected || s.Start != 20 {
		t.Fatalf("term 2 = %+v %v", s, ok)
	}
	sameNames(t, "term 2", s.Members, "node-b", "node-a")
	for h := uint64(16); h <= 19; h++ {
		child.emptyAt(h)
	}
	if g := child.governed(); len(g.Members) != 0 {
		t.Fatalf("early switch %+v", g)
	}
	child.emptyAt(20) // the elected set's first slot passes empty: absence penalty
	g := child.governed()
	if g.Epoch != 1 || len(g.Members) != 2 || g.Members[0].ID != "node-b" {
		t.Fatalf("switch %+v", g)
	}
	// h=21 belongs to member index (21-1)%2 = 0 → node-b signs a normal block.
	before := child.vaultOf(parent.addr("b")).Balance
	child.at(21, []byte("node-b"))
	after := child.vaultOf(parent.addr("b")).Balance
	want, _ := before.Add(u(1))
	eq(t, "reward", after, want)

	// Platform conservation across both shards.
	var total assetcap.Amount
	for _, c := range []*govChain{parent, child} {
		s, _ := ReadSupply(ctx, c.state)
		vt, _ := ReadVaultTotal(ctx, c.state)
		f, _ := ReadElectionFlow(ctx, c.state)
		total, _ = assetcap.Sum(total, vt, s.Burned, s.Out, f.Slashed)
		total, _ = total.Sub(s.In)
		total, _ = total.Sub(f.Rewarded)
	}
	for _, n := range []string{"a", "b", "c", "d"} {
		total, _ = assetcap.Sum(total, parent.balance(n), child.balanceOf(parent.addr(n)))
	}
	eq(t, "platform supply", total, u(4*fund))
}

func (c *govChain) vaultOf(a assetcap.Address) Vault {
	c.t.Helper()
	v, err := ReadVault(context.Background(), c.state, a)
	if err != nil {
		c.t.Fatal(err)
	}
	return v
}

// Registrations travel to direct neighbors only, need the shape of a local
// one and are refused at the pool when the route does not exist.
func TestCrossShardRegistrationShape(t *testing.T) {
	cfg := ElectionConfig{TermSlots: 10, Seats: 2, MinSelfStake: u(100)}
	parent := electEngine(t, 1, &cfg, "a")
	raw := registerTx("a", 100)
	raw.DstShard = ShardID(4)
	parent.refused(parent.tx("a", raw), "not a neighbor")

	raw = registerTx("a", 100)
	raw.DstShard = ShardID(1)
	raw.Nonce, raw.Fee = 1, u(1)
	if _, err := sign(parent.e, parent.keys["a"], raw); err == nil {
		t.Fatal("registration to its own shard accepted")
	}

	// A source without elections still sends; the target decides.
	plain := electEngine(t, 1, nil, "a")
	raw = registerTx("a", 100)
	raw.DstShard = ShardID(2)
	if _, err := plain.run(0, plain.tx("a", raw)); err != nil {
		t.Fatal(err)
	}

	// A target without elections credits the bond back.
	off := electEngine(t, 2, nil)
	m := xRegister(t, parent, "a", "a", 100, 2)
	off.emptyAt(1, m)
	if r := off.result(m); r.Status != StakeCredited || !strings.Contains(r.Reason, "not enabled") {
		t.Fatalf("result %+v", r)
	}

	// The payload round-trips and rejects a zero bond.
	p := shardcap.Registration{From: [32]byte{1}, Amount: u(5), Member: memberOf("x")}
	got, err := shardcap.DecodeRegistration(p.Encode())
	if err != nil || got.From != p.From || got.Amount != p.Amount || got.Member.ID != p.Member.ID {
		t.Fatalf("round trip %+v %v", got, err)
	}
	p.Amount = assetcap.Amount{}
	if _, err := shardcap.DecodeRegistration(p.Encode()); err == nil {
		t.Fatal("zero bond decoded")
	}
	_ = core.ID("")
}
