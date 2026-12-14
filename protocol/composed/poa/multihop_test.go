package poa

import (
	"fmt"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
)

// record reads shard s's record of message (origin, tx) at its height h.
func (n *neighborNet) record(s int, h uint64, origin uint32, tx core.Transaction) (account.TransferRecord, bool) {
	n.t.Helper()
	snap, e := n.shards[s].nodes[0].store.Snapshot(n.ctx, n.atHeight(s, h))
	if e != nil {
		n.t.Fatal(e)
	}
	defer snap.Close()
	var id [shardcap.HashSize]byte
	copy(id[:], tx.ID())
	r, ok, e := account.ReadTransfer(n.ctx, snap, origin, id)
	if e != nil {
		n.t.Fatal(e)
	}
	return r, ok
}

// S6 acceptance on real PoA shards (seven chains of four members, K=30):
// Alice sends 100 from shard 3 at height 100 to herself on shard 6. The
// message travels 3@100 → 1@130 → 0@160 → 2@190 → 6@220 with its original
// identity. Only shard 3 debits and charges; the forwarding blocks carry no
// transactions and leave every balance unchanged; shard 6 raises its fees
// while the transfer is in flight and still credits it in full. Each hop's
// record appears exactly at the scheduled block, and replay agrees.
func TestMultiHopForwarding(t *testing.T) {
	if testing.Short() {
		t.Skip("225 slots on seven PoA shards")
	}
	const k = 30
	n := newNeighborNetWith(t, neighborSpec{k: k, shards: 7, balances: []uint64{50, 50, 50, 1000, 0, 0, 10}, fees: []account.FeeTable{
		{{Transfer: 1, CrossTransfer: 1}},
		{{Transfer: 1, CrossTransfer: 1}},
		{{Transfer: 1, CrossTransfer: 1}},
		{{Transfer: 1, CrossTransfer: 2}},
		{{Transfer: 1, CrossTransfer: 1}},
		{{Transfer: 1, CrossTransfer: 1}},
		{{Transfer: 1, CrossTransfer: 1}, {From: 200, Transfer: 40, CrossTransfer: 40}},
	}})
	alice := n.user.addr
	const genesis = 50*3 + 1000 + 10
	var x core.Transaction
	for slot := uint64(1); slot <= 225; slot++ {
		if slot == 100 {
			x = n.submit(3, xfer(3, 6, 1, 100, 2, alice))
		}
		n.step()
		n.conserved(genesis, alice)
	}
	if got := n.includedAt(3, x, 225); got != 100 {
		t.Fatalf("included at 3@%d", got)
	}
	hops, e := n.layouts[3].Hops(3, 6, 100)
	if e != nil || fmt.Sprint(hops) != "[{3 100} {1 130} {0 160} {2 190} {6 220}]" {
		t.Fatalf("schedule %v %v", hops, e)
	}
	roles := []account.TransferRole{account.TransferSent, account.TransferForwarded, account.TransferForwarded, account.TransferForwarded, account.TransferCredited}
	for i, hop := range hops {
		s, h := int(hop.Shard), hop.Slot // every shard activates at slot 0
		if _, ok := n.record(s, h-1, 3, x); ok {
			t.Fatalf("shard %d recorded the message before height %d", s, h)
		}
		r, ok := n.record(s, h, 3, x)
		want := account.TransferRecord{Role: roles[i], Dst: 6, Slot: h, Amount: 100}
		if i+1 < len(hops) {
			want.NextHop = hops[i+1].Shard
		}
		if !ok || r != want {
			t.Fatalf("shard %d@%d record %+v, want %+v", s, h, r, want)
		}
		if i > 0 && i+1 < len(hops) {
			if b := n.shards[s].block(n.shards[s].nodes[0], n.atHeight(s, h)); len(b.Transactions) != 0 {
				t.Fatalf("forwarding block %d@%d carries %d transactions", s, h, len(b.Transactions))
			}
		}
	}
	bal := func(s int, h uint64) uint64 { return n.account(s, n.atHeight(s, h), alice).Balance }
	for _, s := range []int{0, 1, 2} {
		for _, h := range []uint64{99, 130, 160, 190, 225} {
			if got := bal(s, h); got != 50 {
				t.Fatalf("intermediate shard %d@%d balance %d", s, h, got)
			}
		}
	}
	if bal(3, 99) != 1000 || bal(3, 100) != 898 || bal(3, 225) != 898 {
		t.Fatalf("origin balances %d/%d/%d: one debit of 100 + 2", bal(3, 99), bal(3, 100), bal(3, 225))
	}
	if bal(6, 219) != 10 || bal(6, 220) != 110 || n.account(6, n.atHeight(6, 220), alice).Nonce != 0 {
		t.Fatalf("destination balances %d/%d", bal(6, 219), bal(6, 220))
	}
	for s, want := range map[int]account.Supply{3: {Out: 100, Burned: 2}, 1: {Out: 100, In: 100}, 0: {Out: 100, In: 100}, 2: {Out: 100, In: 100}, 6: {In: 100}, 4: {}, 5: {}} {
		if got := n.supply(s, n.atHeight(s, 225)); got != want {
			t.Fatalf("shard %d supply %+v, want %+v", s, got, want)
		}
	}
	for s := range 7 {
		if heads := n.shards[s].heads(); len(heads) != 1 {
			t.Fatalf("shard %d members disagree: %d heads", s, len(heads))
		}
	}
	n.replay(0, 225)
	n.replay(6, 225)
}

