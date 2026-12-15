package neighbor

// S5.9 declaration counting on one neighbor's header chain (synthetic
// headers: the signer, epoch and claim are what the verifier would have
// extracted from a verified, signed header).

import (
	"fmt"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

type dchain struct {
	t *testing.T
	c *chain
}

func newDChain(t *testing.T) *dchain {
	return &dchain{t: t, c: newChain(Header{Shard: 1, ID: "g"})}
}

// add appends a header named id on parent; signer "" is a placeholder.
func (d *dchain) add(id, parent core.ID, signer core.ID, epoch uint32, claim uint64, claimID core.ID) error {
	p := d.c.headers[parent]
	h := Header{Shard: 1, ID: id, Parent: parent, Height: p.Height + 1, Signer: signer, Epoch: epoch, Claim: claim, ClaimID: claimID,
		Score: shardcap.NeighborScore{Height: p.Height + 1}}
	_, e := d.c.add(h)
	return e
}

func (d *dchain) must(id, parent core.ID, signer core.ID, epoch uint32, claim uint64, claimID core.ID) {
	d.t.Helper()
	if e := d.add(id, parent, signer, epoch, claim, claimID); e != nil {
		d.t.Fatal(e)
	}
}

// line builds g ← b1 ← … ← bn (unsigned, no claims) and returns the IDs.
func (d *dchain) line(prefix string, from core.ID, n int) []core.ID {
	ids := []core.ID{from}
	for i := 1; i <= n; i++ {
		id := core.ID(fmt.Sprintf("%s%d", prefix, i))
		d.must(id, ids[i-1], "", 0, 0, "")
		ids = append(ids, id)
	}
	return ids
}

func (d *dchain) top(need int) uint64 {
	h, ok := d.c.declaredTop(need, 0)
	if !ok {
		return 0
	}
	return h.Height
}

func TestDeclaredNeedsFourDistinctSameEpochSigners(t *testing.T) {
	d := newDChain(t)
	b := d.line("b", "g", 5)
	// 2 forgers declare b5's parent b4; 2 honest declare b2.
	d.must("s1", b[5], "f1", 0, 4, b[4])
	d.must("s2", "s1", "f2", 0, 4, b[4])
	d.must("s3", "s2", "h1", 0, 2, b[2])
	if got := d.top(4); got != 0 {
		t.Fatalf("3 signers declared %d", got)
	}
	// a duplicate signer and a placeholder add nothing
	d.must("s4", "s3", "f1", 0, 5, b[5])
	d.must("s5", "s4", "", 0, 0, "")
	if got := d.top(4); got != 0 {
		t.Fatalf("duplicate signer / placeholder declared %d", got)
	}
	// a 4th distinct signer declaring an older height: claims at different
	// heights merge on their common prefix; the top is the 4th-highest of
	// the signers' best claims {5,4,2,1} = 1
	d.must("s6", "s5", "h2", 0, 1, b[1])
	if got := d.top(4); got != 1 {
		t.Fatalf("claims {5,4,2,1}: top %d, want 1", got)
	}
	d.must("s7", "s6", "h2", 0, 3, b[3]) // same signer, higher claim
	if got := d.top(4); got != 2 {
		t.Fatalf("claims {5,4,2,3}: top %d, want 2", got)
	}
	// the 2 forgers alone never reach their claimed b4/b5
	if got := d.top(4); got >= 4 {
		t.Fatalf("forged claims counted: %d", got)
	}
}

func TestDeclaredRejectsOffChainAndSelfClaims(t *testing.T) {
	d := newDChain(t)
	b := d.line("b", "g", 4)
	x := d.line("x", b[2], 2) // side fork x1,x2 on b2
	// same height, different hash: claim x1 (height 3) from the b branch
	if e := d.add("c1", b[4], "m1", 0, 3, x[1]); e == nil {
		t.Fatal("claim of a side block at the same height accepted")
	}
	// a claim naming the header itself or a descendant
	if e := d.add("c2", b[4], "m1", 0, 5, "c2"); e == nil {
		t.Fatal("self claim accepted")
	}
	// an unknown block
	if e := d.add("c3", b[4], "m1", 0, 2, "nope"); e == nil {
		t.Fatal("claim of an unknown block accepted")
	}
}

func TestDeclaredNeverSplicesForks(t *testing.T) {
	d := newDChain(t)
	b := d.line("b", "g", 3)
	// two signers declare b3 on fork P, two on fork Q; canonical is longest
	d.must("p1", b[3], "m1", 0, 3, b[3])
	d.must("p2", "p1", "m2", 0, 3, b[3])
	d.must("q1", b[3], "m3", 0, 3, b[3])
	d.must("q2", "q1", "m4", 0, 3, b[3])
	if got := d.top(4); got != 0 {
		t.Fatalf("claims of two forks pooled: %d", got)
	}
	d.must("q3", "q2", "m1", 0, 3, b[3])
	d.must("q4", "q3", "m2", 0, 3, b[3])
	if got := d.top(4); got != 3 {
		t.Fatalf("four signers on one branch: %d, want 3", got)
	}
}

func TestDeclaredNeverPoolsEpochs(t *testing.T) {
	d := newDChain(t)
	b := d.line("b", "g", 4)
	// old epoch 0: two signers; new epoch 1: two signers, same claim
	d.must("e1", b[4], "o1", 0, 4, b[4])
	d.must("e2", "e1", "o2", 0, 4, b[4])
	d.must("e3", "e2", "n1", 1, 4, b[4])
	d.must("e4", "e3", "n2", 1, 4, b[4])
	if got := d.top(4); got != 0 {
		t.Fatalf("epochs pooled: %d", got)
	}
	// two more new-epoch signers: the new epoch covers the old tail
	d.must("e5", "e4", "n3", 1, 4, b[4])
	d.must("e6", "e5", "n4", 1, 4, b[4])
	if got := d.top(4); got != 4 {
		t.Fatalf("new epoch covering the old tail: %d, want 4", got)
	}
}
