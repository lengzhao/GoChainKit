package poa

import (
	"fmt"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

// TestS511UnsupportedOldA100Demo is the S5.11 single-run demo entry (isolated
// branch, not the default protocol): TestS54cUnsupportedOldA100 on 4cc1404
// with the neighbor signer majority set explicitly to 4 of 7 (the fixture
// default is 3). Each shard has 7 members, K = 30, neighbor support 4, root
// finality 5 (BS2P). It reuses runS54c/s54cVerdict and only adds a summary:
//
//	go test ./protocol/composed/poa -run '^TestS511UnsupportedOldA100Demo$' -count=1 -v -timeout 1200s
func TestS511UnsupportedOldA100Demo(t *testing.T) {
	if testing.Short() {
		t.Skip("four 7-member PoA shards")
	}
	p := Proposer(100, 0, 7)
	r := runS54c(t, s54cCase{g1: []int{p}, crashAt: 140, restoreAt: 170, top: 260}, func(sp *neighborSpec) {
		sp.neighborMajority = s54cNeed
	})
	x, n := r.x, r.x.n
	sp := n.spec
	if sp.members != 7 || sp.k != 30 || sp.neighborMajority != 4 || sp.childMajority != 4 || Quorum(sp.members) != 5 {
		t.Fatalf("config members %d K %d neighbor %d child %d root %d", sp.members, sp.k, sp.neighborMajority, sp.childMajority, Quorum(sp.members))
	}
	t.Logf("DEMO config: %d shards x %d members, K %d, neighbor support %d, root child support %d, root finality %d",
		sp.shards, sp.members, sp.k, sp.neighborMajority, sp.childMajority, Quorum(sp.members))
	s54cVerdict(t, r, 260, false)
	if t.Failed() {
		return
	}
	t.Logf("DEMO 1 old A100 lacks support: X signed by %d member(s) < %d, old A100 final %v",
		r.xSigners, s54cNeed, x.final[s4A][100] == r.oldA100)
	t.Logf("DEMO 2 dependent rollback: B130 %s -> %s, C160 %s -> %s",
		short(r.oldB130), short(x.at(s4B, 130)), short(r.oldC160), short(x.at(s4C, 160)))
	t.Logf("DEMO 3 new branch final: A100' %v B130' %v C160' %v | final heights A %d B %d C %d (heads %d/%d/%d)",
		x.final[s4A][100] == x.at(s4A, 100), x.final[s4B][130] == x.at(s4B, 130), x.final[s4C][160] == x.at(s4C, 160),
		x.low(s4A), x.low(s4B), x.low(s4C), x.head(s4A), x.head(s4B), x.head(s4C))
	bal := map[int]uint64{}
	for _, s := range []int{s4A, s4B, s4C, s4D} {
		bal[s] = n.account(s, x.at(s, x.head(s)), n.user.addr).Balance
	}
	t.Logf("DEMO 4 balances: Alice A %d B %d C %d D %d (want 100/7/0/0), x1/x2/y not on canonical chains, supply zero, restart+replay ok",
		bal[s4A], bal[s4B], bal[s4C], bal[s4D])
}

func short(id core.ID) string {
	b := []byte(id)
	if len(b) > 4 {
		b = b[:4]
	}
	return fmt.Sprintf("%x", b)
}