// Reorg correction of the per-hop records: on the tree B–A, B–C (B = 0) A
// sends 40 at A100 to C, a two-hop route A@100 → B@130 → C@160. After each
// hop recorded it, A replaces A100 by a fill block without the transfer. B
// and C roll back and rebuild; every record of the message disappears with
// the balances and supply it moved, and the chains equal a full replay.
func TestForwardRecordsFollowRollback(t *testing.T) {
	if testing.Short() {
		t.Skip("200 slots on three PoA shards")
	}
	const k = 30
	n := newNeighborNetWith(t, neighborSpec{k: k, shards: 3, balances: []uint64{5, 100, 0}, fees: []account.FeeTable{
		{{Transfer: 1, CrossTransfer: 1}},
		{{Transfer: 2, CrossTransfer: 2}},
		{{Transfer: 1, CrossTransfer: 1}},
	}})
	alice := n.user.addr
	A := n.shards[shardA]
	var x core.Transaction
	for slot := uint64(1); slot <= 200; slot++ {
		switch slot {
		case 95:
			A.mute = true // A100 must stay replaceable
		case 100:
			x = n.submit(shardA, xfer(shardA, shardC, 1, 40, 2, alice))
		}
		n.step()
		if slot == 161 {
			for _, hop := range []struct {
				s    int
				h    uint64
				role account.TransferRole
			}{{shardA, 100, account.TransferSent}, {shardB, 130, account.TransferForwarded}, {shardC, 160, account.TransferCredited}} {
				if r, ok := n.record(hop.s, hop.h, shardA, x); !ok || r.Role != hop.role || r.Slot != hop.h {
					t.Fatalf("before the reorg shard %d@%d: %+v %v", hop.s, hop.h, r, ok)
				}
			}
			if n.account(shardC, n.atHeight(shardC, 160), alice).Balance != 40 {
				t.Fatal("C160 did not credit the transfer")
			}
			if fill := n.replace(shardA, 100); len(fill.Transactions) != 0 {
				t.Fatal("fill block carries transactions")
			}
			A.mute = false
		}
		n.conserved(105, alice)
	}
	for s, c := range n.shards {
		if heads := c.heads(); len(heads) != 1 {
			t.Fatalf("shard %d members disagree: %v", s, heads)
		}
		if _, ok := n.record(s, 200, shardA, x); ok {
			t.Fatalf("shard %d still records the replaced transfer", s)
		}
		if f := n.supply(s, n.atHeight(s, 200)); f != (account.Supply{}) {
			t.Fatalf("shard %d supply %+v", s, f)
		}
	}
	for s, want := range map[int]uint64{shardB: 5, shardA: 100, shardC: 0} {
		if got := n.account(s, n.atHeight(s, 200), alice).Balance; got != want {
			t.Fatalf("shard %d balance %d, want %d", s, got, want)
		}
	}
	for s := range n.shards {
		n.replay(s, 200)
	}
}
