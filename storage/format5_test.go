package storage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
)

// sideLedger builds a branch ledger with a main chain of 4 and a side branch
// x off ids[2]; returns the ledger, its main IDs and the side tip.
func sideLedger(t *testing.T, path string) (*KVStore, consensuscap.WorkProtocol, []core.ID, core.ID) {
	t.Helper()
	ctx := context.Background()
	s, p := powLedger(t, path)
	ids := powChain(t, p, s, 4)
	x, xr := powChild(t, p, s, ids[2], 3, "x")
	if _, err := s.Import(ctx, ids[2], x, xr); err != nil {
		t.Fatal(err)
	}
	return s, p, ids, x.ID()
}

func TestFormat5HasNoBranchRecords(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "l.db")
	s, p, _, _ := sideLedger(t, path)
	if err := s.view(ctx, func(tx capstorage.Reader) error {
		if has, err := tx.HasNamespace("branches"); err != nil || has {
			t.Fatal("format 5 created branch records", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Stop(ctx); err != nil {
		t.Fatal(err)
	}
	for _, format := range []string{"2", "3", "4", storageFormat} {
		b := testbackend.Bolt(t, path)
		db, err := b.Open(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(w capstorage.Writer) error {
			if format == storageFormat {
				if err := w.CreateNamespace("branches"); err != nil {
					return err
				}
			}
			return w.Put("meta", []byte("format"), []byte(format))
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		refused, err := NewKV(KVConfig{}, KVDeps{Backend: b, Protocol: p})
		if err != nil {
			t.Fatal(err)
		}
		want := "unsupported storage format"
		if format == storageFormat {
			want = "unexpected format-4 branch records"
		}
		if err := refused.Start(ctx); err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("format %s: %v", format, err)
		}
	}
}

// AncestorAt answers from the anchor, never the head: canonical and side
// anchors give the parent-walk answer before and after a reorg.
func TestAncestorAtFollowsAnchor(t *testing.T) {
	ctx := context.Background()
	s, p := powLedger(t, filepath.Join(t.TempDir(), "l.db"))
	defer s.Stop(ctx)
	ids := powChain(t, p, s, 8)
	var side []core.ID
	parent := ids[5]
	for h := 6; h <= 8; h++ {
		b, r := powChild(t, p, s, parent, uint64(h), "side")
		if _, err := s.Import(ctx, parent, b, r); err != nil {
			t.Fatal(err)
		}
		parent = b.ID()
		side = append(side, parent)
	}
	walk := func(anchor core.ID, h uint64) core.ID {
		t.Helper()
		for {
			l, err := s.loadLink(ctx, anchor)
			if err != nil {
				t.Fatal(err)
			}
			if l.Height == h {
				return anchor
			}
			anchor = l.Parent
		}
	}
	check := func() {
		t.Helper()
		for _, anchor := range append(append([]core.ID{}, ids...), side...) {
			top, err := s.LedgerHeight(ctx, anchor)
			if err != nil {
				t.Fatal(err)
			}
			for h := uint64(0); h <= top; h++ {
				got, err := s.AncestorAt(ctx, anchor, h)
				if err != nil || got != walk(anchor, h) {
					t.Fatalf("AncestorAt(%x, %d) = %x, %v", anchor, h, got, err)
				}
			}
			if _, err := s.AncestorAt(ctx, anchor, top+1); err != core.ErrNotFound {
				t.Fatal("above anchor:", err)
			}
		}
	}
	check()
	// Overtake with the side branch, then check again.
	b, r := powChild(t, p, s, parent, 9, "side")
	if _, err := s.Import(ctx, parent, b, r); err != nil {
		t.Fatal(err)
	}
	if head, _ := s.Head(ctx); head != b.ID() {
		t.Fatal("no reorg")
	}
	side = append(side, b.ID())
	check()
	if _, err := s.AncestorAt(ctx, "unknown", 0); err != core.ErrNotFound {
		t.Fatal(err)
	}
}
