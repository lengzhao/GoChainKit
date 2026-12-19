package poa

import (
	"slices"
	"testing"

	"github.com/lengzhao/GoChainKit/model/system"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
)

// S4 acceptance (development-plan.md): cross-shard transfers between two
// neighbor shards are credited by the destination's block exactly K slots
// later, from its neighbor input alone — no claim, relay or second
// signature — also when that block has no transactions.

// account reads addr on shard s at block id of its first member.
func (n *neighborNet) account(s int, id core.ID, addr assetcap.Address) account.Account {
	n.t.Helper()
	snap, e := n.shards[s].nodes[0].store.Snapshot(n.ctx, id)
	if e != nil {
		n.t.Fatal(e)
	}
	defer snap.Close()
	a, e := account.ReadAccount(n.ctx, snap, addr)
	if e != nil {
		n.t.Fatal(e)
	}
	return a
}

// supply reads shard s's cumulative supply flow at block id.
func (n *neighborNet) supply(s int, id core.ID) system.Supply {
	n.t.Helper()
	snap, e := n.shards[s].nodes[0].store.Snapshot(n.ctx, id)
	if e != nil {
		n.t.Fatal(e)
	}
	defer snap.Close()
	f, e := account.ReadSupply(n.ctx, snap)
	if e != nil {
		n.t.Fatal(e)
	}
	return f
}

// conserved checks Σ balances + Σ burned + Σ out − Σ in = Σ genesis over the
// heads of both shards, which stand at the same slot: in-flight transfers
// are counted by out − in.
func (n *neighborNet) conserved(genesis uint64, addrs ...assetcap.Address) {
	n.t.Helper()
	var total, in uint64
	for s := range 2 {
		head := n.atHeight(s, n.shards[s].head(n.shards[s].nodes[0]).Header.Height)
		for _, a := range addrs {
			total += u64(n.account(s, head, a).Balance)
		}
		f := n.supply(s, head)
		total += u64(f.Burned) + u64(f.Out)
		in += u64(f.In)
	}
	if total-in != genesis {
		n.t.Fatalf("supply not conserved: %d ≠ %d", total-in, genesis)
	}
}

// replay rebuilds shard s up to height top on a fresh member whose neighbor
// data comes only from the archive (offline): every block must import with
// identical execution, so the head ID — which commits the state root — is
// the same.
func (n *neighborNet) replay(s int, top uint64) {
	n.t.Helper()
	c := n.shards[s]
	if e := n.open_[s].Close(); e != nil {
		n.t.Fatal(e)
	}
	refs := c.refs
	c.refs = n.open(s, false)
	defer func() { c.refs = refs }()
	fresh := &clusterNode{index: 0, dir: n.t.TempDir()}
	c.start(fresh)
	defer fresh.store.Stop(n.ctx)
	for h := uint64(1); h <= top; h++ {
		b, e := c.nodes[0].store.Block(n.ctx, n.atHeight(s, h))
		if e != nil {
			n.t.Fatal(e)
		}
		if e = c.deliver(fresh, b); e != nil {
			n.t.Fatalf("offline replay of shard %d@%d: %v", s, h, e)
		}
	}
	if head, _ := fresh.store.Head(n.ctx); head != n.atHeight(s, top) {
		n.t.Fatalf("offline replay of shard %d ends at %x, want %x", s, head, n.atHeight(s, top))
	}
}

// includedAt is the height of shard s's canonical block carrying tx, 0 when
// none up to top does.
func (n *neighborNet) includedAt(s int, tx core.Transaction, top uint64) uint64 {
	for h := uint64(1); h <= top; h++ {
		b, e := n.shards[s].nodes[0].store.Block(n.ctx, n.atHeight(s, h))
		if e != nil {
			n.t.Fatal(e)
		}
		txs, e := n.shards[s].nodes[0].p.Transactions(b)
		if e != nil {
			n.t.Fatal(e)
		}
		if slices.ContainsFunc(txs, func(t core.Transaction) bool { return t.ID() == tx.ID() }) {
			return h
		}
	}
	return 0
}

