package poa

import (
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/model/account"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

// S5x placeholder mode with root block-signature finality (BlockVotes):
// missed slots get deterministic placeholders (no producer, no signature, no
// timeout certificate, zero weight); voters send no timeouts.
func placeholderCluster(t *testing.T, n int, cap uint64) *cluster {
	c := newClusterSpec(t, n, 0)
	c.bs2p = true
	c.placeholders, c.phCap = true, cap
	c.voterConfig = func(v *VoterConfig) { v.NoVotes = true }
	c.boot()
	return c
}

// chainOf returns n's canonical chain by height.
func chainOf(t *testing.T, c *cluster, n *clusterNode) map[uint64]composed.Envelope {
	out := map[uint64]composed.Envelope{}
	for id := c.head(n).ID(); ; {
		b := c.block(n, id)
		out[b.Header.Height] = b
		if b.Header.Height == 0 {
			return out
		}
		id = core.ID(string(b.Header.Parent))
	}
}

// checkPlaceholders asserts every placeholder on the chain is unsigned, has
// no timeout certificate, keeps the view, and adds no tally bit; it returns
// the placeholder heights.
func checkPlaceholders(t *testing.T, chain map[uint64]composed.Envelope) []uint64 {
	t.Helper()
	var hs []uint64
	for h := uint64(1); ; h++ {
		b, ok := chain[h]
		if !ok {
			break
		}
		if len(b.Header.Timeout) != 0 {
			t.Fatalf("height %d: timeout certificate in placeholder mode", h)
		}
		if !composed.IsPlaceholder(b) {
			continue
		}
		hs = append(hs, h)
		p := chain[h-1]
		if len(b.Proof) != 0 || b.Header.View != p.Header.View || len(b.Transactions) != 0 {
			t.Fatalf("height %d: placeholder signed, view changed or carries transactions", h)
		}
		pf, _ := BlockVotesState(p)
		f, e := BlockVotesState(b)
		if e != nil {
			t.Fatal(e)
		}
		if f.Vote {
			t.Fatalf("height %d: placeholder votes", h)
		}
		round, _ := Phase(h, len(f.Prepares)*8)
		_ = round
		if f.Round == pf.Round && (popcount(f.Prepares) != popcount(pf.Prepares) || popcount(f.Commits) != popcount(pf.Commits) || !f.Target.equal(pf.Target)) {
			t.Fatalf("height %d: placeholder changed the round's tally or target", h)
		}
	}
	return hs
}

// One member of four absent; its slots (heights ≡ 0 mod 4) are the first
// commit height of every round and the first prepare height of the next, so
// placeholders cross both phase boundaries. Every node builds each
// placeholder itself and all get the same block; finality advances every
// round (3 = quorum of 4 normal signers per phase, rotation never shifts).
func TestPlaceholderCrossesPhasesWithZeroWeight(t *testing.T) {
	c := placeholderCluster(t, 4, 0)
	defer c.close()
	absent := c.nodes[3] // Proposer(h, 0, 4) == 3 for h ≡ 0 mod 4
	c.crash(absent)
	for range 50 {
		c.step()
	}
	_, maxHead, minFinal, _ := c.progress()
	t.Logf("head %d finalized %d", maxHead, minFinal)
	if len(c.heads()) != 1 {
		t.Fatal("members disagree")
	}
	for _, n := range c.nodes[:3] {
		if n.ph.Built == 0 {
			t.Fatalf("m%02d built no placeholder itself", n.index)
		}
	}
	hs := checkPlaceholders(t, chainOf(t, c, c.nodes[0]))
	for _, h := range hs {
		if h%4 != 0 {
			t.Fatalf("placeholder at %d, not an absent slot", h)
		}
	}
	if len(hs) < 10 || minFinal == 0 || minFinal+16 < maxHead {
		t.Fatalf("%d placeholders, finality %d at head %d", len(hs), minFinal, maxHead)
	}
}

// Two consecutive members of seven absent: two consecutive placeholders per
// rotation, five normal signers (= quorum) in every phase: finality every
// round. Under timeout fills the view shift made some online members miss
// the phase (TestBS2PTwoAbsentFinalizesEveryRound needed the synchronous
// decision); placeholders keep the rotation.
func TestPlaceholderConsecutiveAbsence(t *testing.T) {
	c := placeholderCluster(t, 7, 0)
	defer c.close()
	c.crash(c.nodes[2])
	c.crash(c.nodes[3])
	for range 70 {
		c.step()
	}
	_, maxHead, minFinal, _ := c.progress()
	t.Logf("head %d finalized %d", maxHead, minFinal)
	hs := checkPlaceholders(t, chainOf(t, c, c.nodes[0]))
	runs := 0
	for i := 1; i < len(hs); i++ {
		if hs[i] == hs[i-1]+1 {
			runs++
		}
	}
	if runs < 4 || minFinal == 0 || minFinal+2*14 < maxHead {
		t.Fatalf("%d consecutive pairs, finality %d at head %d", runs, minFinal, maxHead)
	}
}

// Three of seven absent: four online is below the quorum, the chain keeps
// its slots with placeholders but finality stops; one member returns,
// catches up through the placeholder chain the others built, and finality
// resumes. The absent members' chains agree afterwards.
func TestPlaceholderStallAndRecovery(t *testing.T) {
	c := placeholderCluster(t, 7, 0)
	defer c.close()
	for range 30 {
		c.step()
	}
	_, _, f0, _ := c.progress()
	for _, i := range []int{1, 2, 3} {
		c.crash(c.nodes[i])
	}
	for range 30 {
		c.step()
	}
	_, head1, f1, _ := c.progress()
	t.Logf("before %d; 3 absent: head %d finalized %d", f0, head1, f1)
	if head1 < 49 {
		t.Fatalf("slots not kept: head %d", head1)
	}
	if f1 > f0+14 {
		t.Fatalf("finality advanced without a quorum: %d -> %d", f0, f1)
	}
	c.start(c.nodes[2])
	for range 42 {
		c.step()
	}
	_, head2, f2, _ := c.progress()
	t.Logf("one returns: head %d finalized %d", head2, f2)
	if f2 <= head1 || f2+2*14 < head2 {
		t.Fatalf("finality did not resume: %d at head %d", f2, head2)
	}
	if len(c.heads()) != 1 {
		t.Fatal("members disagree after recovery")
	}
	checkPlaceholders(t, chainOf(t, c, c.nodes[2]))
}

// Root cap counterexample: with at most 2 consecutive placeholders and three
// consecutive absent members, the third missed slot cannot be filled; the
// chain stops at that height (nothing else may fill it: no timeout
// certificates in this mode) until its own member returns and produces,
// however late, at the slot's fixed timestamp.
func TestPlaceholderCapStallsUntilTheSlotsMemberReturns(t *testing.T) {
	c := placeholderCluster(t, 4, 2)
	defer c.close()
	for _, i := range []int{1, 2, 3} {
		c.crash(c.nodes[i])
	}
	for range 12 {
		c.step()
	}
	head := c.head(c.nodes[0]).Header.Height
	t.Logf("cap 2, 3 consecutive absent: head %d", head)
	if head != 3 { // 1 normal, 2-3 placeholders, 4 would be the third
		t.Fatalf("head %d, want stuck at 3", head)
	}
	c.start(c.nodes[3]) // the member of height 4
	for range 8 {
		c.step()
	}
	h2 := c.head(c.nodes[0]).Header.Height
	t.Logf("height 4's member returns: head %d", h2)

	if h2 <= head {
		t.Fatalf("chain did not resume: %d", h2)
	}
	b4 := chainOf(t, c, c.nodes[0])[4]
	if composed.IsPlaceholder(b4) || string(b4.Header.Producer) != string(c.members[3].ID) {
		t.Fatal("height 4 is not the returning member's normal block")
	}
}

// Fork choice: at an equal score a normal block beats a placeholder (a late
// normal block replaces the placeholder of its slot until a child extends
// the placeholder; the longer chain then wins).
func TestPlaceholderLosesTiesToNormalBlocks(t *testing.T) {
	score := encodeScore(0, 0, 5)
	normal := composed.Envelope{Header: composed.Header{Height: 5, Producer: []byte("m01")}}
	ph := composed.Envelope{Header: composed.Header{Height: 5}}
	c := &Choice{}
	if b, e := c.Prefer(t.Context(), nil, ph, normal, score, score); e != nil || !b {
		t.Fatalf("normal block not preferred over a placeholder: %v %v", b, e)
	}
	if b, e := c.Prefer(t.Context(), nil, normal, ph, score, score); e != nil || b {
		t.Fatalf("placeholder preferred over a normal block: %v %v", b, e)
	}
}

// Placeholders and mandatory cross-shard inbound: the root sends the child a
// transfer every slot, and the child's absent member's slots are
// placeholders. A placeholder's links reference the root at the fixed delay
// like any block, so it must credit those transfers: it executes them, its
// committed state root matches local execution on every member, a member
// that was offline the whole time replays the chain from genesis to the
// same blocks and roots, and the child's balance equals what the root sent
// up to the head's reference point.
func TestPlaceholderCreditsMandatoryInbound(t *testing.T) {
	n := newNeighborNetWith(t, neighborSpec{s5x: true, bs2p: true, placeholders: true, k: nbrK, balances: []uint64{1_000_000, 0}})
	child := n.shards[1]
	absent := child.nodes[1]
	child.crash(absent)
	for range 40 {
		n.transfer()
		n.step()
	}
	m := child.nodes[0]
	chain := chainOf(t, child, m)
	balance := func(node *clusterNode, id core.ID) uint64 {
		r, e := node.store.Snapshot(n.ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		defer r.Close()
		b, e := account.Balance(n.ctx, r, n.user.addr)
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	credited := 0
	var top uint64
	for h := range chain {
		top = max(top, h)
	}
	for h := uint64(1); h <= top; h++ {
		b := chain[h]
		if !composed.IsPlaceholder(b) {
			continue
		}
		r, e := m.store.Snapshot(n.ctx, b.ID())
		if e != nil {
			t.Fatal(e)
		}
		if string(r.Root()) != string(b.Header.StateRoot) {
			t.Fatalf("placeholder %d: committed root differs from local execution", h)
		}
		r.Close()
		if balance(m, b.ID()) > balance(m, chain[h-1].ID()) {
			credited++
		}
	}
	t.Logf("child head %d, placeholders crediting inbound transfers: %d", top, credited)
	if credited < 5 {
		t.Fatalf("only %d placeholders credited inbound transfers", credited)
	}
	// Conservation: the child's balance is what the root committed at or
	// below the head's reference height (each transfer moves 1).
	root := n.shards[0]
	rchain := chainOf(t, root, root.nodes[0])
	ref := top - nbrK
	sent := 0
	for h := uint64(1); h <= ref; h++ {
		sent += len(rchain[h].Transactions)
	}
	if got := balance(m, chain[top].ID()); got != uint64(sent) {
		t.Fatalf("child balance %d, root sent %d up to height %d", got, sent, ref)
	}
	// Replay: the absent member restarts and re-executes everything.
	child.start(absent)
	for range 3 {
		n.step()
	}
	if len(child.heads()) != 1 {
		t.Fatal("replaying member disagrees")
	}
	replayed := chainOf(t, child, absent)
	for h := uint64(1); h <= top; h++ {
		if replayed[h].ID() != chain[h].ID() || string(replayed[h].Header.StateRoot) != string(chain[h].Header.StateRoot) {
			t.Fatalf("replay differs at %d", h)
		}
	}
	if balance(absent, chain[top].ID()) != balance(m, chain[top].ID()) {
		t.Fatal("replayed balance differs")
	}
}
