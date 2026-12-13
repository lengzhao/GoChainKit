package storage

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"

	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/internal/statetree"
	"github.com/lengzhao/GoChainKit/internal/testbackend"
	pow "github.com/lengzhao/GoChainKit/protocol/powkv"
)

// corruptNode flips one byte of some node reachable from block id's state tree,
// other than the root, so the damage is only visible when that path is read.
func corruptNode(t *testing.T, s *KVStore, id core.ID) {
	t.Helper()
	ctx := context.Background()
	var tree statetree.NodeID
	if err := s.db.View(ctx, func(tx capstorage.Reader) error { return get(tx, "stateRoots", []byte(id), &tree) }); err != nil {
		t.Fatal(err)
	}
	if err := s.db.Update(ctx, func(tx capstorage.Writer) error {
		enc, err := tx.Get("nodes", tree[:])
		if err != nil {
			return err
		}
		bad := bytes.Clone(enc)
		bad[len(bad)-1] ^= 0xff
		return tx.Put("nodes", tree[:], bad)
	}); err != nil {
		t.Fatal(err)
	}
}

func powLedger(t *testing.T, path string) (*KVStore, consensuscap.WorkProtocol) {
	t.Helper()
	p, _ := pow.New(pow.Config{ChainID: "tree"})
	s, err := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return s, p
}

func TestHeadStateCorruptionStopsStart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "head.db")
	s, p := powLedger(t, path)
	g, _ := s.Head(ctx)
	a, ar := powChild(t, p, s, g, 1, "a")
	if _, err := s.Import(ctx, g, a, ar); err != nil {
		t.Fatal(err)
	}
	corruptNode(t, s, a.ID())
	s.Stop(ctx)
	next, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p})
	if err := next.Start(ctx); !errors.Is(err, statetree.ErrCorrupt) {
		next.Stop(ctx)
		t.Fatal("corrupt head state accepted:", err)
	}
}

// Historical states are not re-read at start-up (layered recovery); damage is
// reported when read and by the explicit full verification.
func TestHistoricalStateCorruptionFoundByReadAndVerifyAll(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "history.db")
	s, p := powLedger(t, path)
	g, _ := s.Head(ctx)
	a, ar := powChild(t, p, s, g, 1, "a")
	if _, err := s.Import(ctx, g, a, ar); err != nil {
		t.Fatal(err)
	}
	b, br := powChild(t, p, s, a.ID(), 2, "b")
	if _, err := s.Import(ctx, a.ID(), b, br); err != nil {
		t.Fatal(err)
	}
	if err := s.VerifyAll(ctx); err != nil {
		t.Fatal("healthy ledger failed full verification:", err)
	}
	corruptNode(t, s, a.ID())
	s.Stop(ctx)
	next, _ := NewKV(KVConfig{NodeCacheBytes: -1}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p})
	if err := next.Start(ctx); err != nil {
		t.Fatal("start must not re-read historical state:", err)
	}
	defer next.Stop(ctx)
	snap, err := next.Snapshot(ctx, a.ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.ReadState(ctx, snap); !errors.Is(err, statetree.ErrCorrupt) {
		t.Fatal("corrupt historical read not detected:", err)
	}
	if err := next.VerifyAll(ctx); !errors.Is(err, statetree.ErrCorrupt) {
		t.Fatal("VerifyAll missed corruption:", err)
	}
}
