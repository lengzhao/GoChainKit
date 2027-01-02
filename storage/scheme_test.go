package storage

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"path/filepath"
	"testing"

	capstorage "github.com/lengzhao/GoChainKit/cap/storage"
	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/core"
	protocol "github.com/lengzhao/GoChainKit/protocol/kv"
	"github.com/lengzhao/GoChainKit/tests/signertest"
	"github.com/lengzhao/GoChainKit/tests/testbackend"
)

// Under state-tree/v1 the protocol commitment of every block is exactly the
// state-tree root the ledger stores, the executor reaches it incrementally,
// and the ledger reopens and audits cleanly.
func TestStateTreeSchemeLedger(t *testing.T) {
	ctx := context.Background()
	p, err := protocol.New(protocol.Config{ChainID: "tree", StateCommitment: "state-tree/v1"})
	if err != nil {
		t.Fatal(err)
	}
	ex, err := protocol.NewExecutor(p)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "tree.db")
	s, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	key := ed25519.NewKeyFromSeed(make([]byte, 32))
	for n := uint64(1); n <= 5; n++ {
		head, _ := s.Head(ctx)
		prev, _ := s.Block(ctx, head)
		tx := protocol.Transaction{ChainID: "tree", Nonce: n, Key: []byte(fmt.Sprint("k", n)), Value: []byte{byte(n)}}
		if err := tx.Sign(t.Context(), signertest.Local(key)); err != nil {
			t.Fatal(err)
		}
		w, _ := protocol.WrapTransaction(tx)
		draft, err := p.Draft(ctx, prev, []core.Transaction{w})
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := s.Snapshot(ctx, head)
		r, err := ex.Execute(ctx, snap, draft)
		snap.Close()
		if err != nil {
			t.Fatal(err)
		}
		b, err := p.Finalize(ctx, draft, r)
		if err != nil {
			t.Fatal(err)
		}
		r.BlockID = b.ID()
		if err := s.Commit(ctx, head, b, r); err != nil {
			t.Fatal(err)
		}
		var tree statetree.NodeID
		var root core.Commitment
		s.db.View(ctx, func(tx capstorage.Reader) error {
			get(tx, "stateRoots", []byte(b.ID()), &tree)
			return get(tx, "roots", []byte(b.ID()), &root)
		})
		if root != core.Commitment(string(tree[:])) {
			t.Fatalf("block %d: commitment is not the stored tree root", n)
		}
	}
	s.Stop(ctx)
	reopened, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: p})
	if err := reopened.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer reopened.Stop(ctx)
	if err := reopened.VerifyAll(ctx); err != nil {
		t.Fatal(err)
	}
	// A flat-scheme protocol must not open the tree chain's database.
	flat, _ := protocol.New(protocol.Config{ChainID: "tree", StateCommitment: "flat/v1"})
	reopened.Stop(ctx)
	wrong, _ := NewKV(KVConfig{}, KVDeps{Backend: testbackend.Bolt(t, path), Protocol: flat})
	if err := wrong.Start(ctx); err == nil {
		wrong.Stop(ctx)
		t.Fatal("flat protocol opened a state-tree ledger")
	}
}
