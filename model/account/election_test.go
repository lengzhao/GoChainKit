package account

import (
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/model/system"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// at runs txs as the block of local slot h produced by member (nil: empty).
func (c *govChain) at(h uint64, producer []byte, txs ...core.Transaction) {
	c.t.Helper()
	c.env.block.Slot, c.env.height = h, h
	c.env.block.Producer, c.env.block.Empty = producer, producer == nil
	c.ok(txs...)
}

func (c *govChain) term(n uint64) (system.TermSnapshot, bool) {
	c.t.Helper()
	s, ok, err := system.ReadTerm(context.Background(), c.state, n)
	if err != nil {
		c.t.Fatal(err)
	}
	return s, ok
}

func (c *govChain) governed() shardcap.Governed {
	c.t.Helper()
	g, err := system.ReadGoverned(context.Background(), c.state)
	if err != nil {
		c.t.Fatal(err)
	}
	return g
}

func names(rs []system.Ranked) []string {
	var out []string
	for _, r := range rs {
		out = append(out, string(r.Member.ID))
	}
	return out
}

func sameNames(t *testing.T, what string, got []system.Ranked, want ...string) {
	t.Helper()
	g := names(got)
	if len(g) != len(want) {
		t.Fatalf("%s = %v, want %v", what, g, want)
	}
	for i := range g {
		if g[i] != want[i] {
			t.Fatalf("%s = %v, want %v", what, g, want)
		}
	}
}

// The midpoint block locks the next term from the state after the previous
// slot: changes executed in it, and anything later, count from term n+2. The
// locked set takes over exactly at the term boundary.
func TestTermLockAtMidpoint(t *testing.T) {
	cfg := system.ElectionConfig{TermSlots: 10, Seats: 2, MinSelfStake: u(100)}
	c := electEngine(t, 2, &cfg, "a", "b", "c", "d", "v")
	c.at(1, []byte("g"), c.tx("a", registerTx("a", 100)), c.tx("b", registerTx("b", 100)), c.tx("c", registerTx("c", 100)), c.tx("d", registerTx("d", 100)))
	c.at(2, []byte("g"), c.tx("a", delegateTx(c.addr("a"), 200)), c.tx("b", delegateTx(c.addr("b"), 100)), c.tx("c", delegateTx(c.addr("c"), 100)))
	c.at(3, []byte("g"), c.tx("d", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Resign", struct{}{})}))
	// Slot 4 is the last before the midpoint: v's delegation to c counts.
	c.at(4, []byte("g"), c.tx("v", delegateTx(c.addr("c"), 50)))
	if _, ok := c.term(1); ok {
		t.Fatal("term 1 locked before the midpoint")
	}
	// Executed in the midpoint block itself: after the lock.
	c.at(5, []byte("g"), c.tx("v", delegateTx(c.addr("b"), 500)))
	s, ok := c.term(1)
	if !ok || s.Status != system.TermElected || s.LockedAt != 5 || s.Start != 10 || s.Epoch != 1 {
		t.Fatalf("term 1 %+v", s)
	}
	sameNames(t, "members", s.Members, "node-a", "node-c")

	eq(t, "c weight", s.Members[1].Stake, u(250))

	// Unbonding after the lock does not rewrite the set.
	c.at(6, []byte("g"), c.tx("a", unbondTx(c.addr("a"), u(2_000_000))))
	c.at(9, []byte("g"))
	if g := c.governed(); g.Pending == nil || g.PendingHeight != 10 || g.Members != nil {
		t.Fatalf("before the boundary %+v", g)
	}
	c.at(10, []byte("node-a"))
	g := c.governed()
	if g.Pending != nil || g.Epoch != 1 || len(g.Members) != 2 || g.Members[0].ID != "node-a" {
		t.Fatalf("after the boundary %+v", g)
	}
	// Term 2 sees b's later stake and a's withdrawal.
	c.at(15, []byte("node-a"))
	s, _ = c.term(2)
	sameNames(t, "term 2", s.Members, "node-b", "node-c")
	c.conserved()
}

// Too few eligible candidates keep the current set.
func TestTermInsufficient(t *testing.T) {
	cfg := system.ElectionConfig{TermSlots: 10, Seats: 2, MinSelfStake: u(100)}
	c := electEngine(t, 2, &cfg, "a")
	c.at(1, nil, c.tx("a", registerTx("a", 100)))
	c.at(5, nil)
	s, _ := c.term(1)
	if s.Status != system.TermInsufficient || len(s.Members) != 0 {
		t.Fatalf("%+v", s)
	}
	c.at(10, nil)
	if g := c.governed(); g.Members != nil || g.Pending != nil {
		t.Fatalf("set changed: %+v", g)
	}
}

// A term is driven by local height, even when every block after
// registration is empty and no signature can finalize the midpoint.
func TestTermSwitchOnEmptyBlocksWithoutFinality(t *testing.T) {
	cfg := system.ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(100)}
	c := electEngine(t, 2, &cfg, "a")
	c.at(1, []byte("genesis"), c.tx("a", registerTx("a", 100)))
	for h := uint64(2); h <= 9; h++ {
		c.at(h, nil)
	}
	g := c.governed()
	if g.PendingHeight != 10 || len(g.Members) != 0 {
		t.Fatalf("premature activation: %+v", g)
	}
	if epoch, ms := g.At(10); epoch != 1 || len(ms) != 1 || ms[0].ID != "node-a" {
		t.Fatalf("wrong next signers %+v", g)
	}
	c.at(10, nil)
	g = c.governed()
	if g.Epoch != 1 || len(g.Members) != 1 || g.Pending != nil {
		t.Fatalf("switch failed: %+v", g)
	}
	c.env = c.env.with(members(1, 2, 1, shardcap.MemberChange{Epoch: 2, Activation: 18, Members: newSet("parent", 1)}))
	if _, err := c.run(0); err == nil {
		t.Fatal("parent roster accepted")
	}
}

func TestServingMemberBondUntilReplacement(t *testing.T) {
	cfg := system.ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(100)}
	c := electEngine(t, 2, &cfg, "a", "b")
	c.at(1, []byte("genesis"), c.tx("a", registerTx("a", 100)))
	c.at(5, nil)
	c.at(6, []byte("genesis"), c.tx("a", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Resign", struct{}{})}))
	leave := func() Transaction { return unbondTx(c.addr("a"), u(1000000)) }
	c.refused(c.tx("a", leave()), "retain registration bond")
	c.at(10, []byte("node-a"))
	c.at(15, []byte("node-a"))
	c.at(20, []byte("node-a"))
	c.refused(c.tx("a", leave()), "retain registration bond")
	eq(t, "still bonded", c.vault("a").Balance, u(100))
	c.at(22, []byte("node-a"), c.tx("b", registerTx("b", 100)))
	c.at(25, nil)
	c.at(30, []byte("node-b"), c.tx("a", leave()))
	c.at(35, nil)
	c.at(40, []byte("node-b"), c.tx("a", redeemTx(c.addr("a"), 1)))
	eq(t, "released", c.vault("a").Balance, u(0))
}

// All vault shares participate in each reward and missed-slot deduction.
func TestPerSlotPenaltyAndReelection(t *testing.T) {
	cfg := system.ElectionConfig{TermSlots: 20, Seats: 1, MinSelfStake: u(100), Reward: u(100), AbsencePPM: 100000}
	c := electEngine(t, 2, &cfg, "a", "b", "v")
	a := c.addr("a")
	c.at(1, []byte("g"), c.tx("a", registerTx("a", 100)), c.tx("b", registerTx("b", 100)))
	c.at(2, []byte("g"), c.tx("v", delegateTx(a, 900)), c.tx("b", delegateTx(c.addr("b"), 300)))
	c.at(3, []byte("g"), c.tx("v", unbondTx(a, u(5000000))))
	c.at(10, nil)
	c.at(20, []byte("node-a"))
	eq(t, "reward", c.vault("a").Balance, u(1100))
	c.at(21, nil)
	eq(t, "one loss", c.vault("a").Balance, u(990))
	c.at(22, nil)
	eq(t, "two losses", c.vault("a").Balance, u(891))
	eq(t, "pending shares", c.holding("a", "v").Tickets[0].Value, u(445))
	c.at(23, nil)
	eq(t, "floor loss", c.vault("a").Balance, u(802))
	c.at(24, nil)
	c.at(30, nil)
	s, _ := c.term(2)
	sameNames(t, "new winner", s.Members, "node-b")
	if c.governed().Members[0].ID != "node-a" {
		t.Fatal("replaced before boundary")
	}
	c.at(40, []byte("node-b"))
	if c.governed().Members[0].ID != "node-b" {
		t.Fatal("no automatic switch")
	}
	c.conserved()
}

// Executing the same block on the same parent state gives the same writes:
// replay on restart or another branch neither repeats nor skips a penalty.
func TestDutyReplay(t *testing.T) {
	cfg := system.ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(5_000), Reward: u(1000), AbsencePPM: 100000}
	c := electEngine(t, 2, &cfg, "a")
	c.at(1, nil, c.tx("a", registerTx("a", 5_000)))
	c.at(5, nil)
	c.at(10, nil)
	c.at(11, nil)
	parent := c.state
	c.env.block.Slot, c.env.block.Producer, c.env.block.Empty = 12, nil, true
	first, err := c.e.ExecuteInContext(context.Background(), parent, nil, c.env)
	if err != nil {
		t.Fatal(err)
	}
	second, err := c.e.ExecuteInContext(context.Background(), parent, nil, c.env)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Writes) != len(second.Writes) {
		t.Fatal("replay differs")
	}
	for k, v := range first.Writes {
		if string(second.Writes[k]) != string(v) {
			t.Fatalf("replay differs at %q", k)
		}
	}
	c.conserved()
}
