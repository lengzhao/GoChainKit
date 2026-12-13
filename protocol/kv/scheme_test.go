package kv

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/statetree"
)

// Flat chains must keep their identity forever; these values were produced
// before state-tree/v1 existed.
func TestFlatGenesisIsStable(t *testing.T) {
	p, _ := New(Config{ChainID: "golden"})
	g, _, _ := p.Genesis(context.Background())
	if got := hex.EncodeToString([]byte(g.ID())); got != "2185952d17db2f0106134b0502a0a32c47e0f5bfb5a48a3dc56033360fc9ac4d" {
		t.Fatal("flat genesis changed:", got)
	}
	if p.Protocol().Version != "1" {
		t.Fatal(p.Protocol())
	}
}

func TestStateTreeScheme(t *testing.T) {
	ctx := context.Background()
	flat, _ := New(Config{ChainID: "scheme"})
	tree, err := New(Config{ChainID: "scheme", StateCommitment: "state-tree/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(Config{ChainID: "scheme", StateCommitment: "bogus"}); err == nil {
		t.Fatal("unknown scheme accepted")
	}
	if tree.Protocol().Version != "2" || tree.Protocol() == flat.Protocol() {
		t.Fatal("scheme not bound into descriptor", tree.Protocol())
	}
	fg, _, _ := flat.Genesis(ctx)
	tg, _, _ := tree.Genesis(ctx)
	if fg.ID() == tg.ID() {
		t.Fatal("schemes share a genesis")
	}
	tb, _ := UnwrapBlock(tg)
	if tb.Header.Version != 2 || tb.Header.StateRoot != Hash(statetree.EmptyRoot) {
		t.Fatalf("tree genesis header %+v", tb.Header)
	}
	// The commitment is the state-tree root, whatever reader the base is.
	state := map[string][]byte{"a": []byte("1"), "b": []byte("2")}
	writes := map[string][]byte{"c": []byte("3")}
	nodes := statetree.MapStore{}
	treeRoot, created, _ := statetree.Apply(ctx, nodes, statetree.EmptyRoot, state, nil)
	nodes.Put(created)
	fromTree, err := tree.CommitState(ctx, statetree.NewReader(nodes, treeRoot, ""), writes, []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	fromMap, _ := tree.CommitState(ctx, core.NewMapState(state, ""), writes, []string{"a"})
	want, _ := statetree.Commit(ctx, nil, map[string][]byte{"b": []byte("2"), "c": []byte("3")}, nil)
	if fromTree != fromMap || fromTree != core.Commitment(string(want[:])) {
		t.Fatal("tree commitment differs by base reader")
	}
	// A block of one scheme is not a valid child under the other.
	child, err := flat.Draft(ctx, fg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tree.ValidateCandidate(ctx, nil, tg, child); err == nil {
		t.Fatal("flat block accepted by tree protocol")
	} else if !strings.Contains(err.Error(), "protocol") {
		t.Fatal("rejected for the wrong reason:", err)
	}
}
