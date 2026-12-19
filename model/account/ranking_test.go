package account

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/system"
)

// Compare the bounded contract index against an independent full ranking.
func (c *electionChain) checkRanking() []system.Ranked {
	t := c.t
	t.Helper()
	ctx := context.Background()
	result, err := c.e.Election(ctx, c.state)
	if err != nil {
		t.Fatal(err)
	}
	snapshot := result.(system.ElectionView)
	n := int(snapshot.Config.Seats)
	var want []system.Ranked
	for _, candidate := range snapshot.Candidates {
		if candidate.Resigned == 0 && !candidate.Effective.IsZero() {
			want = append(want, system.Ranked{Candidate: candidate.Address, Member: candidate.Member, Stake: candidate.Effective})
		}
	}
	slices.SortFunc(want, func(a, b system.Ranked) int {
		if a.Stake != b.Stake {
			return b.Stake.Cmp(a.Stake)
		}
		return bytes.Compare(a.Candidate[:], b.Candidate[:])
	})
	want = want[:min(len(want), 2*n)]
	rows, err := system.ReadRanking(ctx, c.state)
	if err != nil || !reflect.DeepEqual(rows, want) {
		t.Fatalf("ranking %v want %v: %v", names(rows), names(want), err)
	}
	k := min(n, len(rows))
	if !reflect.DeepEqual(rows[:k], snapshot.TopN) || !reflect.DeepEqual(rows[k:], snapshot.Reserves) {
		t.Fatal("top and reserves don't match index")
	}
	top, err := c.e.ReadSystem(ctx, c.state, system.Election.Address(), "GetTopN", 0)
	if err != nil || !reflect.DeepEqual(top, snapshot.TopN) {
		t.Fatalf("GetTopN: %v %v", top, err)
	}
	return rows
}

func TestLiveRankingAndReserves(t *testing.T) {
	c := electEngine(t, 2, &system.ElectionConfig{TermSlots: 11, Seats: 2, MinSelfStake: u(100)}, "a", "b", "c", "d", "e", "f", "v")
	producer := []byte("genesis")
	var txs []core.Transaction
	for _, name := range []string{"f", "e", "d", "c", "b", "a"} {
		txs = append(txs, c.tx(name, registerTx(name, 100)))
	}
	c.at(1, producer, txs...)
	c.checkRanking() // all tied, including the 2N cutoff
	txs = nil
	for i, name := range []string{"a", "b", "c", "d", "e", "f"} {
		txs = append(txs, c.tx(name, delegateTx(c.addr(name), uint64(600-100*i))))
	}
	c.at(2, producer, txs...)
	sameNames(t, "first 2N", c.checkRanking(), "node-a", "node-b", "node-c", "node-d")
	old := c.state
	c.at(3, producer, c.tx("v", delegateTx(c.addr("f"), 800)))
	sameNames(t, "outside to first", c.checkRanking(), "node-f", "node-a", "node-b", "node-c")
	c.at(4, producer, c.tx("a", unbondTx(c.addr("a"), u(1_500_000))))
	sameNames(t, "demoted within reserves", c.checkRanking(), "node-f", "node-b", "node-a", "node-c")
	c.at(5, producer, c.tx("v", unbondTx(c.addr("f"), u(8_000_000))))
	sameNames(t, "outside refills", c.checkRanking(), "node-b", "node-a", "node-c", "node-d")
	locked, ok := c.term(1)
	if !ok || locked.Start != 11 || locked.LockedAt != 5 {
		t.Fatal(locked)
	}
	sameNames(t, "locked before withdrawal", locked.Members, "node-f", "node-b")
	c.at(6, producer, c.tx("b", Transaction{Kind: KindCall, Payload: system.Election.MustCall("Resign", struct{}{})}))
	sameNames(t, "resignation", c.checkRanking(), "node-a", "node-c", "node-d", "node-e")
	c.at(11, []byte("node-f"))
	if g := c.governed(); len(g.Members) != 2 || g.Members[0].ID != "node-f" || g.Members[1].ID != "node-b" {
		t.Fatal(g)
	}
	now, _ := c.term(1)
	if !reflect.DeepEqual(locked, now) {
		t.Fatal("locked term changed")
	}
	past, err := system.ReadRanking(context.Background(), old)
	if err != nil {
		t.Fatal(err)
	}
	sameNames(t, "historical ranking", past, "node-a", "node-b", "node-c", "node-d")
	c.conserved()
}