func xfer(shard, dst uint64, nonce, amount, fee uint64, to assetcap.Address) account.Transaction {
	return account.Transaction{Kind: account.KindCall, Shard: account.ShardID(shard + 1), Nonce: nonce, Fee: assetcap.Units(fee), Payload: system.CrossShard.MustCall("Transfer", system.TransferArgs{DstShard: dst + 1, To: to, Amount: assetcap.Units(amount)})}
}

func local(shard uint64, nonce, amount, fee uint64, to assetcap.Address) account.Transaction {
	return account.Transaction{Kind: account.KindTransfer, Shard: account.ShardID(shard + 1), Nonce: nonce, Fee: assetcap.Units(fee), Payload: &account.TransferPayload{To: to, Amount: assetcap.Units(amount)}}
}

// K=30: Alice (one key, one address on both chains: 100 on A, 7 on B) sends
// 30 to herself from A100. B129 has not credited it, the empty block B130
// credits all of it, B131 does not credit it again. A's nonce alone moves;
// fees are each chain's own and charged only by the sender's chain.
func TestNeighborCreditAfterK(t *testing.T) {
	if testing.Short() {
		t.Skip("150 slots on two PoA shards")
	}
	const k = 30
	n := newNeighborNetWith(t, neighborSpec{k: k, balances: [2]uint64{100, 7}, fees: [2]account.FeeTable{
		{{Transfer: assetcap.Units(2), CrossTransfer: assetcap.Units(2)}},
		{{Transfer: assetcap.Units(5), CrossTransfer: assetcap.Units(5)}},
	}})
	alice, bob := n.user.addr, xsUser(1, 'b').addr
	var x1, low, x2, x3, spend core.Transaction
	for slot := uint64(1); slot <= 150; slot++ {
		switch slot {
		case 100:
			x1 = n.submit(0, xfer(0, 1, 1, 30, 2, alice))
			low = n.submit(1, local(1, 1, 1, 2, bob)) // below B's minimum 5
		case 110:
			x2 = n.submit(1, xfer(1, 0, 1, 1, 5, alice)) // B→A: 1 + fee 5 of 7
		case 115:
			x3 = n.submit(0, xfer(0, 1, 2, 20, 2, alice))
		case 131:
			// 40 + 5 exceeds B's 31 until A115's 20 arrives at B145, where
			// the credit executes before the block's own transactions.
			spend = n.submit(1, local(1, 2, 40, 5, bob))
		case 127:
			n.shards[1].crash(n.shards[1].nodes[3])
		case 133:
			n.shards[1].start(n.shards[1].nodes[3])
		}
		n.step()
		n.conserved(107, alice, bob)
	}
	for name, at := range map[string]struct {
		s    int
		tx   core.Transaction
		want uint64
	}{"x1": {0, x1, 100}, "x2": {1, x2, 110}, "x3": {0, x3, 115}, "spend": {1, spend, 145}, "low fee": {1, low, 0}} {
		if got := n.includedAt(at.s, at.tx, 150); got != at.want {
			t.Fatalf("%s included at %d, want %d", name, got, at.want)
		}
	}
	a, b := func(h uint64) account.Account { return n.account(0, n.atHeight(0, h), alice) }, func(h uint64) account.Account { return n.account(1, n.atHeight(1, h), alice) }
	if got := a(100); got.Balance != assetcap.Units(68) || got.Nonce != 1 {
		t.Fatalf("A100: %+v, want 68/1", got)
	}
	for h, want := range map[uint64]uint64{100: 7, 110: 1, 129: 1, 130: 31, 131: 31, 144: 31, 145: 6} {
		if got := b(h); got.Balance != assetcap.Units(want) {
			t.Fatalf("B%d balance %d, want %d", h, got.Balance, want)
		}
	}
	if b(130).Nonce != 1 || b(145).Nonce != 2 {
		t.Fatalf("B nonces %d/%d: credits must not move them", b(130).Nonce, b(145).Nonce)
	}
	if got := n.account(1, n.atHeight(1, 145), bob).Balance; got != assetcap.Units(40) {
		t.Fatalf("Bob on B: %d", got)
	}
	// B→A arrives at A140 the same way.
	if a(139).Balance != assetcap.Units(46) || a(140).Balance != assetcap.Units(47) || a(140).Nonce != 2 {
		t.Fatalf("A139/A140: %+v %+v", a(139), a(140))
	}
	b130 := n.shards[1].block(n.shards[1].nodes[0], n.atHeight(1, 130))
	if len(b130.Transactions) != 0 {
		t.Fatalf("B130 carries %d transactions, want an empty block", len(b130.Transactions))
	}
	// Each chain charged its own fees once: A 2+2, B 5+5.
	if f := n.supply(0, n.atHeight(0, 150)); f.Burned != assetcap.Units(4) || f.Out != assetcap.Units(50) || f.In != assetcap.Units(1) {
		t.Fatalf("A supply %+v", f)
	}
	if f := n.supply(1, n.atHeight(1, 150)); f.Burned != assetcap.Units(10) || f.Out != assetcap.Units(1) || f.In != assetcap.Units(50) {
		t.Fatalf("B supply %+v", f)
	}
	// The member that crashed before B130 and recovered by importing agrees
	// with normal production; so does an offline replay of both chains.
	for s := range 2 {
		heads := n.shards[s].heads()
		if len(heads) != 1 {
			t.Fatalf("shard %d members disagree: %d heads", s, len(heads))
		}
	}
	n.replay(1, 150)
	n.replay(0, 150)
}

