package poa

// S5.1 verification (isolated experiment, never the default protocol): the
// root's block-signature two-phase finality (BlockVotes + BlockVoter, 5/7
// prepares then 5/7 commits, persisted lock) under adversarial schedules:
// byzantine equivocation on two forks (both forks above 4/7 signers), hidden
// prepare proofs, 3:4 partitions at every offset of a round, late blocks and
// crashes before and after a signature. Every step runs cluster.check
// (no conflicting finality, no regression); voteAudit additionally flags any
// honest member that votes two targets in one round and phase.

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

const s51N = 7

func s51Cluster(t *testing.T, placeholders bool) *cluster {
	c := newClusterSpec(t, s51N, 0)
	c.bs2p = true
	c.placeholders = placeholders
	c.voterConfig = func(v *VoterConfig) { v.NoVotes = true }
	c.boot()
	t.Cleanup(c.close)
	return c
}

func s51Modes(t *testing.T, f func(t *testing.T, placeholders bool)) {
	t.Run("placeholders", func(t *testing.T) { f(t, true) })
	t.Run("timeout-fills", func(t *testing.T) { f(t, false) })
}

type voteKey struct {
	member  int
	round   uint64
	prepare bool
}

// voteAudit records every signed voting block by member, round and phase.
type voteAudit struct {
	c       *cluster
	byz     map[int]bool
	targets map[voteKey]map[string]bool
	doubles []string
	votes   int
}

