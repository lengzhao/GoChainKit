package poa

import (
	"bytes"
	"errors"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"testing"
)

// shardMembers is the shard size of the cluster scenarios: 21 (the platform
// target) normally, 7 under the race detector, which checks concurrency rather
// than scale. Fault counts derive from it: f = ⌊(n-1)/3⌋ tolerated faults.
var shardMembers = 21

func init() {
	if raceEnabled {
		shardMembers = 7
	}
}

func tolerated() int { return (shardMembers - 1) / 3 }

func logProgress(t *testing.T, c *cluster, label string) (uint64, uint64, uint64, uint64) {
	t.Helper()
	a, b, x, y := c.progress()
	t.Logf("%-28s head %d..%d finalized %d..%d", label, a, b, x, y)
	return a, b, x, y
}

// T-FN-1: 21 members, duplicate delivery of every block and vote. Finality
// follows the head by at most two blocks on every node.
func TestClusterFinalityFollowsHead(t *testing.T) {
	t.Parallel()
	c := newCluster(t, shardMembers)
	defer c.close()
	c.steps(3)
	for range 40 {
		c.step()
		minHead, maxHead, minFinal, _ := c.progress()
		if minHead != maxHead || maxHead < 3 || minFinal+2 < maxHead {
			t.Fatalf("finality lags: head %d..%d finalized %d", minHead, maxHead, minFinal)
		}
	}
	if len(c.heads()) != 1 {
		t.Fatal("nodes disagree on head")
	}
	logProgress(t, c, "normal 43 slots")
}

// T-FN-2 / T-FN-3: with 6 members down blocks and finality continue; with 7
// down finality stalls while blocks continue; once they recover finality
// catches up with the head.
func TestClusterFinalityQuorumLoss(t *testing.T) {
	t.Parallel()
	c := newCluster(t, shardMembers)
	defer c.close()
	c.steps(5)
	f := tolerated()
	// f down (6 of 21), spread over the rotation: each offline proposer's
	// height is filled after one timeout (consensus.md §8). Consecutive
	// offline proposers raise the view one backoff step each.
	var down []*clusterNode
	for i := range f {
		down = append(down, c.nodes[3*i+2])
	}
	for _, n := range down {
		c.crash(n)
	}
	_, h0, f0, _ := logProgress(t, c, "f down")
	c.steps(2 * shardMembers)
	minHead, maxHead, minFinal, _ := logProgress(t, c, "after 2n slots, f down")
	// Every height gets a block: offline proposers' heights are filled under
	// timeout certificates, so 2n slots still add close to 2n heights.
	if want := uint64(2*shardMembers - 2*f); maxHead < h0+want || minFinal <= f0+want-5 || minFinal+2 < minHead {
		t.Fatal("blocks and finality must continue with n-f members")
	}
	if c.fills() == 0 {
		t.Fatal("no fill block for an offline proposer")
	}
	down = append(down, c.nodes[shardMembers-1])
	c.crash(down[f]) // f+1 down (7 of 21)
	_, h1, f1, _ := c.progress()
	c.steps(2 * shardMembers)
	_, maxHead, minFinal, maxFinal := logProgress(t, c, "after 2n slots, f+1 down")
	// Without a quorum no timeout certificate forms: the chain stops at the
	// first height of an offline proposer instead of skipping it.
	if maxHead > h1+uint64(shardMembers) {
		t.Fatalf("heights advanced past an offline proposer without quorum: %d → %d", h1, maxHead)
	}
	if maxFinal > f1+1 || minFinal < f1 {
		t.Fatalf("finality advanced without quorum: %d → %d", f1, maxFinal)
	}
	for _, n := range down { // restart from disk
		c.start(n)
	}
	c.steps(6)
	minHead, maxHead, minFinal, _ = logProgress(t, c, "f+1 restarted, 6 slots")
	if want := uint64((c.now - clusterGenesis) / clusterSlot); maxHead != want {
		t.Fatalf("restarted chain did not catch up with the slot clock: head %d, slot %d", maxHead, want)
	}
	if minHead != maxHead || minFinal+2 < maxHead || minFinal <= maxFinal {
		t.Fatalf("finality did not catch up: head %d finalized %d", maxHead, minFinal)
	}
}

