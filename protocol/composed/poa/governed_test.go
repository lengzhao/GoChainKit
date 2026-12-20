package poa

import (
	"context"
	"testing"

	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/cap/signer"
	"github.com/lengzhao/GoChainKit/cap/validator"
	"github.com/lengzhao/GoChainKit/core"
	"github.com/lengzhao/GoChainKit/protocol/composed"
)

type forkLedger struct {
	StateLedger
	blocks  map[core.ID]core.Block
	pending map[core.ID][]byte
}

func (l *forkLedger) Block(_ context.Context, id core.ID) (core.Block, error) {
	return l.blocks[id], nil
}
func (l *forkLedger) Snapshot(_ context.Context, id core.ID) (core.StateReader, error) {
	v, ok := l.pending[id]
	if !ok {
		return nil, core.ErrNotFound
	}
	return core.NewMapState(map[string][]byte{shardcap.PendingKey: v}, ""), nil
}

func TestGovernedRosterFollowsParentAfterReorg(t *testing.T) {
	ctx := context.Background()
	roster := func(id core.ID) []validator.Member {
		return []validator.Member{{ID: id, Key: signer.PublicKey{Algorithm: "test", Bytes: []byte(id)}}}
	}
	l := &forkLedger{blocks: map[core.ID]core.Block{}, pending: map[core.ID][]byte{}}
	branch := func(name core.ID) core.ID {
		b, err := composed.Wrap(composed.Envelope{Header: composed.Header{Version: 1, Binding: make([]byte, 32), Height: 9, StateRoot: composed.DoubleHash([]byte(name))}})
		if err != nil {
			t.Fatal(err)
		}
		l.blocks[b.ID()] = b
		l.pending[b.ID()] = shardcap.EncodePending(1, 10, roster(name))
		return b.ID()
	}
	a, b := branch("a"), branch("b")
	for _, order := range [][]core.ID{{a, b, a}, {b, a, b}} {
		g, err := NewGoverned(GovernedConfig{Members: roster("genesis")})
		if err != nil {
			t.Fatal(err)
		}
		if err = g.Bind(l); err != nil {
			t.Fatal(err)
		}
		// A delayed request for another branch must not cache the current head.
		l.blocks["missing"] = l.blocks[a]
		l.pending["missing"] = l.pending[a]
		if _, err = g.Members(ctx, anchorBlock("missing")); err == nil {
			t.Fatal("accepted wrong parent")
		}
		for _, id := range order {
			want := core.ID("a")
			if id == b {
				want = "b"
			}
			set, err := g.Members(ctx, anchorBlock(id))
			if err != nil || set.Anchor != id || set.ID != shardcap.SetID(roster(want)) || len(set.Members) != 1 || set.Members[0].ID != want {
				t.Fatalf("parent %x: %+v %v", id, set, err)
			}
			set.Members[0].ID = "changed"
		}
	}
}

func TestGovernedRepeatedBinding(t *testing.T) {
	l := &forkLedger{}
	var g Governed
	if err := g.Bind(l); err != nil {
		t.Fatal(err)
	}
	if err := g.Bind(l); err != nil {
		t.Fatal(err)
	}
	if err := g.Bind(&forkLedger{}); err == nil {
		t.Fatal("accepted different ledger")
	}
	type wrapped struct {
		StateLedger
		options []string
	}
	w := wrapped{l, []string{"x"}}
	var other Governed
	if err := other.Bind(w); err != nil {
		t.Fatal(err)
	}
	if err := other.Bind(w); err == nil {
		t.Fatal("unverifiable second binding accepted")
	}
}
