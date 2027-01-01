package storage

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"

	"github.com/lengzhao/GoChainKit/core"
)

func TestPruneCandidatesRespectFinalityAndWindow(t *testing.T) {
	graph := map[core.ID]branchNode{
		"g": {}, "a": {Parent: "g"}, "b": {Parent: "a"}, "c": {Parent: "b"},
		"d": {Parent: "c", Finalized: "c"}, "x": {Parent: "g"}, "y": {Parent: "x"},
	}
	got, err := pruneCandidates(context.Background(), graph, "d", 2)
	if err != nil {
		t.Fatal(err)
	}
	want := []core.ID{"a", "x"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	n := graph["d"]
	n.Finalized = ""
	graph["d"] = n
	got, err = pruneCandidates(context.Background(), graph, "d", 2)
	if err != nil || len(got) != 0 {
		t.Fatalf("without finality: %v, %v", got, err)
	}
}

func TestPruneKeepsLiveSnapshotAndRestart(t *testing.T) {
	ctx := context.Background()
	p := linearFormat{testprotocol.New("prune")}
	policy := heightPolicy{p: p, final: true}
	path := filepath.Join(t.TempDir(), "ledger.db")
	open := func() *KVStore {
		s, err := NewKV(KVConfig{NodeCacheBytes: -1}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p, Policy: policy})
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Start(ctx); err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	ids := pruneTestChain(t, s, p)
	head := ids[len(ids)-1]
	live, err := s.Snapshot(ctx, ids[0])
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err = s.Prune(cancelled, 2); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled prune: %v", err)
	}
	before, err := s.Snapshot(ctx, ids[0])
	if err != nil {
		t.Fatalf("cancelled prune removed state: %v", err)
	}
	before.Close()
	var damaged statetree.NodeID
	var encoded []byte
	if err = s.db.Update(ctx, func(tx capstorage.Writer) error {
		if e := get(tx, "stateRoots", []byte(head), &damaged); e != nil {
			return e
		}
		var e error
		encoded, e = tx.Get("nodes", damaged[:])
		if e != nil {
			return e
		}
		return tx.Delete("nodes", damaged[:])
	}); err != nil {
		t.Fatal(err)
	}
	if err = s.Prune(ctx, 2); err == nil {
		t.Fatal("missing retained node accepted")
	}
	before, err = s.Snapshot(ctx, ids[0])
	if err != nil {
		t.Fatalf("failed prune removed state: %v", err)
	}
	before.Close()
	if err = s.db.Update(ctx, func(tx capstorage.Writer) error { return tx.Put("nodes", damaged[:], encoded) }); err != nil {
		t.Fatal(err)
	}
	if err = s.Prune(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Snapshot(ctx, ids[0]); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("old state: %v", err)
	}
	if value, err := live.Get(ctx, []byte("a")); err != nil || string(value) != "a" {
		t.Fatalf("live snapshot: %q, %v", value, err)
	}
	countNodes := func() int {
		t.Helper()
		n := 0
		if err := s.view(ctx, func(tx capstorage.Reader) error {
			return tx.Scan("nodes", nil, func(_, _ []byte) error { n++; return nil })
		}); err != nil {
			t.Fatal(err)
		}
		return n
	}
	pinnedCount := countNodes()
	live.Close()
	retained, err := s.Snapshot(ctx, ids[1])
	if err != nil {
		t.Fatalf("window state: %v", err)
	}
	retained.Close()
	if err = s.Prune(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if n := countNodes(); n >= pinnedCount {
		t.Fatalf("unreachable nodes not reclaimed: before %d, after %d", pinnedCount, n)
	}
	if err = s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	s = open()
	defer s.Stop(ctx)
	if got, err := s.Head(ctx); err != nil || got != head {
		t.Fatalf("recovered head %v, %v", got, err)
	}
}

func TestPruneAllowsReorgAboveFinality(t *testing.T) {
	ctx := context.Background()
	p := linearFormat{testprotocol.New("prune-reorg")}
	policy := delayedFinalityPolicy{heightPolicy{p: p}}
	s, err := openMemory(KVDeps{Protocol: p, Policy: policy})
	if err != nil {
		t.Fatal(err)
	}
	head, err := s.Head(ctx)
	if err != nil {
		t.Fatal(err)
	}
	build := func(parent core.ID, label string) core.ID {
		t.Helper()
		pb, e := s.Block(ctx, parent)
		if e != nil {
			t.Fatal(e)
		}
		draft, e := p.Draft(ctx, pb, []core.Transaction{testprotocol.Tx{Label: label, Body: []byte(label)}})
		if e != nil {
			t.Fatal(e)
		}
		snap, e := s.Snapshot(ctx, parent)
		if e != nil {
			t.Fatal(e)
		}
		result, e := (testprotocol.Executor{P: p}).Execute(ctx, snap, draft)
		snap.Close()
		if e != nil {
			t.Fatal(e)
		}
		block, e := p.Finalize(ctx, draft, result)
		if e != nil {
			t.Fatal(e)
		}
		result.BlockID = block.ID()
		if _, e = s.Import(ctx, parent, block, result); e != nil {
			t.Fatal(e)
		}
		return block.ID()
	}
	for _, label := range []string{"a", "b", "c", "d", "certify"} {
		head = build(head, label)
	}
	fork := head
	head = build(head, "f")
	if err = s.Prune(ctx, 2); err != nil {
		t.Fatal(err)
	}
	side := build(fork, "side")
	side = build(side, "side2")
	got, err := s.Head(ctx)
	if err != nil || got != side {
		t.Fatalf("reorg head %v, %v; old %v", got, err, head)
	}
	snap, err := s.Snapshot(ctx, side)
	if err != nil {
		t.Fatal(err)
	}
	defer snap.Close()
	if v, err := snap.Get(ctx, []byte("side2")); err != nil || string(v) != "side2" {
		t.Fatalf("reorganized state %q, %v", v, err)
	}
}

type pruneSafeFormat struct{ linearFormat }

func (pruneSafeFormat) AllowsSideBranchPruning() bool { return true }

type pruneSafePolicy struct{ heightPolicy }

func (pruneSafePolicy) AllowsSideBranchPruning() bool { return true }

func TestPruneRemovesExpiredSideBranchWhenBothOptIn(t *testing.T) {
	ctx := context.Background()
	p := pruneSafeFormat{linearFormat{testprotocol.New("prune-side")}}
	policy := pruneSafePolicy{heightPolicy{p: p.linearFormat, final: true}}
	path := filepath.Join(t.TempDir(), "side.db")
	open := func() *KVStore {
		s, e := NewKV(KVConfig{NodeCacheBytes: -1}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p, Policy: policy})
		if e != nil {
			t.Fatal(e)
		}
		if e = s.Start(ctx); e != nil {
			t.Fatal(e)
		}
		return s
	}
	s := open()
	build := func(parent core.ID, label string) core.ID {
		t.Helper()
		pb, e := s.Block(ctx, parent)
		if e != nil {
			t.Fatal(e)
		}
		draft, e := p.Draft(ctx, pb, []core.Transaction{testprotocol.Tx{Label: label, Body: []byte(label)}})
		if e != nil {
			t.Fatal(e)
		}
		snap, e := s.Snapshot(ctx, parent)
		if e != nil {
			t.Fatal(e)
		}
		result, e := (testprotocol.Executor{P: p}).Execute(ctx, snap, draft)
		snap.Close()
		if e != nil {
			t.Fatal(e)
		}
		block, e := p.Finalize(ctx, draft, result)
		if e != nil {
			t.Fatal(e)
		}
		result.BlockID = block.ID()
		if _, e = s.Import(ctx, parent, block, result); e != nil {
			t.Fatal(e)
		}
		return block.ID()
	}
	g, _ := s.Head(ctx)
	head := build(g, "main1")
	side := build(g, "side1")
	side = build(side, "side2")
	live, e := s.Snapshot(ctx, side)
	if e != nil {
		t.Fatal(e)
	}
	for _, label := range []string{"main2", "main3", "main4", "main5"} {
		head = build(head, label)
	}
	if e = s.Prune(ctx, 1); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Block(ctx, side); !errors.Is(e, core.ErrNotFound) {
		t.Fatalf("side block still available: %v", e)
	}
	if value, e := live.Get(ctx, []byte("side2")); e != nil || string(value) != "side2" {
		t.Fatalf("pinned side state: %q %v", value, e)
	}
	live.Close()
	if e = s.Stop(ctx); e != nil {
		t.Fatal(e)
	}
	s = open()
	defer s.Stop(ctx)
	if got, e := s.Head(ctx); e != nil || got != head {
		t.Fatalf("head after restart: %v %v", got, e)
	}
}

