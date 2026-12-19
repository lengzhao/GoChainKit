package storage

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	pow "github.com/lengzhao/GoChainKit/protocol/powkv"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
)

func TestBranchLinkEncoding(t *testing.T) {
	l := branchLink{Parent: "p", Height: 1 << 40, Score: []byte{0, 1, 2}, Finalized: "f", Txs: 7, Receipts: 3}
	got, err := decodeLink(encodeLink(l))
	if err != nil || !reflect.DeepEqual(got, l) {
		t.Fatal(got, err)
	}
	enc := encodeLink(l)
	for _, bad := range [][]byte{nil, {2}, enc[:len(enc)-1], append(bytes.Clone(enc), 0)} {
		if _, err := decodeLink(bad); err == nil {
			t.Fatalf("accepted %x", bad)
		}
	}
}

func TestBranchViewAncestry(t *testing.T) {
	v := mapView(forkGraph())
	for _, c := range []struct {
		a, b core.ID
		want bool
	}{{"g", "y", true}, {"a", "c", true}, {"b", "y", false}, {"y", "y", true}, {"c", "a", false}, {"missing", "c", false}} {
		if got, err := v.isAncestor(c.a, c.b); err != nil || got != c.want {
			t.Fatal(c, got, err)
		}
	}
	if f, err := v.forkPoint("c", "y"); err != nil || f != "a" {
		t.Fatal(f, err)
	}
	if seg, err := v.segment("y", "a"); err != nil || !reflect.DeepEqual(seg, []core.ID{"y", "x"}) {
		t.Fatal(seg, err)
	}
	// Repeats are found on the candidate's own ancestry only.
	if err := v.checkRepeated("", "y", map[core.ID]storedTransaction{"t1": {}}); err == nil {
		t.Fatal("repeat of ancestor transaction accepted")
	}
	if err := v.checkRepeated("", "y", map[core.ID]storedTransaction{"t2": {}}); err != nil {
		t.Fatal(err)
	}
}

// powChain imports n main blocks on genesis and returns their IDs (index =
// height; [0] is genesis).
func powChain(t *testing.T, p consensuscap.WorkProtocol, s *KVStore, n int) []core.ID {
	t.Helper()
	ctx := context.Background()
	g, _ := s.Head(ctx)
	ids := []core.ID{g}
	for i := 1; i <= n; i++ {
		b, r := powChild(t, p, s, ids[i-1], uint64(i), "main")
		if _, err := s.Import(ctx, ids[i-1], b, r); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, b.ID())
	}
	return ids
}

func corruptBranch(t *testing.T, s *KVStore, id core.ID) []byte {
	t.Helper()
	var saved []byte
	if err := s.db.Update(context.Background(), func(tx capstorage.Writer) error {
		// The result is read only when a block's assembled record is loaded.
		saved, _ = tx.Get("results", []byte(id))
		return tx.Put("results", []byte(id), []byte("corrupt"))
	}); err != nil {
		t.Fatal(err)
	}
	return saved
}

