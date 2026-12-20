package composed

import (
	"context"
	"testing"

	"github.com/lengzhao/GoChainKit/cap/model"
	shardcap "github.com/lengzhao/GoChainKit/cap/shard"
	"github.com/lengzhao/GoChainKit/core"
)

type queryHistory struct{ nativeHistory }

func (queryHistory) Protocol() core.ProtocolDescriptor {
	return core.ProtocolDescriptor{Name: "test", Version: "1", Network: "test"}
}
func TestAnchoredQueryContext(t *testing.T) {
	ctx := context.Background()
	h := queryHistory{nativeHistory{}}
	g, _ := Wrap(Envelope{Header: Header{Version: 1, Binding: make([]byte, 32), Timestamp: 123}})
	h.nativeHistory[g.ID()] = g
	b, _ := Wrap(Envelope{Header: Header{Version: 1, Binding: make([]byte, 32), Parent: []byte(g.ID()), Height: 1, Timestamp: 456}})
	h.nativeHistory[b.ID()] = b
	p := &Protocol{descriptor: h.Protocol()}
	c, err := p.QueryContext(ctx, h, b.ID())
	if err != nil {
		t.Fatal(err)
	}
	if c.(model.HeightContext).Height() != 1 || c.(model.TimestampContext).Timestamp() != 456 {
		t.Fatal("query context not anchored")
	}
	id, err := c.(model.BlockHashContext).BlockHash(ctx, 0)
	if err != nil || id != g.ID() {
		t.Fatal("wrong query ancestor")
	}
	c, err = p.QueryContext(ctx, h, g.ID())
	if err != nil {
		t.Fatal(err)
	}
	if c.(model.TimestampContext).Timestamp() != 123 {
		t.Fatal("genesis timestamp lost")
	}
	p.cfg.Shard = &shardcap.Layout{Shard: 1, Delay: 3, Chains: shardcap.Table([]uint64{0, 0}, nil)}
	c, err = p.QueryContext(ctx, h, b.ID())
	if err != nil {
		t.Fatal(err)
	}
	if cb := c.(shardcap.BlockContext).ShardBlock(); cb == nil || cb.Layout.Shard != 1 || cb.Slot != 1 {
		t.Fatalf("wrong shard context: %+v", cb)
	}
}