// T-FN-6: an 11/10 partition finalizes nothing on either side; after the
// partition heals all nodes converge on one chain, nothing finalized is
// reverted and finality resumes.
func TestClusterPartitionHeals(t *testing.T) {
	t.Parallel()
	c := newCluster(t, shardMembers)
	defer c.close()
	c.steps(6)
	_, _, _, f0 := logProgress(t, c, "before partition")
	for _, n := range c.nodes[shardMembers/2+1:] { // 11/10 for 21
		n.group = 1
	}
	c.steps(30)
	_, _, _, f1 := logProgress(t, c, "partitioned 30 slots")
	if f1 > f0+1 {
		t.Fatalf("a minority side finalized during the partition: %d → %d", f0, f1)
	}
	if len(c.heads()) < 2 {
		t.Fatal("partition sides should diverge")
	}
	for _, n := range c.nodes {
		n.group = 0
	}
	c.steps(6)
	minHead, maxHead, minFinal, _ := logProgress(t, c, "healed 6 slots")
	if len(c.heads()) != 1 || minHead != maxHead {
		t.Fatal("nodes did not converge after healing")
	}
	if minFinal <= f1 || minFinal+2 < maxHead {
		t.Fatalf("finality did not resume: finalized %d head %d", minFinal, maxHead)
	}
}

// Conflicting blocks: a Byzantine leader signs two blocks for one slot and
// shows each to half of the members, and six Byzantine members vote for
// both. Honest members never vote twice, the equivocating votes yield
// evidence, no conflicting checkpoint is finalized and the chain recovers.
func TestClusterEquivocationIsContained(t *testing.T) {
	t.Parallel()
	c := newCluster(t, shardMembers)
	defer c.close()
	c.steps(5)
	_, _, _, f0 := c.progress()
	c.now += clusterSlot
	head := c.head(c.nodes[0])
	evil := c.nodes[Proposer(head.Header.Height+1, head.Header.View, shardMembers)]
	a := c.forge(evil, false)
	b := c.forge(evil, true)
	if a.ID() == b.ID() {
		t.Fatal("forged blocks identical")
	}
	for i, n := range c.nodes {
		first, second := a, b
		if i%2 == 1 {
			first, second = b, a
		}
		if e := c.deliver(n, first); e != nil {
			t.Fatal(e)
		}
		c.vote() // honest members vote for what they saw first
		if e := c.deliver(n, second); e != nil {
			t.Fatal(e)
		}
	}
	f := tolerated()
	byzantine := c.nodes[:f]
	if evil.index >= f {
		byzantine = append(c.nodes[:f-1:f-1], evil)
	}
	c.doubleVote(byzantine, a, b)
	c.vote()
	c.check()
	c.steps(8)
	minHead, maxHead, minFinal, _ := logProgress(t, c, "after equivocation")
	if len(c.heads()) != 1 || minFinal <= f0+3 || minFinal+2 < maxHead || minHead != maxHead {
		t.Fatal("chain did not recover finality after equivocation")
	}
	for _, n := range c.nodes {
		if n.index == evil.index {
			continue
		}
		found := false
		for _, ev := range n.voter.Evidence() {
			found = found || ev.Kind == "double"
		}
		if !found {
			t.Fatalf("m%02d did not record double-vote evidence", n.index)
		}
	}
}

// forge makes leader sign a block on its head for its next position without
// its slot guard, as a Byzantine member would. bare omits the pooled
// finality certificate so the two blocks of one position differ.
func (c *cluster) forge(leader *clusterNode, bare bool) core.Block {
	parent, _ := leader.store.Head(c.ctx)
	return c.forgeOn(leader, parent, bare)
}

// doubleVote makes each Byzantine member sign votes for both a and b and
// delivers them to everyone.
func (c *cluster) doubleVote(byzantine []*clusterNode, blocks ...core.Block) {
	var out []struct {
		from *clusterNode
		sv   SignedVote
	}
	for _, n := range byzantine {
		for _, b := range blocks {
			v, _ := composed.Unwrap(b)
			f, _ := HeaderFinality(v)
			vote := Vote{Source: f.Justified, Target: checkpointOf(v)}
			domain, payload, _ := VoteSigning(v.Header.Binding, vote)
			sig, e := n.signer.Sign(c.ctx, domain, payload)
			if e != nil {
				c.t.Fatal(e)
			}
			out = append(out, struct {
				from *clusterNode
				sv   SignedVote
			}{n, SignedVote{Vote: vote, Member: []byte(c.members[n.index].ID), Signature: sig}})
		}
	}
	c.broadcast(out)
}