func newVoteAudit(c *cluster) *voteAudit {
	a := &voteAudit{c: c, byz: map[int]bool{}, targets: map[voteKey]map[string]bool{}}
	c.onSeal = func(n *clusterNode, b core.Block) {
		env, e := composed.Unwrap(b)
		if e != nil {
			c.t.Fatal(e)
		}
		f, e := BlockVotesState(env)
		if e != nil {
			c.t.Fatal(e)
		}
		if !f.Vote {
			return
		}
		a.votes++
		_, prepare := Phase(env.Header.Height, s51N)
		k := voteKey{n.index, f.Round, prepare}
		if a.targets[k] == nil {
			a.targets[k] = map[string]bool{}
		}
		tgt := fmt.Sprintf("%d:%x", f.Target.Height, f.Target.ID)
		if len(a.targets[k]) > 0 && !a.targets[k][tgt] && !a.byz[n.index] {
			phase := "commit"
			if prepare {
				phase = "prepare"
			}
			a.doubles = append(a.doubles, fmt.Sprintf("honest m%02d %s round %d: targets %v + %s (block height %d)", n.index, phase, f.Round, keys(a.targets[k]), tgt, env.Header.Height))
		}
		a.targets[k][tgt] = true
	}
	return a
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// commitDoubles are honest double commits (a safety-relevant lock breach);
// prepare doubles are reported separately.
func (a *voteAudit) commitDoubles() []string {
	var out []string
	for _, d := range a.doubles {
		if strings.Contains(d, " commit ") {
			out = append(out, d)
		}
	}
	return out
}

// makeByzantine turns n into a byzantine member driven only by byzAct: it is
// taken out of the automatic schedule (online=false, store kept open), votes
// on every chain it builds (no lock, no prepare record) and signs any number
// of blocks per height.
func (c *cluster) makeByzantine(n *clusterNode) {
	n.online = false
	n.bvotes.mu.Lock()
	n.bvotes.intent = map[string]bool{}
	n.bvotes.mu.Unlock()
	n.bvotes.SetDecider(func(context.Context, core.ID) (bool, error) { return true, nil })
	n.bvotes.SetSelf([]byte(c.members[n.index].ID))
	store := n.store
	c.t.Cleanup(func() { _ = store.Stop(c.ctx) })
}

// byzAct lets each byzantine member produce its slot on the head of every
// honest group that deliver selects, and hands the block to that group's
// online members only (equivocation when several groups are selected).
func (c *cluster) byzAct(byz []*clusterNode, deliver func(b *clusterNode, group int) []*clusterNode) {
	reps := map[int]*clusterNode{}
	var groups []int
	for _, n := range c.nodes {
		if n.online {
			if _, ok := reps[n.group]; !ok {
				reps[n.group] = n
				groups = append(groups, n.group)
			}
		}
	}
	sort.Ints(groups)
	for _, b := range byz {
		for _, g := range groups {
			to := deliver(b, g)
			if len(to) == 0 {
				continue
			}
			rep := reps[g]
			head := c.head(rep)
			if Proposer(head.Header.Height+1, head.Header.View, s51N) != b.index {
				continue
			}
			c.sync(rep, b)
			s, e := NewSealer(SealerConfig{Clock: c.clock}, SealerDeps{Rule: b.rule, Signer: b.signer})
			if e != nil {
				c.t.Fatal(e)
			}
			b.sealer = s
			blk, e := c.produceOn(b, head.ID())
			if e != nil {
				continue // not its slot yet, or not allowed by the rules
			}
			for _, m := range to {
				if e := c.deliver(m, blk); e != nil {
					if strings.Contains(e.Error(), "not found") || strings.Contains(e.Error(), "side branch rejected") {
						continue // m lacks the parent or the branch: dropped, like gossip
					}
					c.t.Fatalf("byzantine m%02d block to m%02d: %v", b.index, m.index, e)
				}
			}
		}
	}
}

func (c *cluster) groupMembers(g int) []*clusterNode {
	var out []*clusterNode
	for _, n := range c.nodes {
		if n.online && n.group == g {
			out = append(out, n)
		}
	}
	return out
}

// advance is cluster.step with an action (byzantine production) after the
// clock moves and before honest members act.
func (c *cluster) advance(act func()) {
	c.now += clusterSlot
	if act != nil {
		act()
	}
	c.settle()
	c.check()
	for _, n := range c.nodes {
		if n.online {
			c.prune(n)
			break
		}
	}
}

func (c *cluster) setGroups(groups map[int]int) {
	for _, n := range c.nodes {
		n.group = groups[n.index]
	}
}

// signersSince counts distinct normal-block producers on n's chain above
// height h (the fork point), the union count of the design's §2.1.
func (c *cluster) signersSince(n *clusterNode, h uint64) int {
	seen := map[string]bool{}
	for id := c.head(n).ID(); ; {
		b := c.block(n, id)
		if b.Header.Height <= h {
			return len(seen)
		}
		if !composed.IsPlaceholder(b) {
			seen[string(b.Header.Producer)] = true
		}
		id = core.ID(string(b.Header.Parent))
	}
}

func (c *cluster) finalOf(n *clusterNode) uint64 {
	f, e := c.finality(c.head(n))
	if e != nil {
		c.t.Fatal(e)
	}
	return f.Finalized.Height
}

// recoverWithin steps until every online member finalized above height
// target on one head; it returns the slots used or fails after limit.
func (c *cluster) recoverWithin(limit int, target uint64, act func()) int {
	for s := 1; s <= limit; s++ {
		c.advance(act)
		_, _, minFinal, _ := c.progress()
		if minFinal > target && len(c.heads()) == 1 {
			return s
		}
	}
	_, maxHead, minFinal, maxFinal := c.progress()
	c.t.Fatalf("no recovery in %d slots: head %d finalized %d..%d (target > %d), %d heads; %s\n%s", limit, maxHead, minFinal, maxFinal, target, len(c.heads()), c.locks(), c.tail(c.online(), 2*s51R))
	return 0
}

func (c *cluster) locks() string {
	var out []string
	for _, n := range c.nodes {
		if n.bvoter == nil {
			continue
		}
		l := n.bvoter.Lock()
		out = append(out, fmt.Sprintf("m%02d:L(%d,%d)P(%d,%d)", n.index, l.Round, l.Target.Height, l.PreparedRound, l.PreparedTarget.Height))
	}
	return strings.Join(out, " ")
}

const s51R = 2 * s51N // heights per round

// 3:4 partition starting at every offset of a round (prepare and commit
// phases, before and after P, with partial commits locking a minority),
// lasting three rounds, then healed: no conflicting finality, and every
// member finalizes above the heal-time head within three rounds.
func TestS51PartitionThreeFourEveryOffset(t *testing.T) {
	s51Modes(t, func(t *testing.T, ph bool) {
		for off := 0; off < s51R; off++ {
			t.Run(fmt.Sprintf("offset%02d", off), func(t *testing.T) {
				c := s51Cluster(t, ph)
				a := newVoteAudit(c)
				for c.head(c.nodes[0]).Header.Height < uint64(2*s51R+off) {
					c.advance(nil)
				}
				_, _, f0, _ := c.progress()
				c.setGroups(map[int]int{0: 1, 1: 1, 2: 1})
				for range 3 * s51R {
					c.advance(nil)
				}
				fa, fb := c.finalOf(c.nodes[0]), c.finalOf(c.nodes[3])
				ha, hb := c.head(c.nodes[0]).Header.Height, c.head(c.nodes[3]).Header.Height
				locks := c.locks()
				c.setGroups(nil)
				_, maxHead, _, _ := c.progress()
				slots := c.recoverWithin(3*s51R, maxHead, nil)
				_, head, fin, _ := c.progress()
				t.Logf("off %2d: final %d before; split 3|4 heads %d|%d final %d|%d; %s; healed in %d slots → head %d final %d; votes %d", off, f0, ha, hb, fa, fb, locks, slots, head, fin, a.votes)
				if fa > f0+uint64(s51R) || fb > f0+uint64(s51R) {
					t.Fatalf("a partition side kept finalizing: %d -> %d|%d", f0, fa, fb)
				}
				if d := a.commitDoubles(); len(d) > 0 {
					t.Fatalf("honest double commit: %v", d)
				}
				if len(a.doubles) > 0 {
					t.Logf("honest double prepare: %v", a.doubles)
				}
			})
		}
	})
}

// Byzantine double majority: honest {0,1,2} | {3,4}, byzantine 5 and 6 sign
// both forks every slot. Both forks exceed 4/7 distinct signers at once
// (5 and 4), only the 5-side can finalize, nothing conflicts; after the heal
// with the byzantine members silent the 5 honest converge and finalize.
func TestS51ByzantineDoubleMajority(t *testing.T) {
	c := s51Cluster(t, true)
	a := newVoteAudit(c)
	byz := []*clusterNode{c.nodes[5], c.nodes[6]}
	a.byz[5], a.byz[6] = true, true
	c.makeByzantine(c.nodes[5])
	c.makeByzantine(c.nodes[6])
	all := func(b *clusterNode, g int) []*clusterNode { return c.groupMembers(g) }
	for range 2 * s51R {
		c.advance(func() { c.byzAct(byz, all) })
	}
	fork := c.head(c.nodes[0]).Header.Height
	f0 := c.finalOf(c.nodes[0])
	c.setGroups(map[int]int{3: 1, 4: 1})
	for range 4 * s51R {
		c.advance(func() { c.byzAct(byz, all) })
	}
	sa, sb := c.signersSince(c.nodes[0], fork), c.signersSince(c.nodes[3], fork)
	fa, fb := c.finalOf(c.nodes[0]), c.finalOf(c.nodes[3])
	t.Logf("fork at %d (final %d): signers since fork %d|%d, final %d|%d; %s", fork, f0, sa, sb, fa, fb, c.locks())
	if sa < 4 || sb < 4 {
		t.Fatalf("not a double majority: %d|%d", sa, sb)
	}
	if fa <= f0+uint64(s51R) {
		t.Fatalf("the 5-signer side did not finalize: %d -> %d", f0, fa)
	}
	if fb > f0+uint64(s51R) {
		t.Fatalf("the 4-signer side finalized: %d -> %d", f0, fb)
	}
	c.setGroups(nil)
	_, maxHead, _, _ := c.progress()
	none := func(*clusterNode, int) []*clusterNode { return nil }
	slots := c.recoverWithin(3*s51R, maxHead, func() { c.byzAct(byz, none) })
	_, head, fin, _ := c.progress()
	t.Logf("healed, byzantine silent: %d slots → head %d final %d; honest votes audited %d", slots, head, fin, a.votes)
	if len(a.doubles) > 0 {
		t.Fatalf("honest double vote: %v", a.doubles)
	}
}

// Hidden prepare proof: members 1 and 2 are offline in the prepare phase, so
// the 5th prepare is byzantine 6's block. It reaches only member 0, who is
// cut off: 0 alone sees P and locks with its commits; the others never see
// that block. Byzantine 6 then also gives the others a competing block. After
// 0 crashes, restarts (lock from disk) and the network heals, everyone
// converges and finalizes; 0's lock never makes it vote a conflicting target.
func TestS51HiddenPrepareProof(t *testing.T) {
	c := s51Cluster(t, true)
	a := newVoteAudit(c)
	byz := []*clusterNode{c.nodes[5], c.nodes[6]}
	a.byz[5], a.byz[6] = true, true
	c.makeByzantine(c.nodes[5])
	c.makeByzantine(c.nodes[6])
	all := func(b *clusterNode, g int) []*clusterNode { return c.groupMembers(g) }
	// Run to the end of round 2 (height 3R-1 produced): next height is the
	// first of round 3.
	for c.head(c.nodes[0]).Header.Height < 3*s51R-1 {
		c.advance(func() { c.byzAct(byz, all) })
	}
	f0 := c.finalOf(c.nodes[0])
	c.crash(c.nodes[1])
	c.crash(c.nodes[2])
	// Prepare phase of round 3: heights 3R..3R+6 by members 0..6. At height
	// 3R+6 (member 6) cut member 0 off and give it byzantine 6's block only.
	for c.head(c.nodes[0]).Header.Height < 3*s51R+5 {
		c.advance(func() { c.byzAct(byz, all) })
	}
	c.setGroups(map[int]int{0: 1})
	hidden := func(b *clusterNode, g int) []*clusterNode {
		if g == 1 {
			return c.groupMembers(1) // the 5th prepare, to member 0 only
		}
		return nil
	}
	c.advance(func() { c.byzAct(byz, hidden) })
	st0, _ := BlockVotesState(c.head(c.nodes[0]))
	st3, _ := BlockVotesState(c.head(c.nodes[3]))
	t.Logf("after the hidden block: m00 prepares %d justified r%d@%d; m03 prepares %d justified r%d@%d", popcount(st0.Prepares), st0.JRound, st0.Justified.Height, popcount(st3.Prepares), st3.JRound, st3.Justified.Height)
	if popcount(st0.Prepares) < Quorum(s51N) || popcount(st3.Prepares) >= Quorum(s51N) {
		t.Fatal("setup: P should be on member 0's chain only")
	}
	// Commit phase and the next round, still cut off; byzantine members keep
	// signing both sides (and withhold commits from member 0).
	toOthers := func(b *clusterNode, g int) []*clusterNode {
		if g == 0 {
			return c.groupMembers(0)
		}
		return nil
	}
	for range s51R + s51N {
		c.advance(func() { c.byzAct(byz, toOthers) })
	}
	lock := c.nodes[0].bvoter.Lock()
	t.Logf("m00 lock (r%d,@%d), final m00 %d m03 %d; %s", lock.Round, lock.Target.Height, c.finalOf(c.nodes[0]), c.finalOf(c.nodes[3]), c.locks())
	if lock.Round != 3 {
		t.Fatalf("member 0 did not lock round 3: %+v", lock)
	}
	c.crash(c.nodes[0])
	c.advance(func() { c.byzAct(byz, toOthers) })
	c.start(c.nodes[0])
	if got := c.nodes[0].bvoter.Lock(); !got.Target.equal(lock.Target) || got.Round != lock.Round {
		t.Fatalf("lock not restored: %+v vs %+v", got, lock)
	}
	c.start(c.nodes[1])
	c.start(c.nodes[2])
	c.setGroups(nil)
	_, maxHead, _, _ := c.progress()
	none := func(*clusterNode, int) []*clusterNode { return nil }
	slots := c.recoverWithin(4*s51R, maxHead, func() { c.byzAct(byz, none) })
	_, head, fin, _ := c.progress()
	t.Logf("healed (byzantine silent) in %d slots → head %d final %d (was %d); %s", slots, head, fin, f0, c.locks())
	if len(a.doubles) > 0 {
		t.Fatalf("honest double vote: %v", a.doubles)
	}
}

// Crash after the lock is persisted and before the block is signed: the
// member's BlockVoter decides (commit lock written) for its coming commit
// slot, the node crashes before producing, restarts with the same lock and
// the cluster keeps finalizing with no double vote.
func TestS51CrashAfterLockBeforeSign(t *testing.T) {
	s51Modes(t, func(t *testing.T, ph bool) {
		c := s51Cluster(t, ph)
		a := newVoteAudit(c)
		x := c.nodes[3]
		// Height 2R+7+3 is member 3's commit slot in round 2.
		for c.head(x).Header.Height < 2*s51R+s51N+2 {
			c.advance(nil)
		}
		head := c.head(x)
		vote, e := x.bvoter.Decide(c.ctx, head.ID())
		if e != nil || !vote {
			t.Fatalf("decide: %v %v", vote, e)
		}
		lock := x.bvoter.Lock()
		raw, e := os.ReadFile(x.bvoter.lock.path)
		if e != nil {
			t.Fatal(e)
		}
		c.crash(x)
		for range s51N {
			c.advance(nil)
		}
		c.start(x)
		if got := x.bvoter.Lock(); got.Round != lock.Round || !got.Target.equal(lock.Target) {
			t.Fatalf("lock lost: %+v vs %+v (file %s)", got, lock, raw)
		}
		_, maxHead, _, _ := c.progress()
		slots := c.recoverWithin(3*s51R, maxHead, nil)
		t.Logf("lock (r%d,@%d) persisted before signing (%s); restarted, finalized above %d in %d slots", lock.Round, lock.Target.Height, raw, maxHead, slots)
		if len(a.doubles) > 0 {
			t.Fatalf("honest double vote: %v", a.doubles)
		}
	})
}

// Crash after signing, before broadcasting: with members 5 and 6 offline,
// member 4's commit block is the 5th commit of round 2. It is signed and
// imported locally while member 4 is cut off, then member 4 crashes. Its
// chain alone finalizes the round's target; the others fill the slot and
// cannot finalize. Member 4 restarts after `down` slots (late block): no
// conflict, and all five converge and finalize within two rounds.
//
// Counterexample on 7e34839 (placeholders): member 4 is pinned to its fork
// by its own header finality (storage keepsFinality) while the others keep
// the main fork (Score ignores finality and the main fork is longer); 4 of 5
// on one side and 1 on the other: no round reaches 5 until member 4's
// placeholder catch-up overtakes the main fork's height (49 slots after a
// 7-slot outage), growing with the outage.
func TestS51CrashAfterSignBeforeBroadcast(t *testing.T) {
	for _, down := range []int{s51N, 3 * s51R} {
		t.Run(fmt.Sprintf("down%d", down), func(t *testing.T) { s51CrashAfterSign(t, down) })
	}
}

func s51CrashAfterSign(t *testing.T, down int) {
	s51Modes(t, func(t *testing.T, ph bool) {
		c := s51Cluster(t, ph)
		a := newVoteAudit(c)
		x := c.nodes[4]
		for c.head(x).Header.Height < 2*s51R-1 {
			c.advance(nil)
		}
		c.crash(c.nodes[5])
		c.crash(c.nodes[6])
		// Until the next height is member 4's commit slot with 4 commits
		// already on the chain: its block is the 5th.
		for i := 0; ; i++ {
			h := c.head(x)
			st, _ := BlockVotesState(h)
			_, prep := Phase(h.Header.Height+1, s51N)
			r, _ := Phase(h.Header.Height+1, s51N)
			if !prep && r == st.Round && popcount(st.Commits) == Quorum(s51N)-1 && Proposer(h.Header.Height+1, h.Header.View, s51N) == 4 {
				break
			}
			if i > 10*s51R {
				t.Fatal("setup: never reached member 4's deciding commit")
			}
			c.advance(nil)
		}
		c.setGroups(map[int]int{4: 9})
		c.advance(nil)
		xf, others := c.finalOf(x), c.finalOf(c.nodes[0])
		xs, _ := BlockVotesState(c.head(x))
		t.Logf("member 4 alone: head %d commits %d final %d; others final %d", c.head(x).Header.Height, popcount(xs.Commits), xf, others)
		if popcount(xs.Commits) != Quorum(s51N) || xf <= others {
			t.Fatalf("setup: member 4's block is not the deciding commit")
		}
		c.crash(x)
		for range down {
			c.advance(nil)
		}
		c.start(x)
		c.setGroups(nil)
		_, maxHead, _, _ := c.progress()
		// Two rounds; after a long outage the returning member's fork first
		// catches up with placeholders (slow) and the round whose prepare
		// went to the other fork is lost: three.
		limit := 2 * s51R
		if down > s51N {
			limit = 3 * s51R
		}
		if os.Getenv("S51_LIMIT") != "" {
			fmt.Sscan(os.Getenv("S51_LIMIT"), &limit)
		}
		if os.Getenv("S51_TRACE") != "" {
			for range 4 * s51R {
				c.advance(nil)
				var row []string
				for _, n := range c.nodes[:5] {
					h := c.head(n)
					p := string(h.Header.Producer)
					if composed.IsPlaceholder(h) {
						p = "ph"
					}
					row = append(row, fmt.Sprintf("m%02d:h%d/%s/%x/F%d", n.index, h.Header.Height, p, h.ID()[:3], c.finalOf(n)))
				}
				t.Log(strings.Join(row, " "))
			}
		}
		slots := c.recoverWithin(limit, maxHead, nil)
		_, head, fin, _ := c.progress()
		t.Logf("late block returned: %d slots → head %d final %d; %s", slots, head, fin, c.locks())
		if len(a.doubles) > 0 {
			t.Fatalf("honest double vote: %v", a.doubles)
		}
	})
}

// Randomized schedules (seeded, reproducible): honest members are split into
// up to three groups that change every few slots, members crash and restart
// (at most two down), a member is cut off at its own slot then crashes
// (late block), and, with byzantine members, those equivocate on every group,
// withhold from a random subset (hidden proofs) or stay silent. Safety is
// checked every slot; after the final heal (byzantine silent, all honest up)
// finality must pass the heal-time head within four rounds.
func TestS51RandomSchedules(t *testing.T) {
	seeds := 12
	if testing.Short() {
		seeds = 3
	}
	for _, withByz := range []bool{false, true} {
		for _, ph := range []bool{true, false} {
			if withByz && !ph {
				continue // byzantine slots in timeout-fill mode need byzantine timeouts; not modelled
			}
			for seed := 1; seed <= seeds; seed++ {
				name := fmt.Sprintf("byz=%v/ph=%v/seed%02d", withByz, ph, seed)
				t.Run(name, func(t *testing.T) { s51Random(t, int64(seed), withByz, ph) })
			}
		}
	}
}

func s51Random(t *testing.T, seed int64, withByz, ph bool) {
	rng := rand.New(rand.NewSource(seed))
	c := s51Cluster(t, ph)
	c.skipRejected, c.duplicate = true, false
	a := newVoteAudit(c)
	var byz []*clusterNode
	honest := []int{0, 1, 2, 3, 4, 5, 6}
	maxDown := 2
	if withByz {
		byz = []*clusterNode{c.nodes[5], c.nodes[6]}
		a.byz[5], a.byz[6] = true, true
		c.makeByzantine(c.nodes[5])
		c.makeByzantine(c.nodes[6])
		honest, maxDown = []int{0, 1, 2, 3, 4}, 1
	}
	mode := "all"
	act := func() {
		if len(byz) == 0 {
			return
		}
		c.byzAct(byz, func(b *clusterNode, g int) []*clusterNode {
			ms := c.groupMembers(g)
			switch mode {
			case "silent":
				return nil
			case "withhold":
				var out []*clusterNode
				for _, m := range ms {
					if rng.Intn(2) == 0 {
						out = append(out, m)
					}
				}
				return out
			}
			return ms
		})
	}
	down := func() []*clusterNode {
		var out []*clusterNode
		for _, i := range honest {
			if !c.nodes[i].online {
				out = append(out, c.nodes[i])
			}
		}
		return out
	}
	var log []string
	for range 2 * s51R {
		c.advance(act)
	}
	for epoch := 0; epoch < 14; epoch++ {
		groups := map[int]int{}
		k := 1 + rng.Intn(3)
		for _, i := range honest {
			groups[i] = rng.Intn(k)
		}
		c.setGroups(groups)
		mode = []string{"all", "all", "withhold", "silent"}[rng.Intn(4)]
		if d := down(); len(d) > 0 && rng.Intn(3) == 0 {
			c.start(d[rng.Intn(len(d))])
		}
		if len(down()) < maxDown && rng.Intn(3) == 0 {
			v := c.nodes[honest[rng.Intn(len(honest))]]
			if v.online {
				c.crash(v)
			}
		}
		length := 2 + rng.Intn(16)
		// Late block: the next height's member is cut off for one slot (it
		// signs and imports alone), then crashes.
		late := ""
		if rng.Intn(3) == 0 && len(down()) < maxDown {
			n0 := c.online()
			h := c.head(n0)
			p := c.nodes[Proposer(h.Header.Height+1, 0, s51N)]
			if p.online && !a.byz[p.index] {
				p.group = 9
				c.advance(act)
				c.crash(p)
				length--
				late = fmt.Sprintf(" late=m%02d@%d", p.index, h.Header.Height+1)
			}
		}
		for range length {
			c.advance(act)
		}
		_, head, minF, maxF := c.progress()
		log = append(log, fmt.Sprintf("e%02d k=%d groups=%v byz=%s down=%d%s len=%d → head %d final %d..%d", epoch, k, groups, mode, len(down()), late, length, head, minF, maxF))
	}
	for _, d := range down() {
		c.start(d)
	}
	c.setGroups(nil)
	mode = "silent"
	_, maxHead, _, _ := c.progress()
	slots := 0
	for s := 1; s <= 4*s51R; s++ {
		c.advance(act)
		if _, _, minFinal, _ := c.progress(); minFinal > maxHead && len(c.heads()) == 1 {
			slots = s
			break
		}
	}
	_, head, fin, _ := c.progress()
	t.Logf("seed %d: %d epochs; healed in %d slots (0 = not healed) → head %d final %d; honest votes %d; fork_depth rejections %d\n%s", seed, len(log), slots, head, fin, a.votes, c.rejected, strings.Join(log, "\n"))
	if slots == 0 && c.rejected > 0 {
		t.Errorf("FORK_DEPTH: no recovery after %d side-branch rejections (finding 2)", c.rejected)
	} else if slots == 0 {
		t.Errorf("NO_RECOVERY in %d slots: %d heads; %s\n%s", 4*s51R, len(c.heads()), c.locks(), c.tail(c.online(), s51R))
	}
	if d := a.commitDoubles(); len(d) > 0 {
		t.Fatalf("honest double commit: %v", d)
	}
	if len(a.doubles) > 0 {
		t.Errorf("honest double prepare: %v", a.doubles)
	}
}

// tail renders the last k blocks of n's chain: height, producer (or ph),
// vote, round tally and justified/finalized heights.
func (c *cluster) tail(n *clusterNode, k int) string {
	var out []string
	id := c.head(n).ID()
	for range k {
		b := c.block(n, id)
		f, _ := BlockVotesState(b)
		p := string(b.Header.Producer)
		if composed.IsPlaceholder(b) {
			p = "ph"
		}
		out = append(out, fmt.Sprintf("  h%d v%d %s vote=%v r%d T@%d P%d C%d J(r%d@%d) F@%d", b.Header.Height, b.Header.View, p, f.Vote, f.Round, f.Target.Height, popcount(f.Prepares), popcount(f.Commits), f.JRound, f.Justified.Height, f.Finalized.Height))
		if b.Header.Height == 0 {
			break
		}
		id = core.ID(string(b.Header.Parent))
	}
	return strings.Join(out, "\n")
}

// Long 3:4 partition: in placeholder mode both sides keep one height per
// slot without a quorum, so after more than DefaultMaxForkDepth (64) slots
// each side's fork is deeper than the other's side-branch window. On
// 7e34839 the heal fails at the first cross import ("side branch rejected:
// fork_depth"): neither side can adopt the other and no round can reach 5.
// Timeout-fill mode does not grow heights without 5 timeouts and recovers.
func TestS51LongPartitionForkDepth(t *testing.T) {
	s51Modes(t, func(t *testing.T, ph bool) {
		c := s51Cluster(t, ph)
		for range 2 * s51R {
			c.advance(nil)
		}
		c.setGroups(map[int]int{0: 1, 1: 1, 2: 1})
		for range 5 * s51R {
			c.advance(nil)
		}
		ha, hb := c.head(c.nodes[0]).Header.Height, c.head(c.nodes[3]).Header.Height
		t.Logf("after 70 slots apart: heads %d|%d, final %d|%d", ha, hb, c.finalOf(c.nodes[0]), c.finalOf(c.nodes[3]))
		c.setGroups(nil)
		c.skipRejected, c.duplicate = true, false
		_, maxHead, _, _ := c.progress()
		slots := c.recoverWithin(6*s51R, maxHead, nil)
		t.Logf("healed in %d slots (%d branch imports rejected)", slots, c.rejected)
	})
}

// Stale lock on an abandoned fork (state reached by
// TestS51RandomSchedules/byz=true/ph=true/seed10, where m02 kept the round-5
// lock of a fork that lost): with members 5 and 6 offline every round needs
// all five, and member 0 holds a lock (round r-2, older than the chain's
// justified round r-1) on a checkpoint that is not
// on the chain. Its prepares pass (the chain's older proof is newer than the
// lock) but in the commit phase the chain's proof is this round's own P and
// the rule requires JRound < round, so it never commits, never moves its
// lock, and finality stops for good on 7e34839.
func TestS51StaleLockBlocksCommits(t *testing.T) {
	c := s51Cluster(t, true)
	a := newVoteAudit(c)
	c.crash(c.nodes[5])
	c.crash(c.nodes[6])
	for c.head(c.nodes[0]).Header.Height < 3*s51R-1 {
		c.advance(nil)
	}
	m := c.nodes[0]
	r, _ := Phase(c.head(m).Header.Height+1, s51N)
	f0 := c.finalOf(m)
	stale := blockLock{Round: r - 2, Target: Checkpoint{Height: (r-2)*s51R - 1, ID: []byte("abandoned-fork-block")}}
	m.bvoter.mu.Lock()
	m.bvoter.state = stale
	if e := m.bvoter.lock.store(stale); e != nil {
		t.Fatal(e)
	}
	m.bvoter.mu.Unlock()
	_, maxHead, _, _ := c.progress()
	slots := c.recoverWithin(3*s51R, maxHead, nil)
	t.Logf("stale lock (r%d) on a non-chain block, final %d: recovered in %d slots → final %d; m00 lock now (r%d,@%d)", stale.Round, f0, slots, c.finalOf(m), m.bvoter.Lock().Round, m.bvoter.Lock().Target.Height)
	if len(a.doubles) > 0 {
		t.Fatalf("honest double vote: %v", a.doubles)
	}
}
