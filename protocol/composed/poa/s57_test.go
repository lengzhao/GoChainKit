package poa

// S5.7 verification (isolated experiment, never the default protocol): safe
// same-shard recovery after a 3:4 partition of the 7-member root that
// outlives the 64-block side-branch window (DefaultMaxForkDepth). In
// placeholder mode both sides keep one height per slot without a quorum, so
// on heal each side's branch forks deeper than the other's window and storage
// rejects it (fork_depth): TestS51LongPartitionForkDepth on d64b344.
//
// The fix under test is storage-only: SideBranchConfig.FinalForkDepth admits
// a fork point deeper than MaxForkDepth only when it is not below the head's
// finalized block or the rewind floor, and only up to FinalForkDepth blocks.
// Depth protection stays on (MaxForkDepth unchanged, a fork below finality is
// still fork_depth), locks are never cleared, and storage still never switches
// to a branch that loses finality.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/storage"
)

// s57Final is the extended window used by the fix (bounded: a partition
// longer than this still fails with fork_depth).
const s57Final = 256

func s57Cluster(t *testing.T, side storage.SideBranchConfig) *cluster {
	c := newClusterSpec(t, s51N, 0)
	c.bs2p = true
	c.placeholders = true
	c.voterConfig = func(v *VoterConfig) { v.NoVotes = true }
	c.side = side
	c.boot()
	t.Cleanup(c.close)
	return c
}

// s57Groups is the 3:4 split: m00–m02 | m03–m06.
var s57Groups = map[int]int{0: 1, 1: 1, 2: 1}

