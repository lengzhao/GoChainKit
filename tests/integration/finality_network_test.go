package integration

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	poa "github.com/lengzhao/GoChainKit/protocol/composed/poa"
)

// Finality over the real libp2p transport and router: four members vote on
// consensus/vote/v1, certificates reach the next proposer and every node
// finalizes the same blocks. Losing one member keeps finality (3 of 4 is a
// quorum), losing two stalls it while blocks continue, and restarted members
// resume from their persisted vote locks so finality catches up.
func TestAuthorityFinalityOverNetwork(t *testing.T) {
	ctx := context.Background()
	var now atomic.Int64
	now.Store(authorityGenesis)
	clock := func() time.Time { return time.Unix(now.Load(), 0) }
	keys := make([]ed25519.PrivateKey, 4)
	for i := range keys {
		seed := make([]byte, 32)
		seed[0] = byte(i + 1)
		keys[i] = ed25519.NewKeyFromSeed(seed)
	}
	owner := [32]byte{1}
	dir := t.TempDir()
	nodes := make([]*authorityNode, 4)
	start := func(i int) {
		nodes[i] = startAuthority(t, filepath.Join(dir, fmt.Sprint(i)), i, clock, keys, authorityModel(t, owner), true)
	}
	for i := range nodes {
		start(i)
	}
	online := map[int]bool{0: true, 1: true, 2: true, 3: true}
	mesh := func() {
		for i := range nodes {
			for j := range i {
				if online[i] && online[j] {
					if e := nodes[i].network.Connect(ctx, nodes[j].network.Addresses()[0]); e != nil {
						t.Fatal(e)
					}
				}
			}
		}
	}
	mesh()
	live := func() []*authorityNode {
		var out []*authorityNode
		for i, n := range nodes {
			if online[i] {
				out = append(out, n)
			}
		}
		return out
	}
	header := func(n *authorityNode) composed.Envelope {
		id, e := n.ledger.Head(ctx)
		if e != nil {
			t.Fatal(e)
		}
		b, e := n.ledger.Block(ctx, id)
		if e != nil {
			t.Fatal(e)
		}
		v, e := composed.Unwrap(b)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	finalized := func(n *authorityNode) poa.Checkpoint {
		f, e := poa.HeaderFinality(header(n))
		if e != nil {
			t.Fatal(e)
		}
		return f.Finalized
	}
	seen := map[uint64]string{}
	arrived := map[core.ID]uint64{} // slot at which a head was first seen
	check := func() {
		for _, n := range live() {
			f := finalized(n)
			if prior, ok := seen[f.Height]; ok && prior != string(f.ID) {
				t.Fatalf("conflicting finalized block at height %d", f.Height)
			}
			seen[f.Height] = string(f.ID)
		}
	}
	// step advances one slot and waits until the live nodes settle: they
	// share one head, every member voted for it and the head stayed put for
	// a few polls (offline proposers' heights fill under timeout certificates
	// when a quorum is live, so one slot may add several heights).
	step := func() {
		now.Add(1)
		var last core.ID
		stable := 0
		authorityWait(t, live(), func() bool {
			ns := live()
			h := header(ns[0])
			for _, n := range ns[1:] {
				if header(n).ID() != h.ID() {
					stable = 0
					return false
				}
			}
			for _, n := range ns {
				if target, _ := n.voter.Lock(); target < h.Header.Height {
					stable = 0
					return false
				}
			}
			// With a quorum live, the next proposer must hold the head's
			// certificate before the slot ends, as the 03 step did.
			// The fake clock must not pass a deadline only because a slow
			// (race, loaded CI) proposer has not produced yet: with a quorum,
			// wait for every due height, except an offline proposer's, which
			// is filled one slot later under a timeout certificate.
			//
			// A restarted member may also have signed a fill block in a
			// higher view that lost to the justified normal block (consensus.md
			// §4, CV-14). Its sealer record then refuses every position of the
			// chain's lower view (§3.5), so like an offline proposer its height
			// is filled under a timeout certificate once the deadline passes.
			slot := uint64(now.Load() - authorityGenesis)
			due := poa.Proposer(h.Header.Height+1, h.Header.View, len(nodes))
			producing := online[due]
			if producing {
				if view, _ := nodes[due].sealer.Signed(); view > h.Header.View {
					producing = false
				}
			}
			// The fill's deadline runs from the later of the head's arrival
			// and the next height's slot (consensus.md §3.2), so a head that
			// arrived while catching up a backlog gets a full slot first.
			if _, ok := arrived[h.ID()]; !ok {
				arrived[h.ID()] = slot
			}
			if len(ns) >= poa.Quorum(len(nodes)) && h.Header.Height < slot && (producing || max(arrived[h.ID()], h.Header.Height+1) < slot) {
				stable = 0
				return false
			}
			// A missing proposer's height is filled by proposer(h+1, v+1).
			next := due
			if !producing {
				next = poa.Proposer(h.Header.Height+1, h.Header.View+1, len(nodes))
			}
			if len(ns) >= poa.Quorum(len(nodes)) && online[next] && !nodes[next].choice.Certified(core.ID(h.ID())) {
				stable = 0
				return false
			}
			if h.ID() != last {
				last, stable = h.ID(), 0
				return false
			}
			stable++
			time.Sleep(20 * time.Millisecond)
			return stable >= 5
		})
		check()
	}
	progress := func(label string) (uint64, uint64) {
		h := header(live()[0]).Header.Height
		f := finalized(live()[0]).Height
		for _, n := range live() {
			f = min(f, finalized(n).Height)
		}
		t.Logf("%-24s head %d finalized %d", label, h, f)
		return h, f
	}
	for range 8 {
		step()
	}
	h, f := progress("4 members")
	if h != 8 || f+2 < h {
		t.Fatalf("finality lags: head %d finalized %d", h, f)
	}
	nodes[3].stop(t)
	online[3] = false
	for range 8 {
		step()
	}
	h, f = progress("3 of 4 members")
	if f+3 < h {
		t.Fatalf("finality must continue with a quorum: head %d finalized %d", h, f)
	}
	nodes[2].stop(t)
	online[2] = false
	stalled := f
	for range 8 {
		step()
	}
	h, f = progress("2 of 4 members")
	// No quorum: neither finality nor timeout certificates. The chain stops
	// at the first height of an offline proposer instead of skipping it.
	if f > stalled+2 || h > stalled+6 {
		t.Fatalf("expected a stall without quorum: head %d finalized %d (was %d)", h, f, stalled)
	}
	for _, i := range []int{2, 3} {
		start(i)
		if target, _ := nodes[i].voter.Lock(); target == 0 {
			t.Fatalf("member %d lost its vote lock", i)
		}
		online[i] = true
	}
	mesh()
	for range 6 {
		step()
	}
	h, f = progress("restarted")
	if slot := uint64(now.Load() - authorityGenesis); h+2 < slot {
		t.Fatalf("restarted chain did not catch up with the slot clock: head %d slot %d", h, slot)
	}
	if f+2 < h || f <= stalled+2 {
		t.Fatalf("finality did not catch up: head %d finalized %d", h, f)
	}
}