func TestPruneCancellationWhileWaitingForImport(t *testing.T) {
	p := linearFormat{testprotocol.New("prune-wait")}
	s, e := openMemory(KVDeps{Protocol: p, Policy: heightPolicy{p: p, final: true}})
	if e != nil {
		t.Fatal(e)
	}
	s.pruneMu.RLock()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Prune(ctx, 1) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v", err)
		}
	case <-time.After(time.Second):
		s.pruneMu.RUnlock()
		<-done
		t.Fatal("prune ignored cancellation while waiting")
	}
	s.pruneMu.RUnlock()
}

func TestPruneRetainsSideBlocksWithoutProtocolPromise(t *testing.T) {
	ctx := context.Background()
	p := linearFormat{testprotocol.New("prune-no-promise")}
	policy := pruneSafePolicy{heightPolicy{p: p, final: true}}
	s, e := openMemory(KVDeps{Protocol: p, Policy: policy})
	if e != nil {
		t.Fatal(e)
	}
	build := func(parent core.ID, label string) core.ID {
		t.Helper()
		b, e := s.Block(ctx, parent)
		if e != nil {
			t.Fatal(e)
		}
		draft, e := p.Draft(ctx, b, []core.Transaction{testprotocol.Tx{Label: label}})
		if e != nil {
			t.Fatal(e)
		}
		snap, e := s.Snapshot(ctx, parent)
		if e != nil {
			t.Fatal(e)
		}
		result, e := (testprotocol.Executor{P: p}).Execute(ctx, snap, draft)
		snap.Close()
		if e != nil {
			t.Fatal(e)
		}
		block, e := p.Finalize(ctx, draft, result)
		if e != nil {
			t.Fatal(e)
		}
		result.BlockID = block.ID()
		if _, e = s.Import(ctx, parent, block, result); e != nil {
			t.Fatal(e)
		}
		return block.ID()
	}
	g, _ := s.Head(ctx)
	head := build(g, "main1")
	side := build(g, "side1")
	for _, label := range []string{"main2", "main3", "main4"} {
		head = build(head, label)
	}
	if e = s.Prune(ctx, 1); e != nil {
		t.Fatal(e)
	}
	if _, e = s.Block(ctx, side); e != nil {
		t.Fatalf("side block lost without protocol promise: %v", e)
	}
}

