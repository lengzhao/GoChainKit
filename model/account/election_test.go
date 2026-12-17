package account

import (
	"context"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

var testRewards = ElectionRewards{
	Reward:      u(1_000),
	DutyDecay:   assetcap.Ratio{Num: 95, Den: 100},
	DutyRecover: 100,
	Penalties:   []Penalty{{Streak: 2, Ratio: assetcap.Ratio{Num: 1, Den: 10}}, {Streak: 4, Ratio: assetcap.Ratio{Num: 1, Den: 5}}},
}

// at runs txs as the block of local slot h produced by member (nil: empty).
func (c *govChain) at(h uint64, producer []byte, txs ...core.Transaction) {
	c.t.Helper()
	c.env.block.Slot, c.env.height = h, h
	c.env.block.Producer, c.env.block.Empty = producer, producer == nil
	c.ok(txs...)
}

func (c *govChain) term(n uint64) (TermSnapshot, bool) {
	c.t.Helper()
	s, ok, err := ReadTerm(context.Background(), c.state, n)
	if err != nil {
		c.t.Fatal(err)
	}
	return s, ok
}

func (c *govChain) governed() shardcap.Governed {
	c.t.Helper()
	g, err := ReadGoverned(context.Background(), c.state)
	if err != nil {
		c.t.Fatal(err)
	}
	return g
}

func names(rs []Ranked) []string {
	var out []string
	for _, r := range rs {
		out = append(out, string(r.Member.ID))
	}
	return out
}

func sameNames(t *testing.T, what string, got []Ranked, want ...string) {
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
	cfg := ElectionConfig{TermSlots: 10, Seats: 2, MinSelfStake: u(100)}
	c := electEngine(t, 2, &cfg, "a", "b", "c", "d", "v")
	c.at(1, []byte("g"), c.tx("a", registerTx("a", 300)), c.tx("b", registerTx("b", 200)), c.tx("c", registerTx("c", 200)))
	// d's self-stake drops below the minimum by unbonding: never eligible.
	c.at(2, []byte("g"), c.tx("d", registerTx("d", 900)))
	c.at(3, []byte("g"), c.tx("d", unbondTx(c.addr("d"), u(8_500_000))))
	// Slot 4 is the last before the midpoint: v's delegation to c counts.
	c.at(4, []byte("g"), c.tx("v", delegateTx(c.addr("c"), 50)))
	if _, ok := c.term(1); ok {
		t.Fatal("term 1 locked before the midpoint")
	}
	// Executed in the midpoint block itself: after the lock.
	c.at(5, []byte("g"), c.tx("v", delegateTx(c.addr("b"), 500)))
	s, ok := c.term(1)
	if !ok || s.Status != TermElected || s.LockedAt != 5 || s.Start != 10 || s.Epoch != 1 {
		t.Fatalf("term 1 %+v", s)
	}
	sameNames(t, "members", s.Members, "node-a", "node-c")
	sameNames(t, "reserves", s.Reserves, "node-b")
	eq(t, "c weight", s.Members[1].Weight, u(250))

	// Unbonding after the lock does not rewrite the set.
	c.at(6, []byte("g"), c.tx("a", unbondTx(c.addr("a"), u(3_000_000))))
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
	cfg := ElectionConfig{TermSlots: 10, Seats: 2, MinSelfStake: u(100)}
	c := electEngine(t, 2, &cfg, "a")
	c.at(1, nil, c.tx("a", registerTx("a", 300)))
	c.at(5, nil)
	s, _ := c.term(1)
	if s.Status != TermInsufficient || len(s.Reserves) != 1 {
		t.Fatalf("%+v", s)
	}
	c.at(10, nil)
	if g := c.governed(); g.Members != nil || g.Pending != nil {
		t.Fatalf("set changed: %+v", g)
	}
}

// A parent's emergency change pending at the lock defers the election.
func TestTermDeferredByEmergency(t *testing.T) {
	cfg := ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(100)}
	c := electEngine(t, 2, &cfg, "a")
	c.at(1, nil, c.tx("a", registerTx("a", 300)))
	c.state[shardcap.PendingKey] = shardcap.EncodePending(1, 50, newSet("parent", 2))
	c.at(5, nil)
	if s, _ := c.term(1); s.Status != TermDeferred || len(s.Members) != 1 {
		t.Fatalf("%+v", s)
	}
}

