package powkv

import (
	"bytes"
	"context"
	chaincap "github.com/lengzhao/GoChainKit/cap/chain"
	"github.com/lengzhao/GoChainKit/core"
	"testing"
)

func TestSealedRoundTripAndCommitments(t *testing.T) {
	ctx := context.Background()
	p, err := New(Config{ChainID: "test"})
	if err != nil {
		t.Fatal(err)
	}
	g, s, err := p.Genesis(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if w, e := p.Work(g); e != nil || w.Sign() != 0 {
		t.Fatal(w, e)
	}
	d, err := p.Draft(ctx, g, nil)
	if err != nil {
		t.Fatal(err)
	}
	root, _ := p.CommitState(ctx, nil, s, nil)
	r := core.ExecutionResult{Parent: g.ID(), BlockID: d.ID(), StateRoot: root}
	b, err := p.Finalize(ctx, d, r)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := UnwrapBlock(b)
	if err != nil {
		t.Fatal(err)
	}
	rawID, err := raw.ID()
	if err != nil || core.ID(string(rawID[:])) != b.ID() {
		t.Fatal("optimized seal hash differs from canonical Block.ID", err)
	}
	again, err := p.Seal(ctx, b)
	if err != nil || again.ID() != b.ID() {
		t.Fatal("sealing valid proof changed identity", err)
	}
	policy, ok := p.(chaincap.BranchPolicy)
	if !ok || policy.PolicyID() != "cumulative-work/v1" {
		t.Fatal("powkv must expose the persisted branch policy identity")
	}
	genesisScore, err := policy.Score(ctx, nil, g, nil)
	if err != nil || len(genesisScore) != 0 {
		t.Fatal("genesis work score", genesisScore, err)
	}
	score, err := policy.Score(ctx, nil, b, []byte{1})
	if err != nil || !bytes.Equal(score, []byte{1, 1}) {
		t.Fatal("persisted cumulative score must remain big-endian", score, err)
	}
	w, err := p.Work(b)
	if err != nil || w.Int64() != 256 {
		t.Fatal(w, err)
	}
	parent, err := p.Parent(b)
	if err != nil || parent != g.ID() {
		t.Fatal("parent", err)
	}
	data, err := p.EncodeBlock(b)
	if err != nil {
		t.Fatal(err)
	}
	restored, err := p.DecodeBlock(data)
	if err != nil || restored.ID() != b.ID() {
		t.Fatal("codec", err)
	}
	r.BlockID = b.ID()
	if err = p.ValidateBlock(ctx, nil, g, b, r); err != nil {
		t.Fatal(err)
	}
	wrongRoot := []byte(r.StateRoot)
	wrongRoot[0] ^= 1
	r.StateRoot = core.Commitment(wrongRoot)
	if err = p.ValidateBlock(ctx, nil, g, b, r); err == nil {
		t.Fatal("accepted incorrect state root")
	}
	v, _ := UnwrapBlock(b)
	for {
		v.Nonce++
		bad, _ := WrapBlock(v)
		if _, e := p.Work(bad); e != nil {
			break
		}
	}
	bad, _ := WrapBlock(v)
	r.BlockID = bad.ID()
	if err = p.ValidateBlock(ctx, nil, g, bad, r); err == nil {
		t.Fatal("accepted bad proof")
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = p.Seal(cancelCtx, d); err == nil {
		t.Fatal("ignored cancellation")
	}
}

func TestGenesisHasNoParent(t *testing.T) {
	p, _ := New(Config{ChainID: "genesis"})
	g, _, _ := p.Genesis(context.Background())
	parent, err := p.Parent(g)
	if err != nil || parent != "" {
		t.Fatalf("genesis parent %x: %v", parent, err)
	}
	v, _ := UnwrapBlock(g)
	v.Nonce++
	forged, err := WrapBlock(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = p.Parent(forged); err == nil {
		t.Fatal("accepted forged genesis")
	}
}

func TestProtocolDeclaresSafeSideBranchPruning(t *testing.T) {
	p, err := New(Config{ChainID: "safe-prune"})
	if err != nil {
		t.Fatal(err)
	}
	capability, ok := p.(interface{ AllowsSideBranchPruning() bool })
	if !ok || !capability.AllowsSideBranchPruning() {
		t.Fatal("powkv should declare parent-only block references")
	}
}