// chainIDs returns n's canonical chain from genesis to head.
func (c *cluster) chainIDs(n *clusterNode) []core.ID {
	var out []core.ID
	for id := c.head(n).ID(); ; {
		out = append(out, id)
		b := c.block(n, id)
		if b.Header.Height == 0 {
			break
		}
		id = core.ID(string(b.Header.Parent))
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// forkHeight is the height of the last block a's and b's chains share.
func (c *cluster) forkHeight(a, b *clusterNode) uint64 {
	x, y := c.chainIDs(a), c.chainIDs(b)
	h := 0
	for h < len(x) && h < len(y) && x[h] == y[h] {
		h++
	}
	return uint64(h - 1)
}

// stored counts how many of ids n holds (canonical or side).
func (c *cluster) stored(n *clusterNode, ids []core.ID) int {
	k := 0
	for _, id := range ids {
		if _, e := n.store.Block(c.ctx, id); e == nil {
			k++
		}
	}
	return k
}

type s57Report struct {
	slots            int    // partition length in slots
	fork             uint64 // last common height
	headA, headB     uint64 // heads of the 3-side and 4-side at heal
	depthA, depthB   uint64 // each side's blocks above the fork
	final            uint64 // common finalized height at heal
	healed           int    // slots to one head and common finality above both heads (0: not)
	winner           string // side whose branch the members kept
	rejected         map[string]int
	sideKept         int   // abandoned-branch blocks a node still stores after heal
	dbBefore, dbPeak int64 // chain.db bytes of m00
	heapPeak         uint64
	finalAfter       uint64
}

func (r s57Report) String() string {
	var rej []string
	for k, v := range r.rejected {
		rej = append(rej, fmt.Sprintf("%dx %q", v, k))
	}
	sort.Strings(rej)
	return fmt.Sprintf("partition %d slots: fork @%d, heads 3-side %d (+%d) | 4-side %d (+%d), final %d; healed in %d slots (0 = never), winner %s, final after %d; rejections [%s]; a member keeps at most %d abandoned blocks; m00 chain.db %d → %d bytes; heap peak %d KiB",
		r.slots, r.fork, r.headA, r.depthA, r.headB, r.depthB, r.final, r.healed, r.winner, r.finalAfter, strings.Join(rej, ", "), r.sideKept, r.dbBefore, r.dbPeak, r.heapPeak>>10)
}

func dbSize(n *clusterNode) int64 {
	fi, e := os.Stat(filepath.Join(n.dir, "chain.db"))
	if e != nil {
		return -1
	}
	return fi.Size()
}

func heap() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// s57Partition warms up two rounds, splits 3:4 for slots slots and returns
// the state at the heal point (groups still split).
func s57Partition(c *cluster, slots int, groups map[int]int, a, b *clusterNode) s57Report {
	for range 2 * s51R {
		c.advance(nil)
	}
	c.setGroups(groups)
	for range slots {
		c.advance(nil)
	}
	r := s57Report{slots: slots, fork: c.forkHeight(a, b), headA: c.head(a).Header.Height, headB: c.head(b).Header.Height, final: min(c.finalOf(a), c.finalOf(b)), dbBefore: dbSize(a)}
	r.depthA, r.depthB = r.headA-r.fork, r.headB-r.fork
	return r
}

// s57Heal reconnects everyone and steps until all members share one head
// and finalize above both heal-time heads; it never fails the test.
func s57Heal(c *cluster, r *s57Report, limit int) (abandoned []core.ID) {
	a, b := c.chainIDs(c.nodes[0]), c.chainIDs(c.nodes[3])
	c.setGroups(nil)
	c.skipRejected, c.duplicate = true, false
	target := max(r.headA, r.headB)
	for s := 1; s <= limit; s++ {
		c.advance(nil)
		r.dbPeak = max(r.dbPeak, dbSize(c.nodes[0]))
		r.heapPeak = max(r.heapPeak, heap())
		_, _, minFinal, _ := c.progress()
		if minFinal > target && len(c.heads()) == 1 {
			r.healed = s
			break
		}
	}
	r.rejected = c.rejectedBy
	_, _, r.finalAfter, _ = c.progress()
	if r.healed == 0 {
		return nil
	}
	final := c.chainIDs(c.nodes[0])
	on := map[core.ID]bool{}
	for _, id := range final {
		on[id] = true
	}
	switch {
	case on[a[len(a)-1]]:
		r.winner, abandoned = "3-side (m00–m02)", b[r.fork+1:]
	case on[b[len(b)-1]]:
		r.winner, abandoned = "4-side (m03–m06)", a[r.fork+1:]
	default:
		r.winner = "?"
	}
	for _, n := range c.nodes {
		r.sideKept = max(r.sideKept, c.stored(n, abandoned))
	}
	return abandoned
}

// s57Replay checks restart and replay consistency after a heal: every member
// restarts from disk (Start re-validates the admission window), keeps its
// head, passes the full offline check (VerifyAll), and a fresh node that
// replays the canonical chain from genesis through full validation reaches
// the same head; then the members keep finalizing.
func s57Replay(t *testing.T, c *cluster) {
	heads := map[int]core.ID{}
	for _, n := range c.nodes {
		heads[n.index], _ = n.store.Head(c.ctx)
		c.crash(n)
		c.start(n)
		if h, _ := n.store.Head(c.ctx); h != heads[n.index] {
			t.Fatalf("m%02d head changed across restart", n.index)
		}
		if e := n.store.VerifyAll(c.ctx); e != nil {
			t.Fatalf("m%02d VerifyAll after restart: %v", n.index, e)
		}
	}
	fresh := &clusterNode{index: 6, dir: filepath.Join(t.TempDir(), "replay")}
	c.start(fresh)
	t.Cleanup(func() { _ = fresh.store.Stop(c.ctx) })
	fresh.online = false // replay target only, never a voter
	src := c.nodes[0]
	c.sync(src, fresh)
	if h, _ := fresh.store.Head(c.ctx); h != heads[0] {
		t.Fatalf("fresh replay head %x != m00 %x", h, heads[0])
	}
	if e := fresh.store.VerifyAll(c.ctx); e != nil {
		t.Fatalf("fresh replay VerifyAll: %v", e)
	}
	sb, fb := c.head(src), c.head(fresh)
	if !bytes.Equal(sb.Header.StateRoot, fb.Header.StateRoot) {
		t.Fatal("fresh replay state root differs")
	}
	_, maxHead, _, _ := c.progress()
	slots := c.recoverWithin(2*s51R, maxHead, nil)
	t.Logf("restart: 7 members reopened with the same heads, VerifyAll ok; fresh replay of %d blocks: same head and state root; finality passed head %d again in %d slots", sb.Header.Height+1, maxHead, slots)
}

// TestS57ForkDepthBoundary is the counterexample kept from before the fix:
// with the default window (FinalForkDepth off) a node can adopt the other
// side's branch only while its own blocks above the fork number at most 64
// (the fork point's distance below its head). The heal therefore succeeds
// while either side is at most 64 deep and fails for good once both exceed it.
func TestS57ForkDepthBoundary(t *testing.T) {
	for _, slots := range []int{63, 65, 66, 67} {
		t.Run(fmt.Sprint(slots), func(t *testing.T) {
			c := s57Cluster(t, storage.SideBranchConfig{})
			r := s57Partition(c, slots, s57Groups, c.nodes[0], c.nodes[3])
			s57Heal(c, &r, 4*s51R)
			t.Log(r)
			if within := min(r.depthA, r.depthB) <= storage.DefaultMaxForkDepth; within != (r.healed != 0) {
				t.Fatalf("depths %d|%d (window %d): healed=%v", r.depthA, r.depthB, storage.DefaultMaxForkDepth, r.healed != 0)
			}
		})
	}
}

// TestS57DeepPartitionRecovers runs the fix across the 64 boundary and well
// beyond 80 slots: one head, common finality above both heal-time heads, no
// honest double vote, no conflicting finality (cluster.check every slot),
// then restart/replay consistency.
func TestS57DeepPartitionRecovers(t *testing.T) {
	for _, slots := range []int{64, 66, 84, 150} {
		t.Run(fmt.Sprint(slots), func(t *testing.T) {
			c := s57Cluster(t, storage.SideBranchConfig{FinalForkDepth: s57Final})
			audit := newVoteAudit(c)
			r := s57Partition(c, slots, s57Groups, c.nodes[0], c.nodes[3])
			abandoned := s57Heal(c, &r, 6*s51R)
			t.Log(r)
			if r.healed == 0 {
				t.Fatalf("no recovery:\n%s\n%s", c.locks(), c.tail(c.nodes[0], s51R))
			}
			if len(audit.doubles) > 0 {
				t.Fatalf("honest double vote: %v", audit.doubles)
			}
			if d := max(r.depthA, r.depthB); d > storage.DefaultMaxForkDepth && r.rejected[`side branch rejected: fork_depth`] > 0 {
				t.Logf("note: %d fork_depth rejections before heal", r.rejected[`side branch rejected: fork_depth`])
			}
			if r.sideKept > len(abandoned) || r.sideKept > storage.DefaultMaxSideBlocks {
				t.Fatalf("side blocks %d out of bounds", r.sideKept)
			}
			s57Replay(t, c)
		})
	}
}

// TestS57WindowBounds: the extension is bounded. A partition longer than
// FinalForkDepth still fails with fork_depth, and MaxBlocks still caps the
// stored side blocks (side_limit) — in both cases the split stays, finality
// stays where it was, nothing conflicts and no lock is touched.
func TestS57WindowBounds(t *testing.T) {
	t.Run("final-window", func(t *testing.T) {
		c := s57Cluster(t, storage.SideBranchConfig{FinalForkDepth: 80})
		r := s57Partition(c, 100, s57Groups, c.nodes[0], c.nodes[3])
		s57Heal(c, &r, 2*s51R)
		t.Log(r)
		if r.healed != 0 || r.rejected[`side branch rejected: fork_depth`] == 0 {
			t.Fatalf("FinalForkDepth 80 must refuse a ~100-deep branch")
		}
		if r.finalAfter != r.final {
			t.Fatalf("finality moved %d → %d without a quorum", r.final, r.finalAfter)
		}
	})
	t.Run("max-blocks", func(t *testing.T) {
		c := s57Cluster(t, storage.SideBranchConfig{FinalForkDepth: s57Final, MaxBlocks: 48})
		r := s57Partition(c, 84, s57Groups, c.nodes[0], c.nodes[3])
		s57Heal(c, &r, 2*s51R)
		t.Log(r)
		if r.healed != 0 || r.rejected[`side branch rejected: side_limit`] == 0 {
			t.Fatalf("MaxBlocks 48 must refuse storing an ~84-block branch")
		}
	})
}

// TestS57KeepsHardFinality: 5:2 split for 90 slots. The five finalize past
// the fork point, the two cannot. On heal the five refuse the two's branch
// (its fork point is below their finality: fork_depth even with the
// extension), while the two adopt the five's branch (fork point above their
// own finality). Nobody's finality regresses and no lock is cleared.
func TestS57KeepsHardFinality(t *testing.T) {
	c := s57Cluster(t, storage.SideBranchConfig{FinalForkDepth: s57Final})
	audit := newVoteAudit(c)
	locks := map[int]blockLock{}
	big, small := c.nodes[0], c.nodes[5]
	r := s57Partition(c, 90, map[int]int{5: 1, 6: 1}, big, small)
	fBig, fSmall := c.finalOf(big), c.finalOf(small)
	if fBig <= r.fork || fSmall > r.fork {
		t.Fatalf("setup: five final %d, two final %d, fork %d", fBig, fSmall, r.fork)
	}
	for _, n := range c.nodes {
		locks[n.index] = n.bvoter.Lock()
	}
	// The five must refuse the two's deep branch: fork point below finality.
	ids := c.chainIDs(small)[r.fork+1:]
	first := c.block(small, ids[0])
	blk, e := small.store.Block(c.ctx, ids[0])
	if e != nil {
		t.Fatal(e)
	}
	if e := big.store.AdmitBranch(c.ctx, core.ID(string(first.Header.Parent)), blk); e == nil || !strings.Contains(e.Error(), "fork_depth") {
		t.Fatalf("five admitted a branch below their finality: %v", e)
	}
	c.setGroups(nil)
	c.skipRejected, c.duplicate = true, false
	_, maxHead, _, _ := c.progress()
	slots := c.recoverWithin(4*s51R, maxHead, nil)
	t.Logf("5:2 for 90 slots: fork @%d, five final %d (head %d), two final %d (head %d); healed in %d slots; rejections %v",
		r.fork, fBig, r.headA, fSmall, r.headB, slots, c.rejectedBy)
	for _, id := range ids {
		if _, e := big.store.Block(c.ctx, id); e == nil {
			t.Fatal("the five stored a block of the branch below their finality")
		}
	}
	for _, n := range c.nodes {
		if l := n.bvoter.Lock(); l.Round < locks[n.index].Round {
			t.Fatalf("m%02d lock moved back r%d → r%d", n.index, locks[n.index].Round, l.Round)
		}
	}
	if len(audit.doubles) > 0 {
		t.Fatalf("honest double vote: %v", audit.doubles)
	}
}

// TestS57ForgedFinalityOnDeepBranch: the extension admits fork points, never
// proofs. Over a 90-slot 3:4 split, a 3-side member receives the 4-side's
// deep branch block by block (admitted through FinalForkDepth); a block of it
// re-signed by its real producer with a forged finality claim (5 commits,
// Finalized raised: it would lead the Score) is rejected by ValidateFinality
// and never stored, while the honest block is accepted.
func TestS57ForgedFinalityOnDeepBranch(t *testing.T) {
	c := s57Cluster(t, storage.SideBranchConfig{FinalForkDepth: s57Final})
	r := s57Partition(c, 90, s57Groups, c.nodes[0], c.nodes[3])
	a, b := c.nodes[0], c.nodes[3]
	ids := c.chainIDs(b)[r.fork+1:]
	var x composed.Envelope
	k := len(ids) - 1
	for ; k >= 0; k-- {
		if x = c.block(b, ids[k]); !composed.IsPlaceholder(x) {
			break
		}
	}
	for _, id := range ids[:k] {
		blk, e := b.store.Block(c.ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		if e := c.deliver(a, blk); e != nil {
			t.Fatalf("deep 4-side block to m00: %v", e)
		}
	}
	f, e := BlockVotesState(x)
	if e != nil {
		t.Fatal(e)
	}
	f.Commits = bytes.Repeat([]byte{0xff}, len(f.Commits))
	f.Prepares = bytes.Repeat([]byte{0xff}, len(f.Prepares))
	f.Finalized, f.Justified = f.Target, f.Target
	forged := x
	forged.Header.Finality, _ = json.Marshal(f)
	producer := c.nodes[indexOf(c, x.Header.Producer)]
	domain, payload, e := Signing(forged.Header)
	if e != nil {
		t.Fatal(e)
	}
	if forged.Proof, e = producer.signer.Sign(c.ctx, domain, payload); e != nil {
		t.Fatal(e)
	}
	fb, e := composed.Wrap(forged)
	if e != nil {
		t.Fatal(e)
	}
	parent := c.block(a, core.ID(string(x.Header.Parent)))
	if e := a.bvotes.ValidateFinality(c.ctx, parent, forged); e == nil {
		t.Fatal("forged finality accepted by ValidateFinality")
	}
	if e := c.deliver(a, fb); e == nil || !strings.Contains(e.Error(), "finality") {
		t.Fatalf("forged deep block: want finality rejection, got %v", e)
	}
	if _, e := a.store.Block(c.ctx, fb.ID()); e == nil {
		t.Fatal("forged block stored")
	}
	hb, e := b.store.Block(c.ctx, ids[k])
	if e != nil {
		t.Fatal(e)
	}
	if e := c.deliver(a, hb); e != nil {
		t.Fatalf("honest deep block: %v", e)
	}
	t.Logf("3:4 for 90 slots (fork @%d, depth %d): m00 admitted %d deep 4-side blocks; forged h%d by %s (claims final @%d) rejected; honest one stored", r.fork, r.depthA, k+1, x.Header.Height, x.Header.Producer, f.Finalized.Height)
}

func indexOf(c *cluster, producer []byte) int {
	for i, m := range c.members {
		if string(m.ID) == string(producer) {
			return i
		}
	}
	c.t.Fatalf("unknown producer %s", producer)
	return -1
}