// Imports and side admission must read only the records above the fork point:
// a corrupt canonical record deep below the head is never loaded, and the
// link and canonical height indexes follow extensions and reorgs.
func TestBranchImportIsIndependentOfHeight(t *testing.T) {
	ctx := context.Background()
	p, _ := pow.New(pow.Config{ChainID: "height"})
	s, err := NewKV(KVConfig{SideBranches: SideBranchConfig{MaxForkDepth: 4}}, KVDeps{Backend: testbackend.Bolt(t, filepath.Join(t.TempDir(), "l.db")), Protocol: p})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(ctx)
	ids := powChain(t, p, s, 12)
	corruptBranch(t, s, ids[3])
	// Extend the head, then fork two below it and overtake.
	b, r := powChild(t, p, s, ids[12], 13, "main")
	if _, err := s.Import(ctx, ids[12], b, r); err != nil {
		t.Fatal(err)
	}
	ids = append(ids, b.ID())
	parent := ids[11]
	var side []core.ID
	for h := 12; h <= 14; h++ {
		blk, res := powChild(t, p, s, parent, uint64(h), "side")
		if err := s.AdmitBranch(ctx, parent, blk); err != nil {
			t.Fatal(h, err)
		}
		change, err := s.Import(ctx, parent, blk, res)
		if err != nil {
			t.Fatal(h, err)
		}
		if h == 14 && (change.NewHead != blk.ID() || len(change.Detached) != 2 || len(change.Attached) != 3) {
			t.Fatalf("wrong reorg %+v", change)
		}
		parent = blk.ID()
		side = append(side, blk.ID())
	}
	if err := s.view(ctx, func(tx capstorage.Reader) error {
		for h, want := range append(append([]core.ID{}, ids[:12]...), side...) {
			got, err := getCanonical(tx, uint64(h))
			if err != nil || got != want {
				return fmt.Errorf("canonical[%d] = %x, want %x (%v)", h, got, want, err)
			}
		}
		if _, err := getCanonical(tx, 15); err != core.ErrNotFound {
			return fmt.Errorf("stale canonical height: %v", err)
		}
		l, err := getLink(tx, ids[13])
		if err != nil || l.Height != 13 || l.Parent != ids[12] {
			return fmt.Errorf("side link %+v %v", l, err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Start deep-checks only the reorg window and side blocks; a corrupt record
// below the window is left to the full check (fullBranchCheck, VerifyAll).
// Structural damage anywhere is always found.
func TestBranchStartBoundedAndFullCheck(t *testing.T) {
	ctx := context.Background()
	p, _ := pow.New(pow.Config{ChainID: "bounded"})
	path := filepath.Join(t.TempDir(), "l.db")
	cfg := KVConfig{SideBranches: SideBranchConfig{MaxForkDepth: 3}}
	open := func(c KVConfig) (*KVStore, error) {
		s, err := NewKV(c, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p})
		if err != nil {
			t.Fatal(err)
		}
		return s, s.Start(ctx)
	}
	s, err := open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ids := powChain(t, p, s, 10)
	sideBlock, sr := powChild(t, p, s, ids[9], 10, "side")
	if _, err := s.Import(ctx, ids[9], sideBlock, sr); err != nil {
		t.Fatal(err)
	}
	s.Stop(ctx)
	mutate := func(fn func(tx capstorage.Writer) error) {
		t.Helper()
		db, err := testbackend.Bolt(t, path).Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, fn); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}
	expectStart := func(name string, c KVConfig, ok bool) {
		t.Helper()
		s, err := open(c)
		if err == nil {
			s.Stop(ctx)
		}
		if (err == nil) != ok {
			t.Fatalf("%s: start error %v, want ok=%v", name, err, ok)
		}
	}
	full := cfg
	full.FullBranchCheck = true
	expectStart("intact", cfg, true)
	expectStart("intact full", full, true)

	var saved []byte
	deep := ids[2]
	// Format 5 keeps a block's score only in its link.
	mutate(func(tx capstorage.Writer) error {
		l, err := getLink(tx, deep)
		if err != nil {
			return err
		}
		saved, _ = tx.Get(linksNS, []byte(deep))
		l.Score = []byte{9, 9}
		return tx.Put(linksNS, []byte(deep), encodeLink(l))
	})
	expectStart("deep record, bounded", cfg, true)
	expectStart("deep record, full", full, false)
	s, err = open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyAll(ctx); err == nil || !strings.Contains(err.Error(), "branch") {
		t.Fatal("VerifyAll missed a corrupt deep branch record:", err)
	}
	s.Stop(ctx)
	mutate(func(tx capstorage.Writer) error { return tx.Put(linksNS, []byte(deep), saved) })
	mutate(func(tx capstorage.Writer) error {
		saved, _ = tx.Get("results", []byte(deep))
		return tx.Put("results", []byte(deep), []byte("corrupt"))
	})
	expectStart("deep result, bounded", cfg, true)
	expectStart("deep result, full", full, false)
	mutate(func(tx capstorage.Writer) error { return tx.Put("results", []byte(deep), saved) })

	for _, c := range []struct {
		name string
		fn   func(tx capstorage.Writer) error
	}{
		{"window score", func(tx capstorage.Writer) error {
			l, err := getLink(tx, ids[8])
			if err != nil {
				return err
			}
			l.Score = []byte{9, 9}
			return tx.Put(linksNS, []byte(ids[8]), encodeLink(l))
		}},
		{"window result", func(tx capstorage.Writer) error {
			var r core.ExecutionResult
			if err := get(tx, "results", []byte(ids[8]), &r); err != nil {
				return err
			}
			r.StateRoot = "forged"
			return put(tx, "results", []byte(ids[8]), r)
		}},
		{"side block transaction count", func(tx capstorage.Writer) error {
			l, err := getLink(tx, sideBlock.ID())
			if err != nil {
				return err
			}
			l.Txs++
			return tx.Put(linksNS, []byte(sideBlock.ID()), encodeLink(l))
		}},
		{"missing result", func(tx capstorage.Writer) error { return tx.Delete("results", []byte(ids[1])) }},
		{"deep link height", func(tx capstorage.Writer) error {
			l, err := getLink(tx, ids[2])
			if err != nil {
				return err
			}
			l.Height = 7
			return tx.Put(linksNS, []byte(ids[2]), encodeLink(l))
		}},
		{"canonical index", func(tx capstorage.Writer) error {
			return tx.Put(canonicalNS, heightKey(10), []byte(sideBlock.ID()))
		}},
		{"missing canonical height", func(tx capstorage.Writer) error {
			return tx.Delete(canonicalNS, heightKey(1))
		}},
		{"deep transaction index", func(tx capstorage.Writer) error {
			txs, err := p.Transactions(blockIn(t, tx, p, ids[1]))
			if err != nil {
				return err
			}
			return tx.Delete("transactions", []byte(txs[0].ID()))
		}},
		{"orphan block", func(tx capstorage.Writer) error { return tx.Put("blocks", []byte("orphan"), []byte{1}) }},
	} {
		var backup map[string]map[string][]byte
		mutate(func(tx capstorage.Writer) error {
			backup = dumpNamespaces(t, tx)
			return c.fn(tx)
		})
		expectStart(c.name, cfg, false)
		mutate(func(tx capstorage.Writer) error { return restoreNamespaces(tx, backup) })
		expectStart(c.name+" restored", cfg, true)
	}
}

func blockIn(t *testing.T, tx capstorage.Reader, p core.LedgerProtocol, id core.ID) core.Block {
	t.Helper()
	var data []byte
	if err := get(tx, "blocks", []byte(id), &data); err != nil {
		t.Fatal(err)
	}
	b, err := p.DecodeBlock(data)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func dumpNamespaces(t *testing.T, tx capstorage.Reader) map[string]map[string][]byte {
	out := map[string]map[string][]byte{}
	names, err := tx.Namespaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, ns := range names {
		out[ns] = map[string][]byte{}
		if err := tx.Scan(ns, nil, func(k, v []byte) error { out[ns][string(k)] = bytes.Clone(v); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func restoreNamespaces(tx capstorage.Writer, want map[string]map[string][]byte) error {
	for ns, entries := range want {
		var stale [][]byte
		if err := tx.Scan(ns, nil, func(k, _ []byte) error {
			if _, ok := entries[string(k)]; !ok {
				stale = append(stale, bytes.Clone(k))
			}
			return nil
		}); err != nil {
			return err
		}
		for _, k := range stale {
			if err := tx.Delete(ns, k); err != nil {
				return err
			}
		}
		for k, v := range entries {
			if err := tx.Put(ns, []byte(k), v); err != nil {
				return err
			}
		}
	}
	return nil
}

// The canonical part of the repeated-transaction check is answered by the
// confirmed index: a repeat of a deep canonical ancestor is refused, the same
// transaction on a branch that does not contain it is accepted.
func TestBranchRepeatedTransactionUsesIndex(t *testing.T) {
	ctx := context.Background()
	p := workFormat{testprotocol.New("repeat-index")}
	s, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, filepath.Join(t.TempDir(), "l.db")), Protocol: p})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer s.Stop(ctx)
	build := func(parent core.ID, label string) (core.Block, core.ExecutionResult) {
		pb, err := s.Block(ctx, parent)
		if err != nil {
			t.Fatal(err)
		}
		d, err := p.Draft(ctx, pb, []core.Transaction{testprotocol.Tx{Label: label, Body: []byte(label)}})
		if err != nil {
			t.Fatal(err)
		}
		snap, err := s.Snapshot(ctx, parent)
		if err != nil {
			t.Fatal(err)
		}
		r, err := (testprotocol.Executor{P: p}).Execute(ctx, snap, d)
		snap.Close()
		if err != nil {
			t.Fatal(err)
		}
		b, err := p.Finalize(ctx, d, r)
		if err != nil {
			t.Fatal(err)
		}
		r.BlockID = b.ID()
		return b, r
	}
	g, _ := s.Head(ctx)
	parent := g
	var main []core.ID
	for _, label := range []string{"shared", "m2", "m3", "m4"} {
		b, r := build(parent, label)
		if _, err := s.Import(ctx, parent, b, r); err != nil {
			t.Fatal(err)
		}
		parent = b.ID()
		main = append(main, parent)
	}
	b, r := build(main[2], "shared")
	if _, err := s.Import(ctx, main[2], b, r); err == nil || !strings.Contains(err.Error(), "repeated") {
		t.Fatal("repeat of a deep canonical transaction accepted:", err)
	}
	x, xr := build(g, "other")
	if _, err := s.Import(ctx, g, x, xr); err != nil {
		t.Fatal(err)
	}
	b, r = build(x.ID(), "shared")
	if _, err := s.Import(ctx, x.ID(), b, r); err != nil {
		t.Fatal("transaction outside the branch's ancestry refused:", err)
	}
	// And a repeat within the side segment itself.
	c, cr := build(b.ID(), "shared")
	if _, err := s.Import(ctx, b.ID(), c, cr); err == nil {
		t.Fatal("repeat within a side branch accepted")
	}
}
