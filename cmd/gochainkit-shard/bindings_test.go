package main

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"

	"github.com/lengzhao/GoChainKit/protocol/composed"
	"github.com/lengzhao/GoChainKit/shard"
)

func layoutManifest(n uint64) *shard.Manifest {
	mf := &shard.Manifest{Version: shard.Version, Name: "layouts", ShardCount: n, GenesisTime: 1700000000}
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
		layouts, e := Layouts(mf)
		if e != nil {
			t.Fatal(e)
		}
		plain, e := Bindings(mf)
		if e != nil {
			t.Fatal(e)
		}
		for i, l := range layouts {
			if e = l.Validate(); e != nil || l.Delay != 30 || len(l.Activation) != int(n) {
				t.Fatalf("N=%d shard %d layout %+v: %v", n, i, l, e)
			}
			own, e := genesis(mf, &mf.Shards[i], l, nil)
			if e != nil {
				t.Fatal(e)
			}
			// Multi-shard bindings are those of the layout nodes run with; a
			// one-shard platform runs as a plain chain without a layout.
			if bytes.Equal(own.Header.Binding, plain[i].Binding) != (n > 1) {
				t.Fatalf("N=%d shard %d: layout and derived binding disagree", n, i)
			}
			b, _ := composed.Wrap(own)
			for _, other := range layouts {
				if other.Genesis[i] != b.ID() {
					t.Fatalf("N=%d shard %d expects another genesis of %d", n, other.Shard, i)
				}
			}
			// Every live direction is a manifest neighbor.
			for d := range shardcap.Directions {
				if edge := l.Edge(0, d); edge.State != shardcap.Absent && !slices.Contains(mf.Neighbors(uint64(i+1)), edge.Neighbor) {
					t.Fatalf("N=%d shard %d direction %d: %d is no manifest neighbor", n, i, d, edge.Neighbor)
				}
			}
		}
	}
	// A second derivation (another node) yields identical layouts.
	a, _ := Layouts(layoutManifest(7))
	b, _ := Layouts(layoutManifest(7))
	for i := range a {
		if fmt.Sprint(a[i]) != fmt.Sprint(b[i]) {
			t.Fatal("layout derivation not deterministic")
		}
	}
}

// TestFeesEnterBindings: a chain's manifest fees are model consensus rules,
// so they change that chain's genesis binding, and the offline derivation
// agrees with what a node assembles from the generated graph.
func TestFeesEnterBindings(t *testing.T) {
	mf := layoutManifest(2)
	before, e := Bindings(mf)
	if e != nil {
		t.Fatal(e)
	}
	if feeTable(&mf.Shards[0]) != nil {
		t.Fatal("a manifest without fees yields a fee table")
	}
	mf.Shards[1].Fees = shard.Fees{Transfer: 5, CrossTransfer: 7, GasPrice: 2}
	got := feeTable(&mf.Shards[1])
	if len(got) != 1 || got[0].From != 0 || got[0].Transfer != 5 || got[0].CrossTransfer != 7 || got[0].GasPrice != 2 {
		t.Fatalf("fee table %+v", got)
	}
	after, e := Bindings(mf)
	if e != nil {
		t.Fatal(e)
	}
	if bytes.Equal(before[1].Binding, after[1].Binding) {
		t.Fatal("fees did not change the binding of their chain")
	}
}
