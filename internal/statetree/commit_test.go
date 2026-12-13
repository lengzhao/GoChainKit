package statetree

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
)

// The incremental path (tree-backed base) and the materializing fallback
// (any other reader) must agree with a from-scratch build for any history.
func TestCommitIncrementalMatchesScratch(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	s := MapStore{}
	root := EmptyRoot
	model := map[string][]byte{}
	for step := 0; step < 200; step++ {
		writes := map[string][]byte{}
		var deletes []string
		for i := 0; i < 1+r.Intn(5); i++ {
			k := fmt.Sprintf("k%03d", r.Intn(150))
			if _, ok := writes[k]; ok || contains(deletes, k) {
				continue
			}
			if r.Intn(4) == 0 {
				deletes = append(deletes, k)
			} else {
				writes[k] = []byte(fmt.Sprint(step))
			}
		}
		base := NewReader(s, root, "")
		incremental, err := Commit(ctx, base, writes, deletes)
		if err != nil {
			t.Fatal(err)
		}
		fallback, err := Commit(ctx, core.NewMapState(model, ""), writes, deletes)
		if err != nil {
			t.Fatal(err)
		}
		if model, err = core.ApplyStateChanges(ctx, model, writes, deletes); err != nil {
			t.Fatal(err)
		}
		scratch, err := Commit(ctx, nil, model, nil)
		if err != nil {
			t.Fatal(err)
		}
		if incremental != scratch || fallback != scratch {
			t.Fatalf("step %d: incremental %x fallback %x scratch %x", step, incremental[:4], fallback[:4], scratch[:4])
		}
		root = apply(t, s, root, writes, deletes...)
		if root != scratch {
			t.Fatal("Apply and Commit disagree")
		}
	}
	if empty, _ := Commit(ctx, nil, nil, nil); empty != EmptyRoot {
		t.Fatal("empty state must commit to EmptyRoot")
	}
}
