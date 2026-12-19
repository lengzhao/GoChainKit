package platform

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	assetcap "github.com/lengzhao/GoChainKit/cap/asset"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/shard"
	"github.com/lengzhao/GoChainKit/shard/accountpoa"
)

func layoutManifest(n uint64) *shard.Manifest {
	mf := &shard.Manifest{Version: shard.Version, Name: "layouts", GenesisTime: 1700000000}
	for s := range n {
		mf.Shards = append(mf.Shards, shard.Shard{ID: s + 1, Members: []shard.Member{{ID: fmt.Sprint("s", s), Key: shard.Key{Algorithm: shard.KeyAlgorithm, Bytes: bytes.Repeat([]byte{byte(s + 1)}, 32)}}}})
	}
	mf.Normalize()
	return mf
}

// TestLayoutsAgreeWithNeighborGenesis: every reference at height K that a
// shard expects is the genesis its neighbor actually builds, and the layout
// changes the shard binding.
func TestLayoutsAgreeWithNeighborGenesis(t *testing.T) {
	for _, n := range []uint64{1, 2, 7} {
		mf := layoutManifest(n)
		if e := mf.Validate(); e != nil {
			t.Fatal(e)
		}
		layouts, e := shard.Layouts(mf)
		if e != nil {
			t.Fatal(e)
		}
		plain, e := shard.Bindings(mf)
		if e != nil {
			t.Fatal(e)
		}
		for i := range mf.Shards {
			id := mf.Shards[i].ID
			l := layouts[id]
			if e = l.Validate(); e != nil || l.Delay != 30 || len(l.Chains) != int(n) {
				t.Fatalf("N=%d shard %d layout %+v: %v", n, id, l, e)
			}
			own, e := shard.BuildGenesis(mf, &mf.Shards[i], l)
			if e != nil {
				t.Fatal(e)
			}
			// Every shard, a root-only platform's included, runs with its
			// layout: the derived binding is the one nodes sign under.
			if !bytes.Equal(own.Binding, plain[i].Binding) {
				t.Fatalf("N=%d shard %d: layout and derived binding disagree", n, id)
			}
			env, err := composed.DecodeNeighbor(own.Neighbor)
			if err != nil || env.ID() != own.ID {
				t.Fatal("invalid genesis header", err)
			}
			for _, other := range layouts {
				if other.Genesis(id) != own.ID {
					t.Fatalf("N=%d shard %d expects another genesis of %d", n, other.Shard, id)
				}
			}
			// Every live direction is a manifest neighbor.
			for d := range shardcap.Directions {
				if edge := l.Edge(0, d); edge.State != shardcap.Absent && !slices.Contains(mf.Neighbors(id), edge.Neighbor) {
					t.Fatalf("N=%d shard %d direction %d: %d is no manifest neighbor", n, id, d, edge.Neighbor)
				}
			}
		}
	}
	// A second derivation (another node) yields identical layouts.
	a, _ := shard.Layouts(layoutManifest(7))
	b, _ := shard.Layouts(layoutManifest(7))
	for i := range a {
		if fmt.Sprint(*a[i]) != fmt.Sprint(*b[i]) {
			t.Fatal("layout derivation not deterministic")
		}
	}
}

// TestFeesEnterBindings: a chain's manifest fees are model consensus rules,
// so they change that chain's genesis binding, and the offline derivation
// agrees with what a node assembles from the generated graph.
func TestFeesEnterBindings(t *testing.T) {
	mf := layoutManifest(2)
	before, e := shard.Bindings(mf)
	if e != nil {
		t.Fatal(e)
	}
	if accountpoa.ModelFees(&mf.Shards[0]) != nil {
		t.Fatal("a manifest without fees yields a fee table")
	}
	mf.Shards[1].Fees = shard.Fees{Transfer: assetcap.Units(5), CrossTransfer: assetcap.Units(7), GasPrice: assetcap.Units(2)}
	got := accountpoa.ModelFees(&mf.Shards[1])
	if len(got) != 1 || got[0].From != 0 || got[0].Transfer != assetcap.Units(5) || got[0].CrossTransfer != assetcap.Units(7) || got[0].GasPrice != assetcap.Units(2) {
		t.Fatalf("fee table %+v", got)
	}
	after, e := shard.Bindings(mf)
	if e != nil {
		t.Fatal(e)
	}
	if bytes.Equal(before[1].Binding, after[1].Binding) {
		t.Fatal("fees did not change the binding of their chain")
	}
}