func pruneTestChain(t *testing.T, s *KVStore, p linearFormat) []core.ID {
	t.Helper()
	ctx := t.Context()
	head, _ := s.Head(ctx)
	var ids []core.ID
	for _, label := range []string{"a", "b", "c", "d"} {
		parent, err := s.Block(ctx, head)
		if err != nil {
			t.Fatal(err)
		}
		draft, err := p.Draft(ctx, parent, []core.Transaction{testprotocol.Tx{Label: label, Body: []byte(label)}})
		if err != nil {
			t.Fatal(err)
		}
		snap, err := s.Snapshot(ctx, head)
		if err != nil {
			t.Fatal(err)
		}
		result, err := (testprotocol.Executor{P: p}).Execute(ctx, snap, draft)
		snap.Close()
		if err != nil {
			t.Fatal(err)
		}
		block, err := p.Finalize(ctx, draft, result)
		if err != nil {
			t.Fatal(err)
		}
		result.BlockID = block.ID()
		if _, err = s.Import(ctx, head, block, result); err != nil {
			t.Fatal(err)
		}
		head = block.ID()
		ids = append(ids, head)
	}
	return ids
}

func TestAutomaticPrune(t *testing.T) {
	p := linearFormat{testprotocol.New("auto-prune")}
	deps := KVDeps{Backend: testbackend.Bolt(t, filepath.Join(t.TempDir(), "store.db")), Protocol: p, Policy: heightPolicy{p: p, final: true}}
	if _, e := NewKV(KVConfig{AutoPruneInterval: "1s"}, deps); e == nil {
		t.Fatal("missing retain window accepted")
	}
	s, err := NewKV(KVConfig{AutoPruneInterval: "20ms", AutoPruneRetain: 2}, deps)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err = s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(context.Background())
	ids := pruneTestChain(t, s, p)
	deadline := time.Now().Add(5 * time.Second)
	for {
		snap, e := s.Snapshot(ctx, ids[0])
		if errors.Is(e, core.ErrNotFound) {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		snap.Close()
		if time.Now().After(deadline) {
			t.Fatal("old snapshot retained")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err = s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.pruneDone:
	default:
		t.Fatal("pruner still running")
	}
}