// Fee tables are per chain and versioned by height: B raises its minimum
// from 5 to 9 at height 20. A transaction paying 5 is accepted before and
// dropped after the change; a transfer A sent before the change is credited
// in full after it (nothing is charged in flight); replay of B's history
// charges each block the fees of its own height.
func TestNeighborFeesByHeight(t *testing.T) {
	n := newNeighborNetWith(t, neighborSpec{k: nbrK, balances: [2]uint64{100, 10}, fees: [2]account.FeeTable{
		{{CrossTransfer: assetcap.Units(2)}},
		{{Transfer: assetcap.Units(5)}, {From: 20, Transfer: assetcap.Units(9)}},
	}})
	alice, bob := n.user.addr, xsUser(1, 'b').addr
	var t1, t2, x, t3 core.Transaction
	for slot := uint64(1); slot <= 25; slot++ {
		switch slot {
		case 10:
			t1 = n.submit(1, local(1, 1, 1, 5, bob))
		case 15:
			t2 = n.submit(1, local(1, 2, 3, 5, bob)) // waits for funds past the change
		case 18:
			x = n.submit(0, xfer(0, 1, 1, 50, 2, alice))
		case 22:
			t3 = n.submit(1, local(1, 2, 3, 9, bob))
		}
		n.step()
		n.conserved(110, alice, bob)
	}
	for name, at := range map[string]struct {
		s    int
		tx   core.Transaction
		want uint64
	}{"t1": {1, t1, 10}, "x": {0, x, 18}, "t2": {1, t2, 0}, "t3": {1, t3, 22}} {
		if got := n.includedAt(at.s, at.tx, 25); got != at.want {
			t.Fatalf("%s included at %d, want %d", name, got, at.want)
		}
	}
	for h, want := range map[uint64]uint64{10: 4, 20: 4, 21: 54, 22: 42} {
		if got := n.account(1, n.atHeight(1, h), alice); got.Balance != assetcap.Units(want) {
			t.Fatalf("B%d: %+v, want balance %d", h, got, want)
		}
	}
	if f := n.supply(1, n.atHeight(1, 25)); f.Burned != assetcap.Units(14) || f.In != assetcap.Units(50) {
		t.Fatalf("B supply %+v", f)
	}
	n.replay(1, 25)
}

// u64 narrows a test amount; fixtures stay below 2^64.
func u64(a assetcap.Amount) uint64 {
	v, ok := a.Uint64()
	if !ok {
		panic("test amount above 2^64")
	}
	return v
}