// Rewards go to the producer's vault; empty blocks in a member's slots
// lower its duty factor and, per run of absences, take each tier once from
// the whole vault, pending withdrawals included.
func TestDutyRewardsAndPenalties(t *testing.T) {
	cfg := ElectionConfig{TermSlots: 10, Seats: 2, MinSelfStake: u(100), Rewards: testRewards}
	c := electEngine(t, 2, &cfg, "a", "b", "v")
	a := c.addr("a")
	c.at(1, nil, c.tx("a", registerTx("a", 10_000)), c.tx("b", registerTx("b", 5_000)))
	c.at(2, nil, c.tx("v", delegateTx(a, 10_000)))
	c.at(3, nil, c.tx("v", unbondTx(a, u(50_000_000)))) // half of v's shares pending
	c.at(5, nil)
	c.at(10, []byte("node-a")) // term 1: members a, b; slot h goes to member (h−1) mod 2
	eq(t, "rewarded a", c.vault("a").Balance, u(21_000))
	// h=11 belongs to b (index 0 is a: (11−1)%2 = 0 → a). Check the schedule.
	if i := proposerIndex(11, 0, 2); i != 0 {
		t.Fatalf("index %d", i)
	}
	// a misses 11, 13, 15, 17 (its slots) while b produces 12, 14, 16.
	c.at(11, nil)
	d, _ := ReadDuty(context.Background(), c.state, a)
	if d.Factor != 9_500 || d.Streak != 1 || d.RunStart != 11 {
		t.Fatalf("duty after one absence %+v", d)
	}
	c.at(12, []byte("node-b"))
	c.at(13, nil) // streak 2: 10% of 21,000
	eq(t, "after tier 1", c.vault("a").Balance, u(18_900))
	c.at(14, []byte("node-b"))
	c.at(15, nil) // streak 3: nothing new
	eq(t, "no repeat", c.vault("a").Balance, u(18_900))
	c.at(16, []byte("node-b"))
	c.at(17, nil) // streak 4: 20% of 18,900
	eq(t, "after tier 2", c.vault("a").Balance, u(15_120))
	d, _ = ReadDuty(context.Background(), c.state, a)
	if d.Factor != 8_144 || d.Streak != 4 || d.Tiers != 3 {
		t.Fatalf("duty %+v", d)
	}
	ev, ok, err := ReadPenalty(context.Background(), c.state, a, 11, 1)
	if err != nil || !ok || ev.Amount.Cmp(u(3_780)) != 0 || ev.Term != 1 {
		t.Fatalf("penalty event %+v %v %v", ev, ok, err)
	}
	// A normal block ends the run and recovers 1 point; no refund.
	c.at(19, []byte("node-a"))
	d, _ = ReadDuty(context.Background(), c.state, a)
	if d.Factor != 8_244 || d.Streak != 0 || d.Tiers != 0 {
		t.Fatalf("duty after recovery %+v", d)
	}
	eq(t, "rewarded again", c.vault("a").Balance, u(16_120))
	// v's pending half bore its share of every change: worth half of B·(T share).
	h := c.holding("a", "v")
	eq(t, "ticket value", h.Tickets[0].Value, u(4_030))
	eq(t, "b rewarded", c.vault("b").Balance, u(8_000))
	// Term 2 is locked at 15 with a's lowered duty: W = floor(V·F/D).
	s, _ := c.term(2)
	for _, r := range s.Members {
		if r.Candidate == a {
			w, _ := assetcap.MulDiv(r.Stake, u(r.Duty), u(DutyBase))
			eq(t, "weight", r.Weight, w)
			if r.Duty != 9_025 {
				t.Fatalf("duty at lock %d", r.Duty)
			}
		}
	}
	c.conserved()
}

// Executing the same block on the same parent state gives the same writes:
// replay on restart or another branch neither repeats nor skips a penalty.
func TestDutyReplay(t *testing.T) {
	cfg := ElectionConfig{TermSlots: 10, Seats: 1, MinSelfStake: u(100), Rewards: testRewards}
	c := electEngine(t, 2, &cfg, "a")
	c.at(1, nil, c.tx("a", registerTx("a", 10_000)))
	c.at(5, nil)
	c.at(10, nil)
	c.at(11, nil) // streak 2 → penalty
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
