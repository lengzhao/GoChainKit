package neighbor

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

// S5.10: with Peer.Descent the neighbor view selects exactly what
// shard.MajorityDescent selects over the same headers (the rule the
// neighbor's own fork choice runs), in every arrival order and after a
// restart; majority 0 is the score-only control.
func TestDescentViewMatchesSharedRule(t *testing.T) {
	ctx := context.Background()
	for _, majority := range []int{4, 0} {
		f := newMaj7()
		f.cfg.Neighbors[0].Majority, f.cfg.Neighbors[0].Descent = majority, true
		// The S5.4c double majority: X signed by 4 early and stopped, Y
		// three signers then three more (6) and longer; Z a third branch
		// forking from Y's middle with one signer.
		x := f.epochBranch(f.b2, "X", es{"m1", 0}, es{"m2", 0}, es{"m3", 0}, es{"m4", 0}, es{"m1", 0})
		y := f.epochBranch(f.b2, "Y", es{"m5", 0}, es{"m6", 0}, es{"m0", 0}, es{}, es{}, es{"m2", 0}, es{"m3", 0}, es{"m4", 0}, es{"m5", 0})
		z := f.epochBranch(y[3], "Z", es{"m6", 0}, es{}, es{}, es{}, es{}, es{}, es{})
		branches := [][]core.ID{x, y, z}
		want := map[int]core.ID{4: x[4], 0: z[6]}[majority]
		dir := t.TempDir()
		for i, order := range permutations(3) {
			path := filepath.Join(dir, fmt.Sprintf("%d.db", i))
			s, closeS := f.open(t, path, f.provider())
			for _, k := range order {
				b := branches[k]
				if _, e := s.Header(ctx, nbr, b[len(b)-1]); e != nil {
					t.Fatal(e)
				}
			}
			h := headOf(t, s)
			s.mu.Lock()
			c := s.chains[nbr]
			var leaves []core.ID
			for id := range c.leaves {
				leaves = append(leaves, id)
			}
			shared := shardcap.MajorityDescent(c.final.ID, leaves, c.descentNode, majority)
			s.mu.Unlock()
			if h.ID != want || shared != want {
				t.Fatalf("majority %d order %v: view %d shared %x want %x", majority, order, h.Height, []byte(shared)[:4], []byte(want)[:4])
			}
			closeS()
			off, closeOff := f.open(t, path)
			if h := headOf(t, off); h.ID != want {
				t.Fatalf("majority %d order %v after restart: %d", majority, order, h.Height)
			}
			closeOff()
		}
	}
}
