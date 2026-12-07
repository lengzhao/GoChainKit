package work

import (
	"context"
	"errors"
	"math/big"
	"testing"

	consensuscap "github.com/lengzhao/GoChainKit/cap/consensus"
	"github.com/lengzhao/GoChainKit/core"
)

type block struct {
	id, parent core.ID
	work       int64
}

func (b block) ID() core.ID { return b.id }

type proto struct{ consensuscap.WorkProtocol }

func (proto) Protocol() core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: "w", Version: "1", Network: "t"}
}
func (proto) Parent(b core.Block) (core.ID, error) {
	return b.(block).parent, nil
}
func (proto) Work(b core.Block) (*big.Int, error) {
	if b.(block).work < -100 {
		return nil, errors.New("bad")
	}
	return big.NewInt(b.(block).work), nil
}

func TestCumulativeWork(t *testing.T) {
	ctx := context.Background()
	p, err := New(proto{})
	if err != nil || p.PolicyID() != ID {
		t.Fatal(err)
	}
	g, err := p.Score(ctx, nil, block{id: "g"}, nil)
	if err != nil || len(g) != 0 {
		t.Fatal(g, err)
	}
	s, err := p.Score(ctx, nil, block{id: "a", parent: "g", work: 5}, g)
	if err != nil || new(big.Int).SetBytes(s).Int64() != 5 {
		t.Fatal(s, err)
	}
	s2, _ := p.Score(ctx, nil, block{id: "b", parent: "a", work: 7}, s)
	if new(big.Int).SetBytes(s2).Int64() != 12 {
		t.Fatal(s2)
	}
	for _, bad := range []block{{id: "g2", work: 1}, {id: "z", parent: "g", work: 0}, {id: "n", parent: "g", work: -1}} {
		if _, err := p.Score(ctx, nil, bad, nil); err == nil {
			t.Fatalf("accepted %+v", bad)
		}
	}
	if more, _ := p.Prefer(ctx, nil, nil, nil, s, s2); !more {
		t.Fatal("greater work not preferred")
	}
	if tie, _ := p.Prefer(ctx, nil, nil, nil, s2, s2); tie {
		t.Fatal("tie must keep head")
	}
	if f, _ := p.Finalized(ctx, nil, nil); f != "" {
		t.Fatal(f)
	}
	if _, err := New(nil); err == nil {
		t.Fatal("nil protocol accepted")
	}
}