// T-FN-4 / T-FN-5 / T-RC-1: a member that voted and then crashed restarts
// from disk, refuses to vote again at the same height for a conflicting
// block, refuses to re-sign its slot, catches up and keeps finality moving.
func TestClusterRestartKeepsLocks(t *testing.T) {
	t.Parallel()
	c := newCluster(t, shardMembers)
	defer c.close()
	c.steps(4)
	n := c.nodes[3]
	target, source := n.voter.Lock()
	if target == 0 {
		t.Fatal("member did not vote")
	}
	head := c.head(n)
	c.crash(n)
	c.start(n)
	if gt, gs := n.voter.Lock(); gt != target || gs != source {
		t.Fatalf("vote lock lost on restart: %d/%d → %d/%d", target, source, gt, gs)
	}
	// A conflicting block at the already-voted height must not get a vote.
	producer := c.byID(head.Header.Producer)
	alt := c.forgeOn(producer, core.ID(string(head.Header.Parent)), !c.hasCertificate(head))
	if alt.ID() == core.ID(head.ID()) {
		t.Fatal("conflicting block identical")
	}
	if e := c.deliver(n, alt); e != nil {
		t.Fatal(e)
	}
	if e := n.voter.onHead(c.ctx, alt.ID()); e != nil {
		t.Fatal(e)
	}
	if len(n.voter.outbox) != 0 {
		t.Fatal("restarted member voted twice at one height")
	}
	// The producer of the head restarts within the same slot: its persisted
	// slot record refuses a second signature, while a sealer without the
	// record (control) would sign.
	c.crash(producer)
	c.start(producer)
	parent := core.ID(string(head.Header.Parent))
	pb, _ := producer.store.Block(c.ctx, parent)
	second := c.unsealed(producer, parent, false)
	if _, e := producer.sealer.Seal(c.ctx, pb, second); !errors.Is(e, core.ErrNoProposal) {
		t.Fatal("restarted sealer signed its slot twice:", e)
	}
	control, _ := NewSealer(SealerConfig{Clock: c.clock}, SealerDeps{Rule: producer.rule, Signer: producer.signer})
	if _, e := control.Seal(c.ctx, pb, second); e != nil {
		t.Fatal("control sealer should sign:", e)
	}
	c.steps(10)
	minHead, maxHead, minFinal, _ := logProgress(t, c, "after restarts")
	if minHead != maxHead || minFinal+2 < maxHead {
		t.Fatal("restarted nodes did not catch up")
	}
}

// hasCertificate reports whether h embeds a finality certificate.
func (c *cluster) hasCertificate(h composed.Envelope) bool {
	f, _ := HeaderFinality(h)
	return len(f.Certificates) != 0
}

// unsealed builds an execution-finalized, unsigned block on parent; bare
// leaves out the leader's pooled finality certificates.
func (c *cluster) unsealed(leader *clusterNode, parent core.ID, bare bool) core.Block {
	if bare {
		leader.choice.mu.Lock()
		saved := leader.choice.certs
		leader.choice.certs = map[string]map[string]Certificate{}
		leader.choice.mu.Unlock()
		defer func() {
			leader.choice.mu.Lock()
			leader.choice.certs = saved
			leader.choice.mu.Unlock()
		}()
	}
	pb, e := leader.store.Block(c.ctx, parent)
	if e != nil {
		c.t.Fatal(e)
	}
	draft, e := leader.p.Draft(c.ctx, pb, nil)
	if e != nil {
		c.t.Fatal(e)
	}
	snap, _ := leader.store.Snapshot(c.ctx, parent)
	r, e := leader.exec.Execute(c.ctx, snap, draft)
	snap.Close()
	if e != nil {
		c.t.Fatal(e)
	}
	b, e := leader.p.Finalize(c.ctx, draft, r)
	if e != nil {
		c.t.Fatal(e)
	}
	return b
}

// forgeOn signs a block on parent bypassing the slot guard.
func (c *cluster) forgeOn(leader *clusterNode, parent core.ID, bare bool) core.Block {
	v, _ := composed.Unwrap(c.unsealed(leader, parent, bare))
	domain, payload, _ := Signing(v.Header)
	v.Proof, _ = leader.signer.Sign(c.ctx, domain, payload)
	out, e := composed.Wrap(v)
	if e != nil {
		c.t.Fatal(e)
	}
	return out
}

// fills counts fill blocks on the first online node's canonical chain.
func (c *cluster) fills() int {
	for _, n := range c.nodes {
		if !n.online {
			continue
		}
		count := 0
		for v := c.head(n); v.Header.Height > 0; v = c.block(n, core.ID(string(v.Header.Parent))) {
			if len(v.Header.Timeout) != 0 {
				count++
			}
		}
		return count
	}
	return 0
}

func (c *cluster) byID(id []byte) *clusterNode {
	for i, m := range c.members {
		if bytes.Equal([]byte(m.ID), id) {
			return c.nodes[i]
		}
	}
	c.t.Fatal("unknown member")
	return nil
}
