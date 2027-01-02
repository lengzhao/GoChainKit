package composed_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"

	"github.com/lengzhao/GoChainKit/tests/testledger"

	"github.com/lengzhao/GoChainKit/common/statetree"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
	pow "github.com/lengzhao/GoChainKit/protocol/composed/pow"
	storage "github.com/lengzhao/GoChainKit/storage"
	"github.com/lengzhao/GoChainKit/tests/testprotocol"
)

// state-tree/v1 is bound into the genesis (descriptor and genesis ID change)
// and every block commits to the state-tree root the ledger stores.
func TestComposedStateTreeScheme(t *testing.T) {
	ctx := context.Background()
	m := contextualCounter{counterModel{testprotocol.New("counter")}}
	r, _ := pow.New(pow.Config{})
	clock := func() time.Time { return time.Unix(1000000010, 0) }
	cfg := composed.Config{Network: "counter", GenesisTime: 1000000000, Clock: clock, StateCommitment: "flat/v1"}
	flat, err := composed.NewPoW(cfg, m, r, r)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateCommitment = ""
	p, err := composed.NewPoW(cfg, m, r, r)
	if err != nil {
		t.Fatal(err)
	}
	cfg.StateCommitment = "nope"
	if _, err := composed.NewPoW(cfg, m, r, r); err == nil {
		t.Fatal("unknown scheme accepted")
	}
	fg, _, _ := flat.Genesis(ctx)
	tg, genesisState, _ := p.Genesis(ctx)
	if flat.Protocol() == p.Protocol() || fg.ID() == tg.ID() {
		t.Fatal("scheme not bound into identity")
	}
	want, _ := statetree.Commit(ctx, nil, genesisState, nil)
	if env, _ := composed.Unwrap(tg); !bytes.Equal(env.Header.StateRoot, want[:]) {
		t.Fatal("genesis state root is not the tree root")
	}

	s, err := testledger.Open(storage.KVDeps{Protocol: p})
	if err != nil {
		t.Fatal(err)
	}
	executor, _ := composed.NewExecutor(p, s)
	for i := 0; i < 3; i++ {
		head, _ := s.Head(ctx)
		parent, _ := s.Block(ctx, head)
		draft, err := p.Draft(ctx, parent, []core.Transaction{testprotocol.Tx{Label: "increment", Body: []byte{byte(i)}}})
		if err != nil {
			t.Fatal(err)
		}
		snap, _ := s.Snapshot(ctx, head)
		result, err := executor.Execute(ctx, snap, draft)
		snap.Close()
		if err != nil {
			t.Fatal(err)
		}
		b, err := p.Finalize(ctx, draft, result)
		if err != nil {
			t.Fatal(err)
		}
		if b, err = p.Seal(ctx, b); err != nil {
			t.Fatal(err)
		}
		result.BlockID = b.ID()
		if _, err := s.Import(ctx, head, b, result); err != nil {
			t.Fatal(err)
		}
		after, _ := s.Snapshot(ctx, b.ID())
		tree := after.(statetree.Source).TreeRoot()
		if string(after.Root()) != string(tree[:]) {
			t.Fatal("commitment is not the stored tree root")
		}
		value, _ := after.Get(ctx, []byte("counter"))
		after.Close()
		if binary.BigEndian.Uint64(value) != uint64(i+1) {
			t.Fatal("counter", value)
		}
	}
}
